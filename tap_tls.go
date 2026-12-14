package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Opt-in Tailscale HTTPS certificate management for the tailnet tap/desk
// listener. Off by default ([tap] tls = false), preserving plain HTTP on the
// Tailscale IPv4 address for existing setups. When enabled:
//
//   - Resolves the node's Tailscale MagicDNS certificate domain from
//     [tap] tls_domain or `tailscale status` CertDomains (never an IP literal).
//   - Loads certificates either from explicit [tap] tls_cert_file +
//     tls_key_file paths, or automatically via Tailscale LocalAPI
//     (/localapi/v0/cert/<domain>?type=pair) with `tailscale cert` CLI fallback
//     and an atomic 0600 disk cache under <state>/tap/tls/.
//   - Verifies the leaf certificate matches the target domain and is currently
//     valid; fails closed at startup if no valid certificate can be loaded.
//   - Periodically reloads/renews certificates in the background and swaps the
//     active *tls.Certificate atomically in memory (TLS >= 1.2).

const (
	tapCertDefaultRenewInterval = 6 * time.Hour
	tapCertDefaultRenewBefore   = 14 * 24 * time.Hour
	tapCertFetchTimeout         = 60 * time.Second
)

// Package-level hooks replaced by tests so tests never contact live tailscaled.
var (
	tapOwnCertDomains     = tailscaleCertDomains
	tapFetchTailscaleCert = tailscaleFetchCertPair
)

func tapTLSDir() string { return filepath.Join(tapDir(), "tls") }

// tailscaleLocalAPIGetTimeout queries the local tailscaled Unix socket with an
// explicit HTTP timeout (used for ACME cert fetches that may take >10s).
func tailscaleLocalAPIGetTimeout(ctx context.Context, path string, timeout time.Duration) (body []byte, status int, handled bool, err error) {
	sock := findTailscaleSocket()
	if sock == "" {
		return nil, 0, false, nil
	}
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	var dialFailed atomic.Bool
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, "unix", sock)
			if err != nil {
				dialFailed.Store(true)
			}
			return conn, err
		},
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: timeout}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://local-tailscaled.sock"+path, nil)
	if err != nil {
		return nil, 0, false, err
	}
	resp, err := client.Do(req)
	if err != nil {
		if dialFailed.Load() {
			return nil, 0, false, nil
		}
		return nil, 0, true, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, resp.StatusCode, true, err
	}
	return data, resp.StatusCode, true, nil
}

func parseTailscaleCertDomains(data []byte) ([]string, error) {
	var st struct {
		CertDomains []string `json:"CertDomains"`
		Self        *struct {
			DNSName string `json:"DNSName"`
		} `json:"Self"`
		CurrentTailnet *struct {
			MagicDNSEnabled bool `json:"MagicDNSEnabled"`
		} `json:"CurrentTailnet"`
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("tailscale status: %w", err)
	}
	if st.CurrentTailnet != nil && !st.CurrentTailnet.MagicDNSEnabled {
		return nil, errors.New("tailscale status: MagicDNS is off for this tailnet (enable MagicDNS and HTTPS Certificates in the Tailscale admin console)")
	}
	selfDNS := ""
	if st.Self != nil {
		selfDNS = normalizeTapHostname(st.Self.DNSName)
	}
	var domains []string
	seen := map[string]bool{}
	add := func(raw string) {
		norm := normalizeTapHostname(raw)
		if norm == "" || !isMagicDNSHostname(norm) || seen[norm] {
			return
		}
		seen[norm] = true
		domains = append(domains, norm)
	}
	// Prefer Self.DNSName first when present in CertDomains.
	for _, raw := range st.CertDomains {
		if selfDNS != "" && normalizeTapHostname(raw) == selfDNS {
			add(raw)
		}
	}
	for _, raw := range st.CertDomains {
		add(raw)
	}
	if len(domains) == 0 {
		return nil, errors.New("tailscale status returned no CertDomains (enable MagicDNS and HTTPS Certificates in the Tailscale admin console)")
	}
	return domains, nil
}

func tailscaleCertDomains() ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if body, status, handled, err := tailscaleLocalAPIGet(ctx, "/localapi/v0/status?peers=false"); handled {
		if err != nil {
			return nil, fmt.Errorf("tailscale status: %w", err)
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("tailscale status: localapi HTTP %d", status)
		}
		return parseTailscaleCertDomains(body)
	}
	out, err := exec.CommandContext(ctx, "tailscale", "status", "--json", "--peers=false").Output()
	if err != nil {
		return nil, fmt.Errorf("tailscale status --json: %w", err)
	}
	return parseTailscaleCertDomains(out)
}

// splitPEMCertPair separates a concatenated PEM stream (such as Tailscale
// LocalAPI's /localapi/v0/cert/<domain>?type=pair response) into certificate
// chain PEM bytes and private key PEM bytes.
func splitPEMCertPair(raw []byte) (certPEM, keyPEM []byte, err error) {
	rest := raw
	var certBuf, keyBuf bytes.Buffer
	certCount, keyCount := 0, 0
	for {
		var blk *pem.Block
		blk, rest = pem.Decode(rest)
		if blk == nil {
			break
		}
		switch {
		case blk.Type == "CERTIFICATE":
			certCount++
			if err := pem.Encode(&certBuf, blk); err != nil {
				return nil, nil, err
			}
		case strings.HasSuffix(blk.Type, "PRIVATE KEY"):
			keyCount++
			if keyCount > 1 {
				return nil, nil, errors.New("tailscale cert pair contains multiple private keys")
			}
			if err := pem.Encode(&keyBuf, blk); err != nil {
				return nil, nil, err
			}
		default:
			return nil, nil, fmt.Errorf("unexpected PEM block %q in certificate pair", blk.Type)
		}
	}
	if len(bytes.TrimSpace(rest)) != 0 {
		return nil, nil, errors.New("trailing non-PEM data in certificate pair")
	}
	if certCount == 0 {
		return nil, nil, errors.New("certificate pair contains no CERTIFICATE block")
	}
	if keyCount == 0 {
		return nil, nil, errors.New("certificate pair contains no PRIVATE KEY block")
	}
	return certBuf.Bytes(), keyBuf.Bytes(), nil
}

func tailscaleFetchCertPair(ctx context.Context, domain string) (certPEM, keyPEM []byte, err error) {
	domain = normalizeTapHostname(domain)
	if !isMagicDNSHostname(domain) {
		return nil, nil, fmt.Errorf("invalid Tailscale certificate domain %q", domain)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	fetchCtx, cancel := context.WithTimeout(ctx, tapCertFetchTimeout)
	defer cancel()

	apiPath := "/localapi/v0/cert/" + url.PathEscape(domain) + "?type=pair"
	if body, status, handled, lerr := tailscaleLocalAPIGetTimeout(fetchCtx, apiPath, tapCertFetchTimeout); handled {
		if lerr != nil {
			return nil, nil, fmt.Errorf("tailscale cert %s: %w", domain, lerr)
		}
		if status != http.StatusOK {
			msg := strings.TrimSpace(string(body))
			if status == http.StatusUnauthorized || status == http.StatusForbidden {
				return nil, nil, fmt.Errorf("tailscale cert %s: localapi HTTP %d (%s); set TS_PERMIT_CERT_UID in tailscaled or provide [tap] tls_cert_file and tls_key_file", domain, status, msg)
			}
			return nil, nil, fmt.Errorf("tailscale cert %s: localapi HTTP %d: %s", domain, status, msg)
		}
		return splitPEMCertPair(body)
	}

	tmpDir, err := os.MkdirTemp("", "qm-tscert-*")
	if err != nil {
		return nil, nil, fmt.Errorf("tailscale cert temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)
	if err := os.Chmod(tmpDir, 0o700); err != nil {
		return nil, nil, err
	}
	crtPath := filepath.Join(tmpDir, "cert.crt")
	keyPath := filepath.Join(tmpDir, "cert.key")
	cmd := exec.CommandContext(fetchCtx, "tailscale", "cert", "--cert-file", crtPath, "--key-file", keyPath, domain)
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, nil, fmt.Errorf("tailscale cert %s: %w (%s)", domain, err, strings.TrimSpace(string(out)))
	}
	certPEM, err = os.ReadFile(crtPath)
	if err != nil {
		return nil, nil, fmt.Errorf("read tailscale cert: %w", err)
	}
	keyPEM, err = os.ReadFile(keyPath)
	if err != nil {
		return nil, nil, fmt.Errorf("read tailscale key: %w", err)
	}
	return certPEM, keyPEM, nil
}

// tapResolveTLSDomain determines the exact MagicDNS hostname used for HTTPS
// URLs, certificate validation, and the default WebAuthn RP ID. It fails
// closed rather than falling back to an IP literal.
func tapResolveTLSDomain(cfg TapConfig) (string, error) {
	if raw := strings.TrimSpace(cfg.TLSDomain); raw != "" {
		norm := normalizeTapHostname(raw)
		if !isMagicDNSHostname(norm) {
			return "", fmt.Errorf("[tap] tls_domain %q is not a valid hostname", raw)
		}
		return norm, nil
	}
	if domains, err := tapOwnCertDomains(); err == nil && len(domains) > 0 {
		return domains[0], nil
	} else if strings.TrimSpace(cfg.TLSCertFile) == "" {
		return "", err
	}
	// Explicit tls_cert_file + tls_key_file without CertDomains: try MagicDNS
	// name, then fall back to the leaf certificate's first valid DNS SAN.
	if name, err := tapOwnDNSName(); err == nil && isMagicDNSHostname(normalizeTapHostname(name)) {
		return normalizeTapHostname(name), nil
	}
	if certFile := strings.TrimSpace(cfg.TLSCertFile); certFile != "" {
		if raw, err := os.ReadFile(certFile); err == nil {
			if blk, _ := pem.Decode(raw); blk != nil && blk.Type == "CERTIFICATE" {
				if leaf, err := x509.ParseCertificate(blk.Bytes); err == nil {
					for _, san := range leaf.DNSNames {
						norm := normalizeTapHostname(san)
						if isMagicDNSHostname(norm) {
							return norm, nil
						}
					}
				}
			}
		}
	}
	return "", errors.New("could not determine Tailscale HTTPS domain (set [tap] tls_domain or enable Tailscale MagicDNS + HTTPS Certificates)")
}

// tapHTTPSBaseFor returns the canonical HTTPS base URL for domain and port,
// omitting ":443" on the standard HTTPS port so browser Origins match verbatim.
func tapHTTPSBaseFor(domain string, port int) string {
	domain = normalizeTapHostname(domain)
	if port == 443 {
		return "https://" + domain
	}
	return "https://" + net.JoinHostPort(domain, strconv.Itoa(port))
}

func parseAndValidateTapCert(certPEM, keyPEM []byte, domain string, now time.Time) (*tls.Certificate, *x509.Certificate, error) {
	domain = normalizeTapHostname(domain)
	if !isMagicDNSHostname(domain) {
		return nil, nil, fmt.Errorf("invalid TLS domain %q", domain)
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid TLS key pair: %w", err)
	}
	if len(pair.Certificate) == 0 {
		return nil, nil, errors.New("TLS key pair has no certificates")
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, nil, fmt.Errorf("parse leaf certificate: %w", err)
	}
	pair.Leaf = leaf
	if err := leaf.VerifyHostname(domain); err != nil {
		return nil, nil, fmt.Errorf("TLS certificate does not match domain %q: %w", domain, err)
	}
	if now.Before(leaf.NotBefore) {
		return nil, nil, fmt.Errorf("TLS certificate for %s is not valid until %s", domain, leaf.NotBefore.UTC().Format(time.RFC3339))
	}
	if !now.Before(leaf.NotAfter) {
		return nil, nil, fmt.Errorf("TLS certificate for %s expired at %s", domain, leaf.NotAfter.UTC().Format(time.RFC3339))
	}
	return &pair, leaf, nil
}

type tapCertManager struct {
	domain        string
	certFile      string // explicit file mode when non-empty
	keyFile       string
	cacheDir      string // automatic Tailscale cache dir when file mode is off
	fetch         func(ctx context.Context, domain string) (certPEM, keyPEM []byte, err error)
	now           func() time.Time
	logf          func(format string, args ...any)
	renewInterval time.Duration
	renewBefore   time.Duration

	current  atomic.Pointer[tls.Certificate]
	reloadMu sync.Mutex
}

func newTapCertManager(cfg TapConfig, logf func(format string, args ...any)) (*tapCertManager, error) {
	if !cfg.TLS {
		return nil, errors.New("tap TLS is disabled")
	}
	if err := validateTapTLSAndWebAuthn(cfg); err != nil {
		return nil, err
	}
	domain, err := tapResolveTLSDomain(cfg)
	if err != nil {
		return nil, err
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	mgr := &tapCertManager{
		domain:        domain,
		certFile:      strings.TrimSpace(cfg.TLSCertFile),
		keyFile:       strings.TrimSpace(cfg.TLSKeyFile),
		cacheDir:      tapTLSDir(),
		fetch:         tapFetchTailscaleCert,
		now:           time.Now,
		logf:          logf,
		renewInterval: tapCertDefaultRenewInterval,
		renewBefore:   tapCertDefaultRenewBefore,
	}
	return mgr, nil
}

func (m *tapCertManager) cachePaths() (certPath, keyPath, lockPath string) {
	return filepath.Join(m.cacheDir, m.domain+".crt"),
		filepath.Join(m.cacheDir, m.domain+".key"),
		filepath.Join(m.cacheDir, "lease")
}

func (m *tapCertManager) needsRenewal(leaf *x509.Certificate, now time.Time) bool {
	if leaf == nil {
		return true
	}
	remaining := leaf.NotAfter.Sub(now)
	if remaining <= 0 {
		return true
	}
	threshold := m.renewBefore
	if threshold <= 0 {
		threshold = tapCertDefaultRenewBefore
	}
	if lifetime := leaf.NotAfter.Sub(leaf.NotBefore); lifetime > 0 && lifetime/3 < threshold {
		threshold = lifetime / 3
	}
	return remaining <= threshold
}

func writePrivateFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := rpcPrivateDir(dir); err != nil {
		return err
	}
	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmp := path + ".tmp-" + hex.EncodeToString(rnd[:])
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func (m *tapCertManager) readCachedPair() (certPEM, keyPEM []byte, err error) {
	certPath, keyPath, lockPath := m.cachePaths()
	if _, statErr := os.Stat(certPath); statErr != nil {
		return nil, nil, statErr
	}
	if err := rpcPrivateDir(m.cacheDir); err != nil {
		return nil, nil, err
	}
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, nil, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_SH); err != nil {
		return nil, nil, err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	certPEM, err = os.ReadFile(certPath)
	if err != nil {
		return nil, nil, err
	}
	keyPEM, err = os.ReadFile(keyPath)
	if err != nil {
		return nil, nil, err
	}
	return certPEM, keyPEM, nil
}

func (m *tapCertManager) writeCachedPair(certPEM, keyPEM []byte) error {
	certPath, keyPath, lockPath := m.cachePaths()
	if err := rpcPrivateDir(m.cacheDir); err != nil {
		return err
	}
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	if err := writePrivateFileAtomic(keyPath, keyPEM); err != nil {
		return err
	}
	if err := writePrivateFileAtomic(certPath, certPEM); err != nil {
		return err
	}
	return nil
}

func (m *tapCertManager) loadFromFiles(now time.Time) (*tls.Certificate, *x509.Certificate, error) {
	certPEM, err := os.ReadFile(m.certFile)
	if err != nil {
		return nil, nil, fmt.Errorf("read tls_cert_file %s: %w", m.certFile, err)
	}
	keyPEM, err := os.ReadFile(m.keyFile)
	if err != nil {
		return nil, nil, fmt.Errorf("read tls_key_file %s: %w", m.keyFile, err)
	}
	return parseAndValidateTapCert(certPEM, keyPEM, m.domain, now)
}

// loadInitial populates the initial certificate and fails closed if no valid
// non-expired certificate for m.domain can be obtained.
func (m *tapCertManager) loadInitial(ctx context.Context) error {
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()
	now := m.now()

	if m.certFile != "" {
		pair, _, err := m.loadFromFiles(now)
		if err != nil {
			return err
		}
		m.current.Store(pair)
		return nil
	}

	// Automatic Tailscale mode: prefer a fresh valid cached cert on disk;
	// fetch a new pair if missing, invalid, or within the renewal window.
	var fallbackPair *tls.Certificate
	if cPEM, kPEM, err := m.readCachedPair(); err == nil {
		if pair, leaf, perr := parseAndValidateTapCert(cPEM, kPEM, m.domain, now); perr == nil {
			if !m.needsRenewal(leaf, now) {
				m.current.Store(pair)
				return nil
			}
			fallbackPair = pair
		}
	}

	cPEM, kPEM, err := m.fetch(ctx, m.domain)
	if err != nil {
		if fallbackPair != nil {
			m.logf("tap tls: renewal for %s failed (%v); serving still-valid cached cert expiring %s", m.domain, err, fallbackPair.Leaf.NotAfter.UTC().Format(time.RFC3339))
			m.current.Store(fallbackPair)
			return nil
		}
		return err
	}
	pair, _, err := parseAndValidateTapCert(cPEM, kPEM, m.domain, now)
	if err != nil {
		if fallbackPair != nil {
			m.logf("tap tls: fetched cert for %s invalid (%v); serving still-valid cached cert", m.domain, err)
			m.current.Store(fallbackPair)
			return nil
		}
		return err
	}
	if err := m.writeCachedPair(cPEM, kPEM); err != nil {
		m.logf("tap tls: could not cache cert for %s to disk: %v", m.domain, err)
	}
	m.current.Store(pair)
	return nil
}

// reloadOnce refreshes the active certificate in memory (and on disk in
// automatic Tailscale mode) when explicit files change or the active cert
// enters its renewal window.
func (m *tapCertManager) reloadOnce(ctx context.Context) error {
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()
	now := m.now()

	if m.certFile != "" {
		pair, _, err := m.loadFromFiles(now)
		if err != nil {
			return err
		}
		m.current.Store(pair)
		return nil
	}

	cur := m.current.Load()
	if cur != nil && cur.Leaf != nil && !m.needsRenewal(cur.Leaf, now) {
		return nil
	}
	cPEM, kPEM, err := m.fetch(ctx, m.domain)
	if err != nil {
		return err
	}
	pair, _, err := parseAndValidateTapCert(cPEM, kPEM, m.domain, now)
	if err != nil {
		return err
	}
	if err := m.writeCachedPair(cPEM, kPEM); err != nil {
		m.logf("tap tls: could not cache renewed cert for %s to disk: %v", m.domain, err)
	}
	m.current.Store(pair)
	m.logf("tap tls: renewed certificate for %s (valid until %s)", m.domain, pair.Leaf.NotAfter.UTC().Format(time.RFC3339))
	return nil
}

func (m *tapCertManager) startBackground(ctx context.Context) {
	interval := m.renewInterval
	if interval <= 0 {
		interval = tapCertDefaultRenewInterval
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := m.reloadOnce(ctx); err != nil {
					m.logf("tap tls: background reload for %s failed: %v", m.domain, err)
				}
			}
		}
	}()
}

func (m *tapCertManager) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	cert := m.current.Load()
	if cert == nil {
		return nil, fmt.Errorf("tap tls: no certificate loaded for %s", m.domain)
	}
	if cert.Leaf != nil && !m.now().Before(cert.Leaf.NotAfter) {
		return nil, fmt.Errorf("tap tls: certificate for %s expired at %s", m.domain, cert.Leaf.NotAfter.UTC().Format(time.RFC3339))
	}
	return cert, nil
}

func (m *tapCertManager) tlsConfig() *tls.Config {
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: m.GetCertificate,
	}
}

// tapListener wraps a bound net.Listener so Close stops background cert
// renewal cleanly alongside closing the network listener.
type tapListener struct {
	net.Listener
	closeOnce sync.Once
	onClose   func()
}

func (l *tapListener) Close() error {
	l.closeOnce.Do(func() {
		if l.onClose != nil {
			l.onClose()
		}
	})
	return l.Listener.Close()
}
