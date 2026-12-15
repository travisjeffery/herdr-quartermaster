package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Same-port HTTP-to-HTTPS redirect and HSTS support for opt-in [tap] tls = true.
//
// When TLS is enabled, the raw Tailscale TCP listener is wrapped in a
// non-blocking first-byte protocol peek multiplexer:
//
//   - Accepted TCP connections are dispatched off the Accept() loop with
//     bounded concurrency and strict peek/header/write deadlines so stalled
//     peers can never block Accept() or leak goroutines.
//   - Connections whose first byte is 0x16 (TLS ClientHello handshake record)
//     have their peek deadline cleared and are passed (with the peeked byte
//     replayed) into the existing tls.NewListener / main http.Server unchanged.
//   - Non-TLS plaintext connections are routed to a dedicated minimal HTTP
//     redirect server (Connection: close, keep-alives disabled, never entering
//     the main TLS http.Server mux) that enforces the exact Tailnet device
//     allowlist and self-host WebAuthn passkey gate BEFORE emitting any
//     redirect, refuses non-GET/HEAD methods and /v1/* API paths without
//     reading bodies or cookies, and builds Location exclusively from the
//     server's own canonical HTTPS base.
//   - Over HTTPS (s.tlsEnabled && r.TLS != nil), responses emit
//     Strict-Transport-Security: max-age=31536000 (without includeSubDomains
//     or preload). Plaintext HTTP and tls = false never emit HSTS.

const (
	tapTLSHandshakeRecordType byte = 0x16

	tapHSTSHeaderValue = "max-age=31536000"

	tapTLSRedirectMaxConcurrentPeeks = 64
	tapTLSRedirectMaxConcurrentPlain = 64
	tapTLSRedirectPeekTimeout        = 5 * time.Second
	tapTLSRedirectReadHeaderTimeout  = 5 * time.Second
	tapTLSRedirectReadTimeout        = 5 * time.Second
	tapTLSRedirectWriteTimeout       = 5 * time.Second
	tapTLSRedirectMaxHeaderBytes     = 8 << 10
	tapTLSRedirectMaxTargetLen       = 4096
)

type tapTLSRedirectOptions struct {
	peekTimeout        time.Duration
	readHeaderTimeout  time.Duration
	readTimeout        time.Duration
	writeTimeout       time.Duration
	maxConcurrentPeeks int
	maxConcurrentPlain int
}

func (o tapTLSRedirectOptions) withDefaults() tapTLSRedirectOptions {
	if o.peekTimeout <= 0 {
		o.peekTimeout = tapTLSRedirectPeekTimeout
	}
	if o.readHeaderTimeout <= 0 {
		o.readHeaderTimeout = tapTLSRedirectReadHeaderTimeout
	}
	if o.readTimeout <= 0 {
		o.readTimeout = tapTLSRedirectReadTimeout
	}
	if o.writeTimeout <= 0 {
		o.writeTimeout = tapTLSRedirectWriteTimeout
	}
	if o.maxConcurrentPeeks <= 0 {
		o.maxConcurrentPeeks = tapTLSRedirectMaxConcurrentPeeks
	}
	if o.maxConcurrentPlain <= 0 {
		o.maxConcurrentPlain = tapTLSRedirectMaxConcurrentPlain
	}
	return o
}

// prefixedConn replays a single peeked byte before reading from the underlying
// net.Conn.
type prefixedConn struct {
	net.Conn
	first byte
	read  bool
}

func (c *prefixedConn) Read(p []byte) (int, error) {
	if !c.read {
		if len(p) == 0 {
			return 0, nil
		}
		p[0] = c.first
		c.read = true
		return 1, nil
	}
	return c.Conn.Read(p)
}

// releaseOnCloseConn invokes onClose at most once when the connection closes.
type releaseOnCloseConn struct {
	net.Conn
	closeOnce sync.Once
	onClose   func()
}

func (c *releaseOnCloseConn) Close() error {
	err := c.Conn.Close()
	c.closeOnce.Do(func() {
		if c.onClose != nil {
			c.onClose()
		}
	})
	return err
}

// tapChanListener is an in-memory net.Listener fed by tapTLSRedirectMux.
type tapChanListener struct {
	addr   net.Addr
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newTapChanListener(addr net.Addr, buf int) *tapChanListener {
	return &tapChanListener{
		addr:   addr,
		conns:  make(chan net.Conn, buf),
		closed: make(chan struct{}),
	}
}

func (l *tapChanListener) Accept() (net.Conn, error) {
	select {
	case <-l.closed:
		return nil, net.ErrClosed
	default:
	}
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *tapChanListener) drain() {
	for {
		select {
		case c := <-l.conns:
			_ = c.Close()
		default:
			return
		}
	}
}

func (l *tapChanListener) Close() error {
	l.once.Do(func() {
		close(l.closed)
		l.drain()
	})
	return nil
}

func (l *tapChanListener) Addr() net.Addr { return l.addr }

func (l *tapChanListener) enqueue(c net.Conn) bool {
	select {
	case <-l.closed:
		return false
	default:
	}
	select {
	case l.conns <- c:
		// If Close raced concurrently, drain any unaccepted connections so
		// none leak open after Close returns.
		select {
		case <-l.closed:
			l.drain()
		default:
		}
		return true
	case <-l.closed:
		return false
	}
}

// tapTLSRedirectMux multiplexes a single raw TCP listener between TLS
// connections (first byte 0x16) and a dedicated minimal plaintext HTTP redirect
// server.
type tapTLSRedirectMux struct {
	rawLn    net.Listener
	tlsLn    *tapChanListener
	httpLn   *tapChanListener
	plainSrv *http.Server

	peekTimeout time.Duration
	peekSem     chan struct{}
	plainSem    chan struct{}

	onClose   func()
	closeOnce sync.Once
	closed    chan struct{}

	mu           sync.Mutex
	peekingConns map[net.Conn]struct{}

	wg   sync.WaitGroup
	done chan struct{}
}

func newTapTLSRedirectMux(rawLn net.Listener, plainHandler http.Handler, onClose func(), opts tapTLSRedirectOptions) *tapTLSRedirectMux {
	opts = opts.withDefaults()
	tlsLn := newTapChanListener(rawLn.Addr(), opts.maxConcurrentPeeks)
	httpLn := newTapChanListener(rawLn.Addr(), opts.maxConcurrentPlain)
	plainSrv := &http.Server{
		Handler:           plainHandler,
		ReadHeaderTimeout: opts.readHeaderTimeout,
		ReadTimeout:       opts.readTimeout,
		WriteTimeout:      opts.writeTimeout,
		IdleTimeout:       time.Second,
		MaxHeaderBytes:    tapTLSRedirectMaxHeaderBytes,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	plainSrv.SetKeepAlivesEnabled(false)

	m := &tapTLSRedirectMux{
		rawLn:        rawLn,
		tlsLn:        tlsLn,
		httpLn:       httpLn,
		plainSrv:     plainSrv,
		peekTimeout:  opts.peekTimeout,
		peekSem:      make(chan struct{}, opts.maxConcurrentPeeks),
		plainSem:     make(chan struct{}, opts.maxConcurrentPlain),
		onClose:      onClose,
		closed:       make(chan struct{}),
		peekingConns: map[net.Conn]struct{}{},
		done:         make(chan struct{}),
	}

	m.wg.Add(2)
	go func() {
		defer m.wg.Done()
		_ = m.plainSrv.Serve(m.httpLn)
	}()
	go m.acceptLoop()
	go func() {
		m.wg.Wait()
		close(m.done)
	}()
	return m
}

func (m *tapTLSRedirectMux) tlsListener() net.Listener { return m.tlsLn }

func (m *tapTLSRedirectMux) doneCh() <-chan struct{} { return m.done }

func (m *tapTLSRedirectMux) trackPeekingConn(c net.Conn) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	select {
	case <-m.closed:
		return false
	default:
	}
	m.peekingConns[c] = struct{}{}
	return true
}

func (m *tapTLSRedirectMux) untrackPeekingConn(c net.Conn) {
	m.mu.Lock()
	delete(m.peekingConns, c)
	m.mu.Unlock()
}

func (m *tapTLSRedirectMux) acceptLoop() {
	defer m.wg.Done()
	var tempDelay time.Duration
	for {
		conn, err := m.rawLn.Accept()
		if err != nil {
			select {
			case <-m.closed:
				return
			default:
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				if tempDelay == 0 {
					tempDelay = 5 * time.Millisecond
				} else {
					tempDelay *= 2
					if tempDelay > 100*time.Millisecond {
						tempDelay = 100 * time.Millisecond
					}
				}
				timer := time.NewTimer(tempDelay)
				select {
				case <-timer.C:
				case <-m.closed:
					timer.Stop()
					return
				}
				continue
			}
			return
		}
		tempDelay = 0

		select {
		case m.peekSem <- struct{}{}:
		default:
			// Bounded peek concurrency saturated: drop the excess connection
			// immediately without blocking Accept() or spawning unbounded
			// goroutines.
			_ = conn.Close()
			continue
		}

		m.wg.Add(1)
		go m.peekAndRoute(conn)
	}
}

func (m *tapTLSRedirectMux) peekAndRoute(conn net.Conn) {
	defer m.wg.Done()
	defer func() { <-m.peekSem }()

	if !m.trackPeekingConn(conn) {
		_ = conn.Close()
		return
	}

	if err := conn.SetReadDeadline(time.Now().Add(m.peekTimeout)); err != nil {
		m.untrackPeekingConn(conn)
		_ = conn.Close()
		return
	}

	var first [1]byte
	if _, err := io.ReadFull(conn, first[:]); err != nil {
		m.untrackPeekingConn(conn)
		_ = conn.Close()
		return
	}

	// Clear the peek deadline before handoff so TLS connections (including
	// long-lived SSE streams) use the main server's own timeouts, while
	// plaintext connections use plainSrv's strict header/read/write deadlines.
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		m.untrackPeekingConn(conn)
		_ = conn.Close()
		return
	}

	m.untrackPeekingConn(conn)
	pconn := &prefixedConn{Conn: conn, first: first[0]}

	if first[0] == tapTLSHandshakeRecordType {
		if !m.tlsLn.enqueue(pconn) {
			_ = pconn.Close()
		}
		return
	}

	select {
	case m.plainSem <- struct{}{}:
	default:
		_ = pconn.Close()
		return
	}

	wrapped := &releaseOnCloseConn{
		Conn: pconn,
		onClose: func() {
			<-m.plainSem
		},
	}
	if !m.httpLn.enqueue(wrapped) {
		_ = wrapped.Close()
	}
}

func (m *tapTLSRedirectMux) Close() error {
	var closeErr error
	m.closeOnce.Do(func() {
		m.mu.Lock()
		close(m.closed)
		peeking := make([]net.Conn, 0, len(m.peekingConns))
		for c := range m.peekingConns {
			peeking = append(peeking, c)
		}
		clear(m.peekingConns)
		m.mu.Unlock()

		closeErr = m.rawLn.Close()
		for _, c := range peeking {
			_ = c.Close()
		}
		_ = m.plainSrv.Close()
		_ = m.httpLn.Close()
		_ = m.tlsLn.Close()
		if m.onClose != nil {
			m.onClose()
		}
	})
	return closeErr
}

func (s *tapServer) wrapTLSRedirectListener(rawLn net.Listener, certMgr *tapCertManager, cancelCert context.CancelFunc) net.Listener {
	mux := newTapTLSRedirectMux(rawLn, s.tlsRedirectHandler(), cancelCert, tapTLSRedirectOptions{})
	return &tapListener{
		Listener: tls.NewListener(mux.tlsListener(), certMgr.tlsConfig()),
		onClose: func() {
			_ = mux.Close()
		},
	}
}

// authorizePlaintextRedirectPeer enforces the exact fail-closed Tailnet peer
// allowlist and self-host WebAuthn/passkey gate BEFORE any plaintext HTTP
// redirect is issued.
func (s *tapServer) authorizePlaintextRedirectPeer(r *http.Request) (isSelf bool, reason string, ok bool) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	peerIP := net.ParseIP(host)
	if err != nil || !isTailnetIP(peerIP) {
		return false, "the tap did not come over the tailnet", false
	}
	tapCfg, gateReason, gateOK := s.liveTapGate()
	if !gateOK {
		return false, gateReason, false
	}
	_, selfMatch, selfReason, serr := s.isPeerSelfHost(peerIP)
	if serr != nil {
		return false, selfReason, false
	}
	if selfMatch {
		// Mirror authenticateDeskSelfHost: self-host is allowed to reach the
		// HTTPS /desk passkey unlock gate ONLY when self_host_webauthn is
		// enabled over TLS and at least one active operator passkey is
		// enrolled.
		if !tapCfg.SelfHostWebAuthn || !tapCfg.TLS || !s.tlsEnabled {
			return true, "requests from the host machine itself are not allowed", false
		}
		activePasskeys, _, perr := loadActiveTapPasskeys()
		if perr != nil {
			s.logf("tap: load passkeys failed: %v", perr)
			return true, "requests from the host machine itself are not allowed", false
		}
		if len(activePasskeys) == 0 {
			return true, "requests from the host machine itself are not allowed", false
		}
		return true, "", true
	}
	if len(tapCfg.Devices) == 0 {
		return false, "approval taps are disabled", false
	}
	ident, peerReason, peerOK := s.authenticatePeer(r, tapCfg.Devices, true, true)
	if !peerOK {
		return false, peerReason, false
	}
	if hostName, isWorker := s.deskWorkerHost(ident); isWorker {
		return false, fmt.Sprintf("device %s is worker host %q's tailnet node and is not allowed", sanitizeDesktopLine(ident.Device, 64), hostName), false
	}
	return false, "", true
}

func isTapSelfHostHeadlessPath(paths ...string) bool {
	for _, p := range paths {
		if p == "" {
			continue
		}
		if isTapV1Path(p) ||
			p == "/tap-links" || strings.HasPrefix(p, "/tap-links/") ||
			p == "/events" || strings.HasPrefix(p, "/events/") {
			return true
		}
	}
	return false
}

func (s *tapServer) canonicalHTTPSBase() (string, *url.URL, error) {
	origin, err := s.webAuthnOrigin()
	if err != nil {
		return "", nil, err
	}
	u, err := url.Parse(origin)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" {
		return "", nil, errors.New("canonical HTTPS origin is invalid")
	}
	return origin, u, nil
}

func fromHexNibble(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}

func validatePlaintextURIComponent(s string, rejectSlash, rejectBackslash bool) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b <= 0x20 || b >= 0x7f {
			return false
		}
		if rejectBackslash && b == '\\' {
			return false
		}
		if b == '%' {
			if i+2 >= len(s) {
				return false
			}
			hi, ok1 := fromHexNibble(s[i+1])
			lo, ok2 := fromHexNibble(s[i+2])
			if !ok1 || !ok2 {
				return false
			}
			decoded := (hi << 4) | lo
			if decoded < 0x20 || decoded == 0x7f {
				return false
			}
			if rejectSlash && decoded == '/' {
				return false
			}
			if rejectBackslash && decoded == '\\' {
				return false
			}
			i += 2
		}
	}
	return true
}

func hasControlOrBackslash(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b < 0x20 || b == 0x7f || b == '\\' {
			return true
		}
	}
	return false
}

func validatePlaintextRequestURI(rawURI string) bool {
	if rawURI == "" {
		return true
	}
	for i := 0; i < len(rawURI); i++ {
		b := rawURI[i]
		if b <= 0x20 || b >= 0x7f || b == '\\' || b == '#' {
			return false
		}
	}
	if strings.HasPrefix(rawURI, "/") {
		rawURIPath, _, _ := strings.Cut(rawURI, "?")
		if !validatePlaintextURIComponent(rawURIPath, true, true) || tapPathHasDirtySegments(rawURIPath) {
			return false
		}
	}
	return true
}

func verifyCanonicalHTTPSRedirect(target string, baseURL *url.URL) bool {
	if len(target) > tapTLSRedirectMaxTargetLen {
		return false
	}
	parsed, err := url.Parse(target)
	if err != nil {
		return false
	}
	return parsed.Scheme == "https" &&
		parsed.User == nil &&
		parsed.Opaque == "" &&
		parsed.Host == baseURL.Host &&
		parsed.Fragment == "" &&
		strings.HasPrefix(parsed.Path, "/") &&
		!strings.HasPrefix(parsed.Path, "//") &&
		!strings.Contains(parsed.Path, "\\")
}

// buildPlaintextRedirectTarget constructs a verified canonical same-origin
// HTTPS redirect target from base and r.URL, never trusting Host or forwarded
// headers and rejecting protocol-relative, backslash, dirty-segment, and
// control-character payloads.
func buildPlaintextRedirectTarget(r *http.Request, base string, baseURL *url.URL) (string, bool) {
	if r == nil || r.URL == nil || baseURL == nil || base == "" {
		return "", false
	}
	if r.URL.User != nil || r.URL.Opaque != "" || r.URL.Fragment != "" {
		return "", false
	}
	if r.URL.Scheme != "" && !strings.EqualFold(r.URL.Scheme, "http") {
		return "", false
	}
	if !validatePlaintextRequestURI(r.RequestURI) {
		return "", false
	}

	decodedPath := r.URL.Path
	escapedPath := r.URL.EscapedPath()
	if decodedPath == "" || decodedPath[0] != '/' || escapedPath == "" || escapedPath[0] != '/' {
		return "", false
	}
	if hasControlOrBackslash(decodedPath) || tapPathHasDirtySegments(decodedPath) {
		return "", false
	}
	if !validatePlaintextURIComponent(escapedPath, true, true) || tapPathHasDirtySegments(escapedPath) {
		return "", false
	}

	rawQuery := r.URL.RawQuery
	if rawQuery != "" && !validatePlaintextURIComponent(rawQuery, false, true) {
		return "", false
	}

	target := base + escapedPath
	if rawQuery != "" {
		target += "?" + rawQuery
	}
	if !verifyCanonicalHTTPSRedirect(target, baseURL) {
		return "", false
	}
	return target, true
}

func (s *tapServer) refusePlaintextRedirect(w http.ResponseWriter, r *http.Request, status int, reason string) {
	if status == http.StatusForbidden {
		s.journalRefusal("", reason)
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, reason+"\n")
	}
}

// tlsRedirectHandler returns the dedicated minimal plaintext HTTP handler used
// on the TLS port when [tap] tls = true. It never reads request bodies, never
// reads or sets cookies, never emits HSTS, and never touches the desk daemon.
func (s *tapServer) tlsRedirectHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", tapReferrerPolicy)
		w.Header().Set("Content-Security-Policy", tapFrameAncestorsCSP)
		w.Header().Set("X-Frame-Options", tapXFrameOptions)

		isSelf, reason, ok := s.authorizePlaintextRedirectPeer(r)
		if !ok {
			s.refusePlaintextRedirect(w, r, http.StatusForbidden, reason)
			return
		}

		escapedPath := r.URL.EscapedPath()
		cleanEscaped := tapCleanPath(escapedPath)
		cleanDecoded := tapCleanPath(r.URL.Path)

		if isSelf && isTapSelfHostHeadlessPath(r.URL.Path, escapedPath, cleanEscaped, cleanDecoded) {
			s.refusePlaintextRedirect(w, r, http.StatusForbidden, "requests from the host machine itself are not allowed")
			return
		}
		if isTapV1Path(r.URL.Path) || isTapV1Path(escapedPath) || isTapV1Path(cleanEscaped) || isTapV1Path(cleanDecoded) {
			w.Header().Set("Upgrade", "TLS/1.2")
			s.refusePlaintextRedirect(w, r, http.StatusUpgradeRequired, "HTTPS is required for /v1 API requests")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Upgrade", "TLS/1.2")
			s.refusePlaintextRedirect(w, r, http.StatusUpgradeRequired, "HTTPS is required for non-GET/HEAD requests")
			return
		}

		base, baseURL, err := s.canonicalHTTPSBase()
		if err != nil {
			s.refusePlaintextRedirect(w, r, http.StatusServiceUnavailable, "HTTPS redirect target is unavailable")
			return
		}

		target, ok := buildPlaintextRedirectTarget(r, base, baseURL)
		if !ok {
			s.refusePlaintextRedirect(w, r, http.StatusBadRequest, "invalid request target")
			return
		}

		w.Header().Set("Location", target)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusTemporaryRedirect)
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, "Redirecting to HTTPS.\n")
		}
	})
}
