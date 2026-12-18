package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// Approval taps: the operator answers a worker's approval prompt — or its needs_me
// question (with or without enumerated options, tapquestion.go) — from a
// phone by tapping a signed, one-time link. The link is bound to one bead, one
// prompt or question instance (its --expect hash) and an option (or free-text
// choice for needs_me questions); the handler runs on this machine's Tailscale
// address only, checks the tapping device with `tailscale whois` against
// [tap] devices, and answers through answerPromptVia or answerNeedsMeTextVia,
// so every guard of the guarded paths — the hash re-read, the wait for the
// prompt to clear, the audit note and the journal — applies unchanged. A
// tap is the operator's answer (`--by <operator>`); the note records the device as the
// identity evidence. See docs/approval-taps.md. Off unless [tap] enabled;
// only prompts parsePrompt recognizes (or a pi worker's ask) and live
// needs_me questions (never RUN: commands) can be tapped.

const (
	defaultTapPort  = 8642
	tapPostMaxBytes = 64 * 1024
)

// tapTTL bounds a link's life. The prompt hash is the real guard — a link
// for a prompt that has changed or cleared is refused whenever it arrives —
// so the TTL only retires links left lying around in old messages.
const tapTTL = 15 * time.Minute

func tapDir() string        { return filepath.Join(stateDir(), "tap") }
func tapSecretPath() string { return filepath.Join(tapDir(), "secret") }
func tapUsedPath() string   { return filepath.Join(tapDir(), "used.json") }

// tapSecret is the HMAC key for tap links: created on first use, 0600, in
// the state dir. Deleting it revokes every outstanding link.
func tapSecret() ([]byte, error) {
	if b, err := os.ReadFile(tapSecretPath()); err == nil {
		if len(b) < 16 {
			return nil, fmt.Errorf("tap secret at %s is too short; delete it and quartermaster will make a new one", tapSecretPath())
		}
		return b, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := rpcPrivateDir(tapDir()); err != nil {
		return nil, err
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	// O_EXCL: two first runs racing must not leave different keys behind.
	f, err := os.OpenFile(tapSecretPath(), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return os.ReadFile(tapSecretPath())
		}
		return nil, err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return nil, err
	}
	return b, f.Close()
}

// What a tap answers: a worker's approval prompt, or its needs_me question.
const (
	tapKindPrompt   = "p"
	tapKindQuestion = "q"
)

// tapClaims is what a link carries, signed: one prompt or question instance
// of one bead, one option, an expiry and a nonce spent on first use.
type tapClaims struct {
	Kind   string // tapKindPrompt or tapKindQuestion
	Bead   string
	Hash   string
	Choice string // the option's number, as answerPrompt takes it
	Exp    time.Time
	Nonce  string
}

func (c tapClaims) payload() string {
	return strings.Join([]string{c.Kind, c.Bead, c.Hash, c.Choice, strconv.FormatInt(c.Exp.Unix(), 10), c.Nonce}, "|")
}

func tapSign(secret []byte, payload string) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func mintTapToken(secret []byte, bead, hash, choice string, now time.Time) (string, tapClaims, error) {
	return mintTapTokenKind(secret, tapKindPrompt, bead, hash, choice, now)
}

func mintTapTokenKind(secret []byte, kind, bead, hash, choice string, now time.Time) (string, tapClaims, error) {
	if kind != tapKindPrompt && kind != tapKindQuestion {
		return "", tapClaims{}, fmt.Errorf("tap link kind %q is not usable", kind)
	}
	if kind == tapKindPrompt && choice == tapChoiceFreeText {
		return "", tapClaims{}, errors.New("approval prompt tap links do not allow free text")
	}
	for _, f := range []string{bead, hash, choice} {
		if f == "" || strings.Contains(f, "|") {
			return "", tapClaims{}, fmt.Errorf("tap link field %q is not usable", f)
		}
	}
	var n [8]byte
	if _, err := rand.Read(n[:]); err != nil {
		return "", tapClaims{}, err
	}
	c := tapClaims{Kind: kind, Bead: bead, Hash: hash, Choice: choice, Exp: now.Add(tapTTL), Nonce: hex.EncodeToString(n[:])}
	p := c.payload()
	return base64.RawURLEncoding.EncodeToString([]byte(p)) + "." + tapSign(secret, p), c, nil
}

var errTapExpired = errors.New("this tap link has expired")

func parseTapToken(secret []byte, token string, now time.Time) (tapClaims, error) {
	enc, sig, ok := strings.Cut(token, ".")
	if !ok {
		return tapClaims{}, errors.New("not a tap link")
	}
	p, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return tapClaims{}, errors.New("not a tap link")
	}
	if !hmac.Equal([]byte(sig), []byte(tapSign(secret, string(p)))) {
		return tapClaims{}, errors.New("this tap link's signature does not check out")
	}
	f := strings.Split(string(p), "|")
	// Links minted before question taps carry no kind: five fields, a prompt.
	if len(f) == 5 {
		f = append([]string{tapKindPrompt}, f...)
	}
	if len(f) != 6 || (f[0] != tapKindPrompt && f[0] != tapKindQuestion) || f[1] == "" || f[2] == "" || f[3] == "" || f[5] == "" {
		return tapClaims{}, errors.New("not a tap link")
	}
	if f[0] == tapKindPrompt && f[3] == tapChoiceFreeText {
		return tapClaims{}, errors.New("not a tap link")
	}
	exp, err := strconv.ParseInt(f[4], 10, 64)
	if err != nil {
		return tapClaims{}, errors.New("not a tap link")
	}
	c := tapClaims{Kind: f[0], Bead: f[1], Hash: f[2], Choice: f[3], Exp: time.Unix(exp, 0), Nonce: f[5]}
	if now.After(c.Exp) {
		return c, errTapExpired
	}
	return c, nil
}

// consumeTapNonce spends nonce until exp, reporting whether it was already
// spent. Spent nonces are kept only until their link would have expired:
// past that the expiry check refuses the replay on its own.
func consumeTapNonce(nonce string, exp time.Time, now time.Time) (bool, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return false, err
	} else if ok {
		return rt.ops.ConsumeTapNonce(context.Background(), nonce, exp, now)
	}
	if err := rpcPrivateDir(tapDir()); err != nil {
		return false, err
	}
	lock, err := os.OpenFile(filepath.Join(tapDir(), "lease"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return false, err
	}
	used := map[string]int64{}
	if err := rpcLoad(tapUsedPath(), &used); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	for n, e := range used {
		if now.Unix() > e {
			delete(used, n)
		}
	}
	if _, seen := used[nonce]; seen {
		return true, nil
	}
	used[nonce] = exp.Unix()
	if err := rpcSave(tapUsedPath(), used); err != nil {
		return false, err
	}
	return false, nil
}

// tapIdentity is who a tap came from, by Tailscale: the node's name and its
// owner's login, plus optional node identifiers for strict self-host exclusion.
type tapIdentity struct {
	Device   string
	User     string
	NodeID   string
	NodeName string
	NodeKey  string

	// Populated only for self-host W3C WebAuthn passkey sessions.
	SelfHost     bool
	SessionID    string
	PasskeyID    string
	PasskeyLabel string
}

// tapSelfIdentity identifies this host on the tailnet so /v1/* routes can
// explicitly refuse requests originating from the host machine itself even if
// the host name were mistakenly placed in [tap] devices.
type tapSelfIdentity struct {
	IPs      []net.IP
	Device   string
	HostName string
	NodeName string
	NodeID   string
	NodeKey  string
}

func (self tapSelfIdentity) valid() error {
	validIPs := 0
	for _, ip := range self.IPs {
		if isTailnetIP(ip) {
			validIPs++
		}
	}
	if validIPs == 0 {
		return errors.New("host self-identity has no tailnet IP")
	}
	if strings.TrimSpace(nodeShortName(self.Device)) == "" {
		return errors.New("host self-identity has no node name")
	}
	return nil
}

func (self tapSelfIdentity) matchesIP(peerIP net.IP) bool {
	if peerIP == nil {
		return false
	}
	for _, ip := range self.IPs {
		if ip != nil && peerIP.Equal(ip) {
			return true
		}
	}
	return false
}

func (self tapSelfIdentity) matchesIdentity(ident tapIdentity) bool {
	if (self.NodeID != "" && ident.NodeID == self.NodeID) ||
		(self.NodeKey != "" && ident.NodeKey == self.NodeKey) {
		return true
	}
	if self.NodeName != "" && ident.NodeName != "" &&
		strings.EqualFold(strings.TrimSuffix(self.NodeName, "."), strings.TrimSuffix(ident.NodeName, ".")) {
		return true
	}
	return tapShortNameOverlaps(
		[]string{self.Device, self.HostName, self.NodeName},
		[]string{ident.Device, ident.NodeName},
	)
}

func tapShortNameOverlaps(a, b []string) bool {
	for _, x := range a {
		sx := nodeShortName(x)
		if sx == "" {
			continue
		}
		for _, y := range b {
			if sy := nodeShortName(y); sy != "" && strings.EqualFold(sx, sy) {
				return true
			}
		}
	}
	return false
}

// tailscaleSocketPaths lists the standard Unix socket paths for tailscaled.
// Tests may override it to target a fake LocalAPI listener or force CLI fallback.
var tailscaleSocketPaths = []string{
	"/var/run/tailscale/tailscaled.sock",
	"/run/tailscale/tailscaled.sock",
}

func findTailscaleSocket() string {
	for _, p := range tailscaleSocketPaths {
		if fi, err := os.Stat(p); err == nil && fi.Mode()&os.ModeSocket != 0 {
			return p
		}
	}
	return ""
}

// tailscaleLocalAPIGet queries the local tailscaled Unix socket. It returns
// handled=false when no socket is present or dialing fails, signaling the
// caller to fall back to the tailscale CLI.
func tailscaleLocalAPIGet(ctx context.Context, path string) (body []byte, status int, handled bool, err error) {
	sock := findTailscaleSocket()
	if sock == "" {
		return nil, 0, false, nil
	}
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	var dialFailed bool
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, "unix", sock)
			if err != nil {
				dialFailed = true
			}
			return conn, err
		},
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://local-tailscaled.sock"+path, nil)
	if err != nil {
		return nil, 0, false, err
	}
	resp, err := client.Do(req)
	if err != nil {
		if dialFailed {
			return nil, 0, false, nil
		}
		return nil, 0, true, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, resp.StatusCode, true, err
	}
	return data, resp.StatusCode, true, nil
}

func parseTailscaleWhoisJSON(ip string, data []byte) (tapIdentity, error) {
	var w struct {
		Node struct {
			Name     string `json:"Name"`
			StableID string `json:"StableID"`
			Key      string `json:"Key"`
		} `json:"Node"`
		UserProfile struct {
			LoginName string `json:"LoginName"`
		} `json:"UserProfile"`
	}
	if err := json.Unmarshal(data, &w); err != nil {
		return tapIdentity{}, fmt.Errorf("tailscale whois %s: %w", ip, err)
	}
	if w.Node.Name == "" {
		return tapIdentity{}, fmt.Errorf("tailscale whois %s: no node", ip)
	}
	nodeName := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(w.Node.Name), "."))
	return tapIdentity{
		Device:   nodeShortName(w.Node.Name),
		User:     w.UserProfile.LoginName,
		NodeID:   strings.TrimSpace(w.Node.StableID),
		NodeName: nodeName,
		NodeKey:  strings.TrimSpace(w.Node.Key),
	}, nil
}

func tailscaleWhois(ip string) (tapIdentity, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if body, status, handled, err := tailscaleLocalAPIGet(ctx, "/localapi/v0/whois?addr="+url.QueryEscape(ip)); handled {
		if err != nil {
			return tapIdentity{}, fmt.Errorf("tailscale whois %s: %w", ip, err)
		}
		if status != http.StatusOK {
			return tapIdentity{}, fmt.Errorf("tailscale whois %s: localapi HTTP %d: %s", ip, status, strings.TrimSpace(string(body)))
		}
		return parseTailscaleWhoisJSON(ip, body)
	}
	out, err := exec.CommandContext(ctx, "tailscale", "whois", "--json", ip).Output()
	if err != nil {
		return tapIdentity{}, fmt.Errorf("tailscale whois %s: %w", ip, err)
	}
	return parseTailscaleWhoisJSON(ip, out)
}

// nodeShortName is a Tailscale node name without its tailnet domain:
// "iphone181.shire.example.ts.net." is "iphone181".
func nodeShortName(name string) string {
	name = strings.TrimSuffix(name, ".")
	short, _, _ := strings.Cut(name, ".")
	return short
}

func tapDeviceAllowed(devices []string, device string) bool {
	for _, d := range devices {
		if strings.EqualFold(nodeShortName(d), device) {
			return true
		}
	}
	return false
}

var (
	tailnetV4 = net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}
	tailnetV6 = net.IPNet{IP: net.ParseIP("fd7a:115c:a1e0::"), Mask: net.CIDRMask(48, 128)}
)

func isTailnetIP(ip net.IP) bool {
	return ip != nil && (tailnetV4.Contains(ip) || tailnetV6.Contains(ip))
}

// tapOwnIP resolves this machine's own Tailscale address; tests replace it.
var tapOwnIP = tailscaleIPv4

// tailscaleIPv4 is this machine's own Tailscale address, the only one the
// tap endpoint listens on. No tailnet, no listener: it fails closed rather
// than falling back to every interface.
func tailscaleIPv4() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if body, status, handled, err := tailscaleLocalAPIGet(ctx, "/localapi/v0/status?peers=false"); handled && err == nil && status == http.StatusOK {
		var st struct {
			TailscaleIPs []string `json:"TailscaleIPs"`
		}
		if json.Unmarshal(body, &st) == nil {
			for _, raw := range st.TailscaleIPs {
				if ip := net.ParseIP(strings.TrimSpace(raw)); ip != nil && ip.To4() != nil && isTailnetIP(ip) {
					return ip.To4().String(), nil
				}
			}
		}
	}
	out, err := exec.CommandContext(ctx, "tailscale", "ip", "-4").Output()
	if err != nil {
		return "", fmt.Errorf("tailscale ip -4: %w", err)
	}
	s := strings.TrimSpace(string(out))
	s, _, _ = strings.Cut(s, "\n")
	if ip := net.ParseIP(s); ip == nil || !isTailnetIP(ip) {
		return "", fmt.Errorf("tailscale ip -4 said %q, not a tailnet address", s)
	}
	return s, nil
}

// tapOwnIdentity resolves this machine's own Tailscale IPs and node identity
// for explicit code-level self-host exclusion; tests replace it.
var tapOwnIdentity = tailscaleSelfIdentity

func tailscaleSelfIdentity() (tapSelfIdentity, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if body, status, handled, err := tailscaleLocalAPIGet(ctx, "/localapi/v0/status?peers=false"); handled {
		if err != nil {
			return tapSelfIdentity{}, fmt.Errorf("tailscale status: %w", err)
		}
		if status != http.StatusOK {
			return tapSelfIdentity{}, fmt.Errorf("tailscale status: localapi HTTP %d", status)
		}
		return parseTailscaleSelfIdentity(body)
	}
	out, err := exec.CommandContext(ctx, "tailscale", "status", "--json", "--peers=false").Output()
	if err != nil {
		return tapSelfIdentity{}, fmt.Errorf("tailscale status --json: %w", err)
	}
	return parseTailscaleSelfIdentity(out)
}

func parseTailscaleSelfIdentity(data []byte) (tapSelfIdentity, error) {
	var st struct {
		TailscaleIPs []string `json:"TailscaleIPs"`
		Self         *struct {
			ID           string   `json:"ID"`
			PublicKey    string   `json:"PublicKey"`
			HostName     string   `json:"HostName"`
			DNSName      string   `json:"DNSName"`
			TailscaleIPs []string `json:"TailscaleIPs"`
		} `json:"Self"`
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return tapSelfIdentity{}, fmt.Errorf("tailscale status: %w", err)
	}
	if st.Self == nil {
		return tapSelfIdentity{}, errors.New("tailscale status: no Self node")
	}
	seen := map[string]bool{}
	var ips []net.IP
	addIPs := func(raws []string) {
		for _, raw := range raws {
			ip := net.ParseIP(strings.TrimSpace(raw))
			if ip == nil || !isTailnetIP(ip) {
				continue
			}
			if ip4 := ip.To4(); ip4 != nil {
				ip = ip4
			}
			key := ip.String()
			if !seen[key] {
				seen[key] = true
				ips = append(ips, ip)
			}
		}
	}
	addIPs(st.Self.TailscaleIPs)
	addIPs(st.TailscaleIPs)

	nodeName := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(st.Self.DNSName), "."))
	hostName := strings.ToLower(strings.TrimSpace(st.Self.HostName))
	device := nodeShortName(nodeName)
	if device == "" {
		device = nodeShortName(hostName)
	}
	self := tapSelfIdentity{
		IPs:      ips,
		Device:   device,
		HostName: hostName,
		NodeName: nodeName,
		NodeID:   strings.TrimSpace(st.Self.ID),
		NodeKey:  strings.TrimSpace(st.Self.PublicKey),
	}
	if err := self.valid(); err != nil {
		return tapSelfIdentity{}, fmt.Errorf("tailscale status: %w", err)
	}
	return self, nil
}

// tapOwnDNSName resolves this machine's own MagicDNS name; tests replace it.
var tapOwnDNSName = tailscaleDNSName

// tailscaleDNSName is this machine's MagicDNS name, the host tap links and
// the Web Inbox URL carry: Self.DNSName from tailscale status, trailing dot
// trimmed. It errs when MagicDNS is off for the tailnet or the name is empty
// or not a hostname, and callers then fall back to the Tailscale IPv4
// address. It only names the host in URLs: the listener still binds the
// address from tailscaleIPv4, and who may connect is unchanged.
func tailscaleDNSName() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if body, status, handled, err := tailscaleLocalAPIGet(ctx, "/localapi/v0/status?peers=false"); handled {
		if err != nil {
			return "", fmt.Errorf("tailscale status: %w", err)
		}
		if status != http.StatusOK {
			return "", fmt.Errorf("tailscale status: localapi HTTP %d", status)
		}
		return parseTailscaleDNSName(body)
	}
	out, err := exec.CommandContext(ctx, "tailscale", "status", "--json", "--peers=false").Output()
	if err != nil {
		return "", fmt.Errorf("tailscale status --json: %w", err)
	}
	return parseTailscaleDNSName(out)
}

// parseTailscaleDNSName reads Self.DNSName out of `tailscale status --json`
// (or LocalAPI status). A status without CurrentTailnet (an older
// tailscaled) is taken at its Self.DNSName.
func parseTailscaleDNSName(data []byte) (string, error) {
	var st struct {
		Self *struct {
			DNSName string `json:"DNSName"`
		} `json:"Self"`
		CurrentTailnet *struct {
			MagicDNSEnabled bool `json:"MagicDNSEnabled"`
		} `json:"CurrentTailnet"`
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return "", fmt.Errorf("tailscale status: %w", err)
	}
	if st.CurrentTailnet != nil && !st.CurrentTailnet.MagicDNSEnabled {
		return "", errors.New("tailscale status: MagicDNS is off for this tailnet")
	}
	if st.Self == nil {
		return "", errors.New("tailscale status: no Self node")
	}
	name := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(st.Self.DNSName), "."))
	if name == "" {
		return "", errors.New("tailscale status: Self has no DNSName")
	}
	if !isMagicDNSHostname(name) {
		return "", fmt.Errorf("tailscale status: DNSName %q is not a hostname", name)
	}
	return name, nil
}

// isMagicDNSHostname reports whether name is a fully qualified hostname fit
// for a URL host: dot-separated LDH labels of 1-63 characters, at least two
// labels, 253 characters at most, and not an IP literal.
func isMagicDNSHostname(name string) bool {
	if len(name) > 253 || net.ParseIP(name) != nil {
		return false
	}
	labels := strings.Split(name, ".")
	if len(labels) < 2 {
		return false
	}
	for _, l := range labels {
		if !isLDHLabel(l) {
			return false
		}
	}
	return true
}

// isLDHLabel reports whether l is one lowercase DNS label: letters, digits
// and inner hyphens, 1-63 characters.
func isLDHLabel(l string) bool {
	if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
		return false
	}
	for _, r := range l {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}

// tapLinkHost is the host a tap URL carries: this machine's MagicDNS name,
// or its Tailscale address ip when MagicDNS is off or the name is
// unavailable.
func tapLinkHost(ip string) string {
	if name, err := tapOwnDNSName(); err == nil && name != "" {
		return name
	}
	return ip
}

// tapBaseFor is the base of every tap URL for a tap endpoint on ip:port.
func tapBaseFor(ip string, port int) string {
	return "http://" + net.JoinHostPort(tapLinkHost(ip), strconv.Itoa(port))
}

type tapServer struct {
	// deskActions remembers immediate desk actions by ID and key
	// (tapdesk_actions.go); deskActionMu serializes them.
	deskActions  deskActionLog
	deskActionMu sync.Mutex
	// noLinks builds snapshots without signed answer links: for a reader
	// that only wants what is waiting (the ticker's decision reconcile),
	// which then needs no tap secret.
	noLinks            bool
	cfg                TapConfig
	fullCfg            Config
	env                promptEnv
	inbox              *tapInboxEnv
	autonomy           *tapAutonomyEnv
	deskClose          *tapCloseEnv
	deskTasks          *tapTaskEnv
	deskDial           func() (*DeskDaemonClient, bool)
	workerOpen         func(task string) (string, error) // nil opens through herdr (workers.go)
	base               string                            // "http(s)://<magicdns-name-or-tailnet-ip>:<port>" when known from listener bind
	boundIP            net.IP
	tlsEnabled         bool
	tlsDomain          string
	certMgr            *tapCertManager
	secret             []byte
	secretPath         string
	whois              func(ip string) (tapIdentity, error)
	selfIdentity       func() (tapSelfIdentity, error)
	tapPolicy          func() (TapConfig, error)
	consume            func(nonce string, exp time.Time, now time.Time) (bool, error)
	now                func() time.Time
	logf               func(format string, args ...any)
	v1CursorKey        []byte
	v1StateDir         string // test-only override for run projector fixture dirs; production uses stateDir() everywhere
	v1Lineage          string
	v1Inbox            string
	v1WaitPoll         time.Duration
	v1SSETick          time.Duration
	v1RevocationGen    func(device string) string
	v1AfterEventsWait  func() // test-only hook invoked right after waitEventLogScoped returns
	v1Authority        *waitauthority.Engine
	v1FenceTerm        uint64
	v1T2bMu            sync.Mutex
	v1AnswerCommitMu   sync.Mutex
	v1Presentations    map[string]v1PresentationNonce
	v1ChallengeMeta    map[string]v1ChallengePresentationBinding
	v1AnswerIdem       map[string]v1T2bIdemRecord
	policyMu           sync.RWMutex
	webAuthnMu         sync.Mutex
	webAuthnSessions   map[string]*tapWebAuthnSession
	webAuthnChallenges map[string]*tapWebAuthnChallenge
	inboxCache         tapInboxCache
	// mu serializes answers: two links for one prompt are both live until the
	// prompt clears, and without it two near-simultaneous taps could both
	// read the prompt before either answers it.
	mu sync.Mutex
}

func newTapServer(cfg TapConfig, env promptEnv) (*tapServer, error) {
	return newTapServerWithConfig(Config{Tap: cfg}, env, nil)
}

func newTapServerWithConfig(cfg Config, env promptEnv, inbox *tapInboxEnv) (*tapServer, error) {
	secret, err := tapSecret()
	if err != nil {
		return nil, err
	}
	cursorKey := make([]byte, cursorKeyBytes)
	if _, err := rand.Read(cursorKey); err != nil {
		return nil, err
	}
	if env.cfg.Operator == "" && cfg.Operator != "" {
		env.cfg = cfg
	}
	return &tapServer{
		cfg: cfg.Tap, fullCfg: cfg, env: env, inbox: inbox,
		secret: secret, secretPath: tapSecretPath(),
		whois:        tailscaleWhois,
		selfIdentity: func() (tapSelfIdentity, error) { return tapOwnIdentity() },
		consume:      consumeTapNonce,
		now:          time.Now,
		logf:         func(string, ...any) {},
		v1CursorKey:  cursorKey,
	}, nil
}

func isTapV1Path(p string) bool {
	return p == "/v1" || strings.HasPrefix(p, "/v1/")
}

// tapCleanPath mirrors net/http.cleanPath for non-empty slash-rooted paths so
// s.handler() can classify and intercept dirty paths before ServeMux emits an
// unauthenticated 307 canonicalization redirect.
func tapCleanPath(p string) string {
	if p == "" || p[0] != '/' {
		return ""
	}
	np := path.Clean(p)
	if p[len(p)-1] == '/' && np != "/" {
		np += "/"
	}
	return np
}

// tapPathHasDirtySegments reports whether escaped path p would trigger
// net/http.ServeMux's pre-handler 307 path-cleaning redirect (e.g.
// //evil.example, /inbox//x, /v1/../inbox, /v1/../desk, or /v1//evil.example).
func tapPathHasDirtySegments(p string) bool {
	if p == "" || p[0] != '/' || strings.Contains(p, "//") {
		return true
	}
	return tapCleanPath(p) != p
}

func (s *tapServer) handler() http.Handler {
	mux := http.NewServeMux()
	// Every legacy route a browser may display denies framing
	// (tapbrowserguard.go); /v1/* is the non-browser qmp/1 protocol.
	mux.HandleFunc("/tap", tapDenyFraming(s.handleTap))
	mux.HandleFunc("/tap/", tapDenyFraming(s.handleTap))
	mux.HandleFunc("/tap-links", tapDenyFraming(s.handleTapLinks))
	mux.HandleFunc("/tap-links/", tapDenyFraming(s.handleTapLinks))

	// Primary Tailnet Web UI & PWA mount at /desk.
	mux.HandleFunc("/desk", tapDenyFraming(s.handleDesk))
	mux.HandleFunc("/desk.json", tapDenyFraming(s.handleInboxJSON))
	mux.HandleFunc("/desk/hq", tapDenyFraming(s.handleDeskHQRedirect))
	mux.HandleFunc("/desk/manifest.webmanifest", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxManifest)))
	mux.HandleFunc("/desk/icon.svg", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxIcon)))
	mux.HandleFunc("/desk/status", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxDeskStatus)))
	mux.HandleFunc("/desk/snapshot", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxDeskSnapshot)))
	mux.HandleFunc("/desk/events", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxDeskEvents)))
	mux.HandleFunc("/desk/inputs", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxDeskInputs)))
	mux.HandleFunc("/desk/messages", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxDeskMessages)))
	mux.HandleFunc("/desk/attachments", tapDenyFraming(tapDeskSecurityHeaders(s.handleDeskAttachments)))
	mux.HandleFunc("/desk/attachments/", tapDenyFraming(tapDeskSecurityHeaders(s.handleDeskAttachments)))
	mux.HandleFunc("/desk/catchup/clear", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxCatchupClear)))
	mux.HandleFunc("/desk/rotate", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxDeskRotate)))
	mux.HandleFunc("/desk/ack", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxDeskAck)))
	mux.HandleFunc("/desk/reconcile", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxDeskReconcile)))
	mux.HandleFunc("/desk/autonomy", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxDeskAutonomy)))
	mux.HandleFunc("/desk/autonomy/assertion/options", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxDeskAutonomyAssertionOptions)))
	mux.HandleFunc("/desk/close", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxDeskClose)))
	mux.HandleFunc("/desk/actions", tapDenyFraming(tapDeskSecurityHeaders(s.handleDeskActions)))
	mux.HandleFunc("/desk/actions/", tapDenyFraming(tapDeskSecurityHeaders(s.handleDeskActions)))
	mux.HandleFunc("/desk/decisions/", tapDenyFraming(tapDeskSecurityHeaders(s.handleDeskDecisionLink)))
	mux.HandleFunc("/desk/close/assertion/options", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxDeskCloseAssertionOptions)))
	mux.HandleFunc("/desk/activity/sessions", tapDenyFraming(tapDeskSecurityHeaders(s.handleActivitySessions)))
	mux.HandleFunc("/desk/activity/sessions/stream", tapDenyFraming(tapDeskSecurityHeaders(s.handleActivitySessionsStream)))
	mux.HandleFunc("/desk/activity/sessions/open", tapDenyFraming(tapDeskSecurityHeaders(s.handleActivitySessionOpen)))
	mux.HandleFunc("/desk/stream", tapDenyFraming(tapDeskSecurityHeaders(s.handleDeskStream)))
	mux.HandleFunc("/desk/tasks", tapDenyFraming(s.handleDeskTasks))
	mux.HandleFunc("/desk/tasks/resolve", tapDenyFraming(tapDeskSecurityHeaders(s.handleDeskTasksResolve)))
	mux.HandleFunc("/desk/tasks/", tapDenyFraming(s.handleDeskTasks))
	mux.HandleFunc("/desk/plan", tapDenyFraming(s.handleInboxPlan))
	mux.HandleFunc("/desk/plan/", tapDenyFraming(s.handleInboxPlan))
	mux.HandleFunc("/desk/distill", tapDenyFraming(s.handleInboxDistill))
	mux.HandleFunc("/desk/distill/", tapDenyFraming(s.handleInboxDistill))
	mux.HandleFunc("/desk/auth/login/options", tapDenyFraming(tapDeskSecurityHeaders(s.handleWebAuthnLoginOptions)))
	mux.HandleFunc("/desk/auth/login/verify", tapDenyFraming(tapDeskSecurityHeaders(s.handleWebAuthnLoginVerify)))
	mux.HandleFunc("/desk/auth/logout", tapDenyFraming(tapDeskSecurityHeaders(s.handleWebAuthnLogout)))
	mux.HandleFunc("/desk/auth/assertion/options", tapDenyFraming(tapDeskSecurityHeaders(s.handleWebAuthnAssertionOptions)))
	mux.HandleFunc("/desk/auth/enroll", tapDenyFraming(s.handleWebAuthnEnrollPage))
	mux.HandleFunc("/desk/auth/enroll/options", tapDenyFraming(tapDeskSecurityHeaders(s.handleWebAuthnEnrollOptions)))
	mux.HandleFunc("/desk/auth/enroll/verify", tapDenyFraming(tapDeskSecurityHeaders(s.handleWebAuthnEnrollVerify)))
	mux.HandleFunc("/desk/", tapDenyFraming(tapDeskSecurityHeaders(s.handleDeskSubpath)))

	// Backwards-compatible /inbox redirects and legacy API/asset/confirm aliases.
	mux.HandleFunc("/inbox", tapDenyFraming(s.handleInboxRedirect))
	mux.HandleFunc("/inbox.json", tapDenyFraming(s.handleInboxJSON))
	mux.HandleFunc("/inbox/manifest.webmanifest", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxManifest)))
	mux.HandleFunc("/inbox/icon.svg", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxIcon)))
	mux.HandleFunc("/inbox/desk", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxDeskNotFound)))
	mux.HandleFunc("/inbox/desk/status", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxDeskStatus)))
	mux.HandleFunc("/inbox/desk/snapshot", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxDeskSnapshot)))
	mux.HandleFunc("/inbox/desk/events", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxDeskEvents)))
	mux.HandleFunc("/inbox/desk/inputs", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxDeskInputs)))
	mux.HandleFunc("/inbox/desk/messages", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxDeskMessages)))
	mux.HandleFunc("/inbox/desk/attachments", tapDenyFraming(tapDeskSecurityHeaders(s.handleDeskAttachments)))
	mux.HandleFunc("/inbox/desk/attachments/", tapDenyFraming(tapDeskSecurityHeaders(s.handleDeskAttachments)))
	mux.HandleFunc("/inbox/catchup/clear", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxCatchupClear)))
	mux.HandleFunc("/inbox/desk/rotate", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxDeskRotate)))
	mux.HandleFunc("/inbox/desk/ack", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxDeskAck)))
	mux.HandleFunc("/inbox/desk/reconcile", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxDeskReconcile)))
	mux.HandleFunc("/inbox/desk/", tapDenyFraming(tapDeskSecurityHeaders(s.handleInboxDeskNotFound)))
	mux.HandleFunc("/inbox/plan", tapDenyFraming(s.handleInboxPlan))
	mux.HandleFunc("/inbox/plan/", tapDenyFraming(s.handleInboxPlan))
	mux.HandleFunc("/inbox/distill", tapDenyFraming(s.handleInboxDistill))
	mux.HandleFunc("/inbox/distill/", tapDenyFraming(s.handleInboxDistill))
	mux.HandleFunc("/inbox/", tapDenyFraming(s.handleInboxSubpath))

	mux.HandleFunc("/events", tapDenyFraming(s.handleEvents))
	mux.HandleFunc("/v1", s.handleV1)
	mux.HandleFunc("/v1/", s.handleV1)
	mux.HandleFunc("/", tapDenyFraming(s.handleRoot))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.tlsEnabled && r.TLS != nil {
			w.Header().Set("Strict-Transport-Security", tapHSTSHeaderValue)
		}
		escaped := r.URL.EscapedPath()
		if tapPathHasDirtySegments(escaped) {
			if isTapV1Path(tapCleanPath(escaped)) {
				ident, _, ok := s.requireV1Auth(w, r)
				if !ok {
					return
				}
				if host, isWorker := s.deskWorkerHost(ident); isWorker {
					reason := fmt.Sprintf("device %s is worker host %q's tailnet node and is not allowed", sanitizeDesktopLine(ident.Device, 64), host)
					s.journalRefusal("", reason)
					writeTapV1QMPError(w, qmpErr(qmpNotAuthorized, nil, "%s", reason))
					return
				}
				writeTapV1QMPError(w, qmpErr(qmpNotFound, nil, "endpoint not found"))
				return
			}
			tapDenyFraming(func(w http.ResponseWriter, r *http.Request) {
				if _, ok := s.requireDeskAuth(w, r, false); !ok {
					return
				}
				w.Header().Set("X-Content-Type-Options", "nosniff")
				w.Header().Set("Referrer-Policy", tapReferrerPolicy)
				tapPage(w, http.StatusNotFound, "Nothing here", "No page exists at this path.")
			})(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (s *tapServer) resolveSelfIdentity() (tapSelfIdentity, error) {
	fn := s.selfIdentity
	if fn == nil {
		fn = tapOwnIdentity
	}
	self, err := fn()
	if err != nil {
		return tapSelfIdentity{}, err
	}
	if err := self.valid(); err != nil {
		return tapSelfIdentity{}, err
	}
	return self, nil
}

func (s *tapServer) checkSelfHostIP(peerIP net.IP) (tapSelfIdentity, string, bool) {
	if s.boundIP != nil && peerIP.Equal(s.boundIP) {
		return tapSelfIdentity{}, "requests from the host machine itself are not allowed", false
	}
	self, err := s.resolveSelfIdentity()
	if err != nil {
		s.logf("tap: self-identity check failed: %v", err)
		return tapSelfIdentity{}, "host self-identity could not be determined", false
	}
	if self.matchesIP(peerIP) {
		return tapSelfIdentity{}, "requests from the host machine itself are not allowed", false
	}
	return self, "", true
}

// authenticatePeer checks the fail-closed Tailnet identity boundary. When
// enforceSelfHost is true, it resolves this host's own Tailscale identity
// (failing closed on error) and explicitly excludes matching self IPs and node
// identities before checking devices. When sanitizeErrors is true (/v1/*),
// raw whois error text is logged server-side and omitted from wire responses.
func (s *tapServer) authenticatePeer(r *http.Request, devices []string, enforceSelfHost, sanitizeErrors bool) (tapIdentity, string, bool) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	peerIP := net.ParseIP(host)
	if err != nil || !isTailnetIP(peerIP) {
		return tapIdentity{}, "the tap did not come over the tailnet", false
	}
	var self tapSelfIdentity
	if enforceSelfHost {
		var reason string
		var ok bool
		self, reason, ok = s.checkSelfHostIP(peerIP)
		if !ok {
			return tapIdentity{}, reason, false
		}
	}
	ident, err := s.whois(host)
	if err != nil {
		if sanitizeErrors {
			s.logf("tap: whois failed: %v", err)
			return tapIdentity{}, "the tapping device could not be identified", false
		}
		return tapIdentity{}, "the tapping device could not be identified (" + err.Error() + ")", false
	}
	if strings.TrimSpace(ident.Device) == "" {
		return tapIdentity{}, "the tapping device could not be identified", false
	}
	if enforceSelfHost && self.matchesIdentity(ident) {
		return tapIdentity{}, fmt.Sprintf("host machine itself (%s) is not allowed", sanitizeDesktopLine(ident.Device, 64)), false
	}
	if !tapDeviceAllowed(devices, ident.Device) {
		dev := ident.Device
		if sanitizeErrors {
			dev = sanitizeDesktopLine(dev, 64)
		}
		return tapIdentity{}, fmt.Sprintf("device %s is not allowed to tap", dev), false
	}
	return ident, "", true
}

// authenticate checks the fail-closed Tailnet identity boundary shared by
// every tap and Web Inbox route: tailnet source IP, the live [tap] policy and
// signing secret (liveTapGate, shared with /v1 so device removal, a disabled
// [tap] section or a rotated secret revokes legacy routes at once, not at
// restart), code-level FC-2 self-host exclusion, successful `tailscale
// whois`, and explicit membership in the live device list. It runs before
// any handler inspects an opaque token or loads decision-specific data, so
// an unauthenticated refusal discloses nothing about either.
func (s *tapServer) authenticate(r *http.Request) (tapIdentity, string, bool) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !isTailnetIP(net.ParseIP(host)) {
		return tapIdentity{}, "the tap did not come over the tailnet", false
	}
	tapCfg, reason, ok := s.liveTapGate()
	if !ok {
		return tapIdentity{}, reason, false
	}
	return s.authenticatePeer(r, tapCfg.Devices, true, false)
}

func (s *tapServer) journalRefusal(bead, reason string) {
	rec := journalRecord{At: s.now(), Kind: journalTap, Bead: bead, Class: -1, Text: "TAP REFUSED: " + reason}
	if err := appendJournal(rec); err != nil {
		s.logf("tap: journal a refusal: %v", err)
	}
	s.logf("tap refused: %s", reason)
}

// refuse journals why a tap changed nothing, then says so. A refusal after
// the signature checked out names its bead; a forged or garbled link has no
// bead to name.
func (s *tapServer) refuse(w http.ResponseWriter, status int, bead, reason string) {
	s.journalRefusal(bead, reason)
	tapPage(w, status, "Not answered", reason+".")
}

func (s *tapServer) refuseJSON(w http.ResponseWriter, status int, bead, reason string) {
	s.journalRefusal(bead, reason)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Error string `json:"error"`
	}{Error: reason})
}

// requireAuth runs authenticate and writes + journals a 403 refusal on failure.
func (s *tapServer) requireAuth(w http.ResponseWriter, r *http.Request, bead string, jsonResp bool) (tapIdentity, bool) {
	ident, reason, ok := s.authenticate(r)
	if !ok {
		if jsonResp {
			s.refuseJSON(w, http.StatusForbidden, bead, reason)
		} else {
			s.refuse(w, http.StatusForbidden, bead, reason)
		}
		return tapIdentity{}, false
	}
	return ident, true
}

func (s *tapServer) handleTap(w http.ResponseWriter, r *http.Request) {
	// Authenticate before inspecting the opaque token: an unauthorized,
	// off-tailnet or self-host peer gets the same non-disclosing refusal
	// whether the token is valid, forged or expired, and no bead from an
	// unverified token reaches the response or the journal.
	ident, ok := s.requireDeskAuth(w, r, false)
	if !ok {
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/tap/") {
		s.refuse(w, http.StatusNotFound, "", "tap token is missing")
		return
	}
	secret, err := s.currentTapSecret()
	if err != nil {
		s.logf("tap: secret check failed: %v", err)
		s.refuse(w, http.StatusForbidden, "", "tap secret is unavailable or revoked")
		return
	}
	token := strings.TrimPrefix(r.URL.Path, "/tap/")
	claims, err := parseTapToken(secret, token, s.now())
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errTapExpired) {
			status = http.StatusGone
		}
		s.refuse(w, status, claims.Bead, err.Error())
		return
	}
	switch r.Method {
	case http.MethodGet:
		backlog := r.Header.Get("Accept") == backlogFormMedia
		if claims.Kind == tapKindQuestion {
			s.confirmQuestion(w, token, claims, ident, r.Header.Get("Accept") == goalFormMedia, backlog)
		} else {
			s.confirm(w, token, claims, ident, backlog)
		}
	case http.MethodPost:
		// Same-origin before the form is read or the nonce spent.
		if !s.requireSameOriginPost(w, r, claims.Bead) {
			return
		}
		s.answer(w, r, claims, ident)
	default:
		s.refuse(w, http.StatusMethodNotAllowed, claims.Bead, "taps are GET to review, POST to answer")
	}
}

// confirm shows the prompt as it stands now, re-read from the worker, with a
// button that answers it. A GET never spends the nonce or presses a key, so
// a link unfurled or prefetched by a chat client answers nothing, and a
// stale link is refused here before the operator can confirm it.
func (s *tapServer) confirm(w http.ResponseWriter, token string, c tapClaims, ident tapIdentity, backlog bool) {
	p, _, _, err := promptFor(s.env, c.Bead, c.Hash)
	if err != nil {
		s.refuse(w, http.StatusConflict, c.Bead, "the prompt is gone: "+err.Error())
		return
	}
	if p.Hash != c.Hash {
		s.refuse(w, http.StatusConflict, c.Bead, fmt.Sprintf("the prompt changed: the worker now shows [%s] %s, not [%s]", p.Hash, p.Summary(), c.Hash))
		return
	}
	o, err := p.choose(c.Choice)
	if err != nil {
		s.refuse(w, http.StatusConflict, c.Bead, err.Error())
		return
	}
	if backlog {
		if s.refuseBacklogLegacy(w, c.Kind, ident) {
			return
		}
		form := backlogPromptForm(c, p, ident)
		form.Passkey = s.selfHostNeedsAssertion(ident, promptChoiceIsHigh(p, c.Choice))
		form.Expires = &c.Exp
		writeGoalJSON(w, backlogFormMedia, form)
		return
	}
	nonce := newTapCSPNonce()
	var webAuthnJS template.JS
	signs := s.selfHostNeedsAssertion(ident, promptChoiceIsHigh(p, c.Choice))
	if signs {
		webAuthnJS = template.JS(tapWebAuthnEmbeddedJS)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", tapReferrerPolicy)
	data := struct {
		Bead, Summary, Text, Option, Operator, Device string
		Number                                        int
		Token, Choice                                 string
		SelfHost                                      bool
		CSPNonce, MetaCSP                             string
		WebAuthnJS                                    template.JS
	}{
		Bead: c.Bead, Summary: p.Summary(), Text: p.String(), Option: o.Label,
		Operator: s.fullCfg.operatorName(), Device: ident.Device, Number: o.Number,
		Token: token, Choice: c.Choice, SelfHost: signs,
		CSPNonce: nonce, MetaCSP: tapConfirmMetaCSP(nonce), WebAuthnJS: webAuthnJS,
	}
	if err := tapConfirmTmpl.Execute(w, data); err != nil {
		s.logf("tap: confirm page: %v", err)
	}
}

// confirmQuestion shows the bead's question as it stands now, re-read from
// its notes, with a free-text field and option button(s) when the question has
// options. Like a prompt's confirm page, a GET spends nothing, and a stale
// link — the bead answered, the question changed, the worker working again —
// is refused here first.
func (s *tapServer) confirmQuestion(w http.ResponseWriter, token string, c tapClaims, ident tapIdentity, panel bool, backlog bool) {
	b, q, err := beadQuestion(s.env, c.Bead)
	if err != nil {
		s.refuse(w, http.StatusConflict, c.Bead, err.Error())
		return
	}
	if q.Hash != c.Hash {
		s.refuse(w, http.StatusConflict, c.Bead, fmt.Sprintf("the question changed: the bead now asks [%s] %s, not [%s]", q.Hash, q.Summary(), c.Hash))
		return
	}
	if _, a := questionWorker(s.env, b); a != nil && a.Status == "working" {
		s.refuse(w, http.StatusConflict, c.Bead, errWorkerWorking.Error())
		return
	}
	type questionConfirmData struct {
		Bead          string
		Summary       string
		Text          string
		Operator      string
		Device        string
		MaxChars      int
		FreeTextLink  bool
		Number        int
		Option        string
		Options       []PromptOption
		Token         string
		DefaultChoice string
		Passkey       bool
		PasskeyCard   bool
		CSPNonce      string
		MetaCSP       string
		WebAuthnJS    template.JS
	}
	nonce := newTapCSPNonce()
	var webAuthnJS template.JS
	passkeyCard := q.requiresPasskey()
	signs := passkeyCard || s.selfHostNeedsAssertion(ident, questionIsHigh(b, q))
	if signs {
		webAuthnJS = template.JS(tapWebAuthnEmbeddedJS)
	}
	data := questionConfirmData{
		Bead:          c.Bead,
		Summary:       q.Summary(),
		Text:          q.String(),
		Operator:      s.fullCfg.operatorName(),
		Device:        ident.Device,
		MaxChars:      tapMaxFreeTextRunes,
		FreeTextLink:  c.Choice == tapChoiceFreeText,
		Options:       q.Options,
		Token:         token,
		DefaultChoice: c.Choice,
		Passkey:       signs,
		PasskeyCard:   passkeyCard,
		CSPNonce:      nonce,
		MetaCSP:       tapConfirmMetaCSP(nonce),
		WebAuthnJS:    webAuthnJS,
	}
	if panel {
		if !passkeyCard || !data.FreeTextLink || !s.tlsEnabled || s.fullCfg.isAuthoritativeV2() || s.env.cfg.isAuthoritativeV2() || s.v1Authority != nil {
			s.refuseJSON(w, http.StatusConflict, c.Bead, "No exact marked-card confirmation is available here.")
			return
		}
		writeGoalForm(w, c.Bead, q)
		return
	}
	if !data.FreeTextLink {
		o, err := q.choose(c.Choice)
		if err != nil {
			s.refuse(w, http.StatusConflict, c.Bead, err.Error())
			return
		}
		data.Number = o.Number
		data.Option = o.Label
	}
	if backlog {
		if s.refuseBacklogLegacy(w, c.Kind, ident) {
			return
		}
		form := backlogQuestionForm(c, q, ident)
		form.Passkey, form.PasskeyCard = data.Passkey, data.PasskeyCard
		form.Expires = &c.Exp
		writeGoalJSON(w, backlogFormMedia, form)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", tapReferrerPolicy)
	if err := tapQuestionConfirmTmpl.Execute(w, data); err != nil {
		s.logf("tap: confirm page: %v", err)
	}
}

// answer validates form input before spending the nonce, spends the nonce
// atomically, then hands over to the same guarded paths as
// `quartermaster answer ... --by <operator>` for a prompt and a coordinator's
// relayed answer for a question: each re-reads its target, refuses a
// changed one, and notes the answer on the bead with the tapping device as
// the identity evidence.
func (s *tapServer) answer(w http.ResponseWriter, r *http.Request, c tapClaims, ident tapIdentity) {
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, tapPostMaxBytes)
	}
	if err := r.ParseForm(); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			s.refuse(w, http.StatusBadRequest, c.Bead, fmt.Sprintf("free-text answer exceeds the %d-character limit (this link was not spent — shorten it and submit again)", tapMaxFreeTextRunes))
			return
		}
		s.refuse(w, http.StatusBadRequest, c.Bead, "could not read tap form: "+err.Error())
		return
	}
	choice, text, errMsg := validateTapAnswerInput(c, r.PostFormValue("choice"), r.PostFormValue("text"))
	if errMsg != "" {
		s.refuse(w, http.StatusBadRequest, c.Bead, errMsg)
		return
	}

	// Under authoritative_v2, legacy HTML POST /tap/<token> must fail closed
	// before spending any nonce or writing directly to Beads/worker panes:
	// shared remote devices fail 403 (shared_device_requires_operator_proof),
	// and even exclusive devices fail 503 because writes must go through ApplyWait.
	if s.fullCfg.isAuthoritativeV2() || s.env.cfg.isAuthoritativeV2() || s.v1Authority != nil {
		tapCfg, cerr := s.currentTapConfig()
		if cerr != nil {
			s.refuse(w, http.StatusServiceUnavailable, c.Bead, "tap policy unavailable")
			return
		}
		if !tapCfg.isExclusiveNonAgentDevice(ident.Device) {
			s.refuse(w, http.StatusForbidden, c.Bead, "shared remote device requires separate-custody operator proof via authoritative ingress")
			return
		}
		s.refuse(w, http.StatusServiceUnavailable, c.Bead, "legacy HTML tap answers are disabled under authoritative_v2; use single-authority ApplyWait ingress")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.now().After(c.Exp) {
		s.refuse(w, http.StatusGone, c.Bead, errTapExpired.Error())
		return
	}
	// Re-apply live revocation at the side-effect boundary: a device,
	// policy, secret, or passkey revoked since this request authenticated
	// spends nothing.
	if reason, ok := s.recheckLiveTapIdentity(ident); !ok {
		s.refuse(w, http.StatusForbidden, c.Bead, reason)
		return
	}

	// Signed claims determine assurance, never optional form fields. The
	// final live-question reread must match this same revision.
	target := buildTapApprovalTarget(c, choice, text)
	if err := s.checkLivePasskeyCard(target); err != nil {
		s.refuse(w, http.StatusConflict, c.Bead, err.Error())
		return
	}
	var proof *verifiedTapApproval
	via := formatTapVia(ident, nil)
	// A passkey card always signs; a self-host session signs what
	// tap_passkey_policy.go says, read from the live decision.
	if target.passkeyCard() || s.selfHostMustVerify(ident, func() bool { return s.tapDecisionIsHigh(c, choice) }, formAssertionSupplied(r)) {
		proof = s.verifyTapApprovalAssertion(w, r, ident, c.Bead, target)
		if proof == nil {
			return
		}
		via = formatTapVia(ident, &proof.signer)
	}

	replay, err := s.consume(c.Nonce, c.Exp, s.now())
	if err != nil {
		s.refuse(w, http.StatusInternalServerError, c.Bead, "the tap could not be recorded: "+err.Error())
		return
	}
	if replay {
		s.refuse(w, http.StatusConflict, c.Bead, "this tap link was already used")
		return
	}
	var msg string
	if c.Kind == tapKindQuestion {
		msg, err = recordNeedsMeAnswer(s.env, c.Bead, choice, text, c.Hash, via, nil, proof)
		if err != nil {
			s.refuse(w, http.StatusConflict, c.Bead, "the tap was recorded but the question was not answered: "+err.Error())
			return
		}
	} else {
		msg, err = answerPromptVia(s.env, c.Bead, c.Choice, c.Hash, s.fullCfg.operatorName(), -1, via)
		if err != nil {
			s.refuse(w, http.StatusConflict, c.Bead, "the tap was recorded but the prompt was not answered: "+err.Error())
			return
		}
	}
	s.invalidateInboxCache()
	s.logf("tap: %s", msg)
	if r.Header.Get("Accept") == backlogResultMedia {
		writeBacklogResult(w, "answered", msg)
		return
	}
	if r.Header.Get("Accept") == goalResultMedia && c.Kind == tapKindQuestion && strings.HasPrefix(c.Hash, tapPasskeyHashPrefix) {
		w.Header().Set("X-Quartermaster-Tap-Outcome", "answered")
		writeGoalJSON(w, goalResultMedia, map[string]string{"outcome": "answered", "message": msg})
		return
	}
	tapPage(w, http.StatusOK, "Answered", msg+".")
}

var tapConfirmTmpl = template.Must(template.New("confirm").Parse(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta http-equiv="Content-Security-Policy" content="{{.MetaCSP}}">
<title>Answer {{.Bead}}?</title>
<style nonce="{{.CSPNonce}}">body{font-family:system-ui;margin:1.2em;max-width:44rem}pre{white-space:pre-wrap;word-break:break-word;background:#f4f4f4;padding:.8em;border-radius:.5em}button{font-size:1.15em;padding:.75em 1.2em;width:100%;cursor:pointer}.nav{margin-top:1em;font-size:.95em}.wa-note{font-size:.9em;color:#59636e;margin:.6em 0}.wa-status{font-size:.9em;margin:.5em 0;color:#59636e}.wa-status.err{color:#cf222e}@media (prefers-color-scheme:dark){body{background:#111418;color:#e6edf3}pre{background:#1b2129;color:#e6edf3}a{color:#79c0ff}.wa-note,.wa-status{color:#8b949e}.wa-status.err{color:#f85149}}</style>
</head><body>
<h1>{{.Bead}}: {{.Summary}}</h1>
<pre>{{.Text}}</pre>
<form method="post"{{if .SelfHost}} data-webauthn-approval="tap" data-webauthn-token="{{.Token}}" data-webauthn-choice="{{.Choice}}"{{end}}>
{{if .SelfHost}}<input type="hidden" name="webauthn_challenge_id"><input type="hidden" name="webauthn_assertion">{{end}}
<button type="submit">Answer {{.Number}}. {{.Option}}</button>
</form>
{{if .SelfHost}}<p class="wa-note">Self-host passkey gate: clicking confirm requires a fresh passkey verification bound to this exact prompt and choice.</p><div id="webauthn-status" class="wa-status" role="status" aria-live="polite"></div>{{end}}
<p>You are answering as {{.Operator}} from {{.Device}}. Anything else: close this page.</p>
<p class="nav"><a href="/desk">Back to Desk</a></p>
{{if .SelfHost}}<script nonce="{{.CSPNonce}}">{{.WebAuthnJS}}</script>{{end}}
</body></html>`))

var tapQuestionConfirmTmpl = template.Must(template.New("question-confirm").Parse(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta http-equiv="Content-Security-Policy" content="{{.MetaCSP}}">
<title>Answer {{.Bead}}?</title>
<style nonce="{{.CSPNonce}}">
*{box-sizing:border-box}
body{font-family:system-ui,-apple-system,sans-serif;margin:1.2em auto;max-width:44rem;padding:0 12px;line-height:1.45}
pre{white-space:pre-wrap;word-break:break-word;background:#f4f4f4;padding:.8em;border-radius:.5em}
label{display:block;font-weight:600;margin:.9em 0 .35em}
textarea{width:100%;font-family:inherit;font-size:1rem;padding:.65em;border:1px solid #c9d1d9;border-radius:.5em;resize:vertical}
.hint{font-size:.85em;color:#59636e;margin:.3em 0 .85em;display:flex;justify-content:space-between;gap:8px;flex-wrap:wrap}
.btns{display:flex;flex-direction:column;gap:.55em;margin-top:.6em}
button{font-size:1.05em;font-weight:600;padding:.75em 1.1em;width:100%;min-height:46px;border-radius:.55em;border:1px solid #c9d1d9;background:#f4f4f4;color:inherit;cursor:pointer;text-align:center}
button.primary{background:#0969da;border-color:#0969da;color:#fff}
.nav{margin-top:1em;font-size:.95em}
.wa-note,.wa-status{font-size:.9em;color:#59636e;margin:.55em 0}
.wa-status.err{color:#cf222e}
@media (prefers-color-scheme:dark){
  body{background:#111418;color:#e6edf3}
  pre{background:#1b2129;color:#e6edf3}
  textarea{background:#0d1117;color:#e6edf3;border-color:#30363d}
  .hint,.wa-note,.wa-status{color:#8b949e}
  .wa-status.err{color:#f85149}
  button{background:#21262d;border-color:#30363d;color:#e6edf3}
  button.primary{background:#1f6feb;border-color:#1f6feb;color:#fff}
  a{color:#79c0ff}
}
</style>
</head><body>
<h1>{{.Bead}}: {{.Summary}}</h1>
<pre>{{.Text}}</pre>
<form method="post"{{if .PasskeyCard}} data-passkey-card{{end}}{{if .Passkey}} data-webauthn-approval="tap" data-webauthn-token="{{.Token}}" data-webauthn-choice="{{.DefaultChoice}}"{{end}}>
  {{if .Passkey}}<input type="hidden" name="webauthn_challenge_id"><input type="hidden" name="webauthn_assertion">{{end}}
  {{if .FreeTextLink}}
    {{if gt (len .Options) 0}}
    <label for="tap-text">Free-text answer or note (optional when picking an option)</label>
    <textarea id="tap-text" name="text" rows="5" maxlength="{{.MaxChars}}" placeholder="Write your answer verbatim, or add detail for an option below (up to {{.MaxChars}} characters)…"></textarea>
    <div class="hint"><span>Recorded verbatim. Send text alone, pick an option alone, or pick an option with text.</span><span id="tap-count">0 / {{.MaxChars}}</span></div>
    <div class="btns">
      <button type="submit" class="primary" name="choice" value="text">Send free-text answer</button>
      {{range .Options}}
      <button type="submit" name="choice" value="{{.Number}}">Answer {{.Number}}. {{.Label}}</button>
      {{end}}
    </div>
    {{else}}
    <label for="tap-text">Your answer</label>
    <textarea id="tap-text" name="text" rows="5" maxlength="{{.MaxChars}}" required placeholder="Write your answer verbatim (up to {{.MaxChars}} characters)…"></textarea>
    <div class="hint"><span>Recorded verbatim (up to {{.MaxChars}} characters).</span><span id="tap-count">0 / {{.MaxChars}}</span></div>
    <div class="btns">
      <button type="submit" class="primary">Send free-text answer</button>
    </div>
    {{end}}
  {{else}}
    <label for="tap-text">Optional free-text note (recorded verbatim)</label>
    <textarea id="tap-text" name="text" rows="4" maxlength="{{.MaxChars}}" placeholder="Add details alongside option {{.Number}}, or send free text only (up to {{.MaxChars}} characters)…"></textarea>
    <div class="hint"><span>Up to {{.MaxChars}} characters. Leave blank to answer option {{.Number}} alone.</span><span id="tap-count">0 / {{.MaxChars}}</span></div>
    <div class="btns">
      <button type="submit" class="primary">Answer {{.Number}}. {{.Option}}</button>
      <button type="submit" name="choice" value="text">Send free-text answer only</button>
    </div>
  {{end}}
</form>
{{if .Passkey}}<p class="wa-note">Per-choice passkey: verify the exact question, choice, and text before submitting.</p><div id="webauthn-status" class="wa-status" role="status" aria-live="polite"></div>{{else}}<p class="wa-note">Device-only confirmation: no passkey required for this question.</p>{{end}}
<p>You are answering as {{.Operator}} from {{.Device}}. Anything else: close this page.</p>
<p class="nav"><a href="/desk">Back to Desk</a></p>
<script nonce="{{.CSPNonce}}">(function(){var ta=document.getElementById('tap-text'),c=document.getElementById('tap-count');if(ta&&c){var max={{.MaxChars}};function u(){var n=Array.from(ta.value.replace(/\r\n/g,'\n')).length;c.textContent=n+' / '+max;}ta.addEventListener('input',u);u();}})();</script>
{{if .Passkey}}<script nonce="{{.CSPNonce}}">{{.WebAuthnJS}}</script>{{end}}
</body></html>`))

var tapPageTmpl = template.Must(template.New("page").Parse(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}}</title>
<style>body{font-family:system-ui;margin:1.2em;max-width:44rem}@media (prefers-color-scheme:dark){body{background:#111418;color:#e6edf3}a{color:#79c0ff}}</style>
</head><body><h1>{{.Title}}</h1><p>{{.Body}}</p>{{if .ShowInbox}}<p><a href="/desk">Back to Desk</a></p>{{end}}</body></html>`))

func tapPage(w http.ResponseWriter, status int, title, body string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = tapPageTmpl.Execute(w, struct {
		Title, Body string
		ShowInbox   bool
	}{Title: title, Body: body, ShowInbox: status != http.StatusForbidden})
}

// tapBaseURL is where tap links point: this machine's MagicDNS name, or its
// tailnet address when MagicDNS is unavailable. It is unresolved when
// tailscale is down (no tailnet address, so no listener either), and links
// are then not minted at all.
func tapBaseURL(cfg TapConfig) (string, error) {
	ip, err := tapOwnIP()
	if err != nil {
		return "", err
	}
	if cfg.TLS {
		domain, err := tapResolveTLSDomain(cfg)
		if err != nil {
			return "", err
		}
		return tapHTTPSBaseFor(domain, cfg.port()), nil
	}
	return tapBaseFor(ip, cfg.port()), nil
}

type tapLink struct {
	Option PromptOption
	URL    string
	Exp    time.Time
}

func mintTapLinks(secret []byte, base, bead string, p ApprovalPrompt, now time.Time) ([]tapLink, error) {
	return mintTapLinksFor(secret, base, tapKindPrompt, bead, p.Hash, p.Options, now)
}

func mintQuestionTapLinks(secret []byte, base, bead string, q NeedsMeQuestion, now time.Time) ([]tapLink, error) {
	return mintTapLinksFor(secret, base, tapKindQuestion, bead, q.Hash, q.Options, now)
}

func mintQuestionFreeTextTapLink(secret []byte, base, bead string, q NeedsMeQuestion, now time.Time) (tapLink, error) {
	tok, c, err := mintTapTokenKind(secret, tapKindQuestion, bead, q.Hash, tapChoiceFreeText, now)
	if err != nil {
		return tapLink{}, err
	}
	return tapLink{Option: PromptOption{Label: "Free text"}, URL: base + "/tap/" + tok, Exp: c.Exp}, nil
}

func mintTapLinksFor(secret []byte, base, kind, bead, hash string, opts []PromptOption, now time.Time) ([]tapLink, error) {
	var links []tapLink
	for _, o := range opts {
		tok, c, err := mintTapTokenKind(secret, kind, bead, hash, strconv.Itoa(o.Number), now)
		if err != nil {
			return nil, err
		}
		links = append(links, tapLink{Option: o, URL: base + "/tap/" + tok, Exp: c.Exp})
	}
	return links, nil
}

// tapLinksText is `quartermaster tap links <bead>`: one signed link per
// option of the prompt the worker is showing now — or, when it shows none,
// of the OPTIONS question its needs_me bead ends with — for the coordinator
// to relay verbatim or the operator to open directly. It mints nothing when taps are
// off, when neither is waiting, or when this machine has no tailnet address
// for the links to point at.
func tapLinksText(cfg Config, env promptEnv, id string, now time.Time) (string, error) {
	if !cfg.Tap.Enabled {
		return "", errors.New("approval taps are off: set [tap] enabled with devices in config.toml (docs/approval-taps.md)")
	}
	if err := cfg.validateTap(); err != nil {
		return "", err
	}
	if id == layer2Target {
		return layer2TapLinksText(cfg, now)
	}
	p, _, a, perr := workerPrompt(env, id)
	if perr != nil {
		// No prompt waiting: a needs_me bead's OPTIONS question is the
		// other thing a tap can answer. Without one the prompt error is
		// the answer, exactly as before questions could be tapped.
		if _, _, qerr := beadQuestion(env, id); qerr != nil {
			return "", perr
		}
		return questionLinksText(cfg, env, id, now)
	}
	secret, err := tapSecret()
	if err != nil {
		return "", err
	}
	base, err := tapBaseURL(cfg.Tap)
	if err != nil {
		return "", err
	}
	links, err := mintTapLinks(secret, base, id, p, now)
	if err != nil {
		return "", err
	}
	var s strings.Builder
	fmt.Fprintf(&s, "%s (%s) is at a prompt [%s]\n%s", a.Name, a.Status, p.Hash, p.String())
	fmt.Fprintf(&s, "tap to answer as %s (one use each, expires %s):\n", cfg.operatorName(), links[0].Exp.Format("15:04"))
	for _, l := range links {
		fmt.Fprintf(&s, "%d %s — %s\n", l.Option.Number, l.Option.Label, l.URL)
	}
	return s.String(), nil
}

// questionLinksText is tapLinksText for a bead's needs_me question (with or
// without an OPTIONS block).
func questionLinksText(cfg Config, env promptEnv, id string, now time.Time) (string, error) {
	_, q, err := beadQuestion(env, id)
	if err != nil {
		return "", err
	}
	secret, err := tapSecret()
	if err != nil {
		return "", err
	}
	base, err := tapBaseURL(cfg.Tap)
	if err != nil {
		return "", err
	}
	links, err := mintQuestionTapLinks(secret, base, id, q, now)
	if err != nil {
		return "", err
	}
	ft, err := mintQuestionFreeTextTapLink(secret, base, id, q, now)
	if err != nil {
		return "", err
	}
	exp := ft.Exp
	if len(links) > 0 {
		exp = links[0].Exp
	}
	var s strings.Builder
	fmt.Fprintf(&s, "%s is marked needs_me [%s]\n%s", id, q.Hash, q.String())
	fmt.Fprintf(&s, "tap to answer as %s (one use each, expires %s):\n", cfg.operatorName(), exp.Format("15:04"))
	for _, l := range links {
		fmt.Fprintf(&s, "%d %s — %s\n", l.Option.Number, l.Option.Label, l.URL)
	}
	fmt.Fprintf(&s, "free text (up to %d chars) — %s\n", tapMaxFreeTextRunes, ft.URL)
	return s.String(), nil
}

// tapEventSuffix is the tap links appended to a thread's approval-prompt
// inbox event, "": taps off, no parsable prompt, or links that could not be
// minted (logged, never a tick failure — the event itself still lands).
func (t Ticker) tapEventSuffix(th Thread) string {
	if !t.cfg.Tap.Enabled || th.Prompt == nil {
		return ""
	}
	secret, err := tapSecret()
	if err != nil {
		t.log.Printf("tap: %v", err)
		return ""
	}
	base, err := tapBaseURL(t.cfg.Tap)
	if err != nil {
		t.log.Printf("tap: %v", err)
		return ""
	}
	links, err := mintTapLinks(secret, base, th.Bead.ID, *th.Prompt, time.Now())
	if err != nil {
		t.log.Printf("tap: %v", err)
		return ""
	}
	parts := make([]string, 0, len(links))
	for _, l := range links {
		parts = append(parts, fmt.Sprintf("%d %s %s", l.Option.Number, shortTitle(l.Option.Label, 50), l.URL))
	}
	// The event's summary is the agent's description of its command; carry
	// the prompt's own lines too, so what reaches the phone shows the actual
	// command, not only its description. The tap's confirm page re-reads and
	// shows them again before anything is answered.
	actual := shortTitle(strings.Join(th.Prompt.Lines, " / "), 300)
	return "; prompt: " + actual + "; tap to answer as " + t.cfg.operatorName() + " (one use each, expires " + links[0].Exp.Format("15:04") + "): " + strings.Join(parts, " · ")
}

// tapQuestionEventSuffix is tapEventSuffix for a needs_me thread's question
// (with or without an OPTIONS block): the question and signed tap links ride
// its needs_you inbox event, so what the coordinator relays is tappable as it
// stands. "" for RUN: beads, answered threads, or empty notes.
func (t Ticker) tapQuestionEventSuffix(th Thread) string {
	if !t.cfg.Tap.Enabled {
		return ""
	}
	q, ok := liveTapQuestion(th)
	if !ok {
		return ""
	}
	secret, err := tapSecret()
	if err != nil {
		t.log.Printf("tap: %v", err)
		return ""
	}
	base, err := tapBaseURL(t.cfg.Tap)
	if err != nil {
		t.log.Printf("tap: %v", err)
		return ""
	}
	now := time.Now()
	links, err := mintQuestionTapLinks(secret, base, th.Bead.ID, q, now)
	if err != nil {
		t.log.Printf("tap: %v", err)
		return ""
	}
	ft, err := mintQuestionFreeTextTapLink(secret, base, th.Bead.ID, q, now)
	if err != nil {
		t.log.Printf("tap: %v", err)
		return ""
	}
	parts := make([]string, 0, len(links)+1)
	for _, l := range links {
		parts = append(parts, fmt.Sprintf("%d %s %s", l.Option.Number, shortTitle(l.Option.Label, 50), l.URL))
	}
	parts = append(parts, "free text "+ft.URL)
	exp := ft.Exp
	if len(links) > 0 {
		exp = links[0].Exp
	}
	question := shortTitle(strings.Join(q.Lines, " / "), 300)
	return "; question: " + question + "; tap to answer as " + t.cfg.operatorName() + " (one use each, expires " + exp.Format("15:04") + "): " + strings.Join(parts, " · ")
}

// startTapServer binds the tap endpoint to the tailnet address and serves in
// the background; the listener is returned so the caller can close it.
// Binding happens here, not in the goroutine, so a failure is the caller's
// to log at once.
func startTapServer(cfg TapConfig, env promptEnv, logf func(format string, args ...any)) (net.Listener, error) {
	return startTapServerWithConfig(Config{Tap: cfg}, env, nil, logf)
}

func startTapServerWithConfig(cfg Config, env promptEnv, inbox *tapInboxEnv, logf func(format string, args ...any)) (net.Listener, error) {
	if !cfg.Tap.Enabled {
		return nil, errors.New("approval taps are off")
	}
	if err := cfg.validateTap(); err != nil {
		return nil, err
	}
	ip, err := tapOwnIP()
	if err != nil {
		return nil, err
	}
	s, err := newTapServerWithConfig(cfg, env, inbox)
	if err != nil {
		return nil, err
	}
	if logf != nil {
		s.logf = logf
	}
	var (
		certMgr    *tapCertManager
		cancelCert context.CancelFunc
	)
	if cfg.Tap.TLS {
		certMgr, err = newTapCertManager(cfg.Tap, s.logf)
		if err != nil {
			return nil, fmt.Errorf("tap tls: %w", err)
		}
		if err := certMgr.loadInitial(context.Background()); err != nil {
			return nil, fmt.Errorf("tap tls: load certificate for %s: %w", certMgr.domain, err)
		}
		if rp := normalizeTapHostname(cfg.Tap.SelfHostWebAuthnRPID); rp != "" && !webAuthnRPIDMatchesHost(rp, certMgr.domain) {
			return nil, fmt.Errorf("tap webauthn: self_host_webauthn_rp_id %q is not a valid domain suffix for %q", rp, certMgr.domain)
		}
		s.tlsEnabled = true
		s.tlsDomain = certMgr.domain
		s.certMgr = certMgr
		s.base = tapHTTPSBaseFor(certMgr.domain, cfg.Tap.port())
	} else {
		// Links name the MagicDNS host when there is one; the listener below
		// binds the tailnet address only, either way.
		s.base = tapBaseFor(ip, cfg.Tap.port())
	}
	s.boundIP = net.ParseIP(ip)
	s.initLiveTapPolicy()
	rawLn, err := net.Listen("tcp", net.JoinHostPort(ip, strconv.Itoa(cfg.Tap.port())))
	if err != nil {
		return nil, err
	}
	// If port 0 was requested (e.g. in tests), reflect the actual bound port
	// in s.base so browser Origin and WebAuthn origin checks match the live port.
	if cfg.Tap.Port == 0 {
		if tcpAddr, ok := rawLn.Addr().(*net.TCPAddr); ok && tcpAddr.Port > 0 && tcpAddr.Port != cfg.Tap.port() {
			if s.tlsEnabled {
				s.base = tapHTTPSBaseFor(s.tlsDomain, tcpAddr.Port)
			} else {
				s.base = tapBaseFor(ip, tcpAddr.Port)
			}
		}
	}
	ln := rawLn
	if certMgr != nil {
		certCtx, cancel := context.WithCancel(context.Background())
		cancelCert = cancel
		certMgr.startBackground(certCtx)
		ln = s.wrapTLSRedirectListener(rawLn, certMgr, cancelCert)
	}
	srv := &http.Server{Handler: s.handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil {
			s.logf("tap: serve: %v", err)
		}
	}()
	scheme := "http"
	if s.tlsEnabled {
		scheme = "https"
	}
	s.logf("tap: listening on %s://%s (base %s, devices %s)", scheme, ln.Addr(), s.base, strings.Join(cfg.Tap.Devices, ", "))
	return ln, nil
}

// tapDeskURL returns the bookmarkable Tailnet Desk Web UI URL (/desk) when
// [tap] is enabled, valid, and this machine's Tailscale IPv4 address resolves.
// Its host is the MagicDNS name, or that address when MagicDNS is unavailable.
func tapDeskURL(cfg Config) (string, error) {
	if !cfg.Tap.Enabled {
		return "", errors.New("approval taps are off: set [tap] enabled with devices in config.toml (docs/approval-taps.md)")
	}
	if err := cfg.validateTap(); err != nil {
		return "", err
	}
	base, err := tapBaseURL(cfg.Tap)
	if err != nil {
		return "", err
	}
	return base + "/desk", nil
}

// tapInboxURL returns the legacy bookmarkable /inbox URL (which redirects to
// /desk after Tailnet authentication) for existing notification and MCP
// envelopes when [tap] is enabled, valid, and Tailscale resolves.
func tapInboxURL(cfg Config) (string, error) {
	u, err := tapDeskURL(cfg)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(u, "/desk") + "/inbox", nil
}

// tapSubcommands are what tapCmd takes.
var tapSubcommands = map[string]bool{"links": true, "url": true, "serve": true, "passkey": true}

// tapCmd is `quartermaster tap links|url|serve|passkey`.
func tapCmd(cfg Config, env promptEnv, pos []string) error {
	if len(pos) == 0 {
		return errors.New("usage: quartermaster tap links <bead> | quartermaster tap url | quartermaster tap serve | quartermaster tap passkey <enroll|list|revoke> | quartermaster tap service <install|uninstall|status>")
	}
	switch pos[0] {
	case "links":
		if len(pos) != 2 {
			return errors.New("usage: quartermaster tap links <bead>")
		}
		out, err := tapLinksText(cfg, env, pos[1], time.Now())
		if err != nil {
			return err
		}
		fmt.Print(out)
		return nil
	case "url":
		if len(pos) != 1 {
			return errors.New("usage: quartermaster tap url")
		}
		u, err := tapDeskURL(cfg)
		if err != nil {
			return err
		}
		fmt.Println(u)
		return nil
	case "serve":
		if len(pos) != 1 {
			return errors.New("usage: quartermaster tap serve")
		}
		if why := tapServiceIdleReason(cfg, os.Getenv); why != "" {
			// Under the tap service a failed start is retried every few
			// seconds for good, and while the config says the service has
			// nothing to serve no retry can succeed. A clean exit leaves
			// it stopped until it is started again (supervised_service.go).
			fmt.Fprintf(os.Stderr, "quartermaster: %s, so the service stops; fix [tap] and run `%s tap service install` again\n", why, toolName)
			return nil
		}
		ln, err := startTapServerWithConfig(cfg, env, liveTapInboxEnv(cfg, newHerdr().on(cfg.coordSocket())), func(format string, args ...any) {
			fmt.Fprintf(os.Stderr, "quartermaster: "+format+"\n", args...)
		})
		if err != nil {
			return err
		}
		defer ln.Close()
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
		// The ticker runs this itself when [tap] is on. serve is for a staged
		// run, and what the tap service runs once [tap] standalone takes the
		// server out of the ticker (supervised_service.go).
		<-sig
		return nil
	case "passkey":
		return tapPasskeyCmd(cfg, pos[1:], os.Stdin, os.Stdout, os.Stderr)
	default:
		return fmt.Errorf("unknown tap command %q (links, url, serve, passkey, or service)", pos[0])
	}
}
