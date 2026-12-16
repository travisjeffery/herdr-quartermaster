package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/term"
)

// Opt-in W3C WebAuthn (FIDO2 passkey) self-host gate for /desk and approvals.
//
// Security invariants:
//   - Fail-closed default: when [tap] self_host_webauthn is false, TLS is off,
//     or zero active operator passkeys are enrolled, checkSelfHostIP refuses
//     every self-host request with 403.
//   - Public credentials only: <state>/tap/passkeys.json stores ONLY public
//     COSE keys and metadata (credential ID, algorithm, sign count, label,
//     timestamps, revocation). Private keys never exist in Quartermaster.
//   - Ephemeral in-memory sessions: session tokens live only in tapServer
//     process memory (never on disk) behind a __Host-qm_desk_session
//     Secure; HttpOnly; SameSite=Strict cookie with bounded TTL and immediate
//     invalidation on Lock/logout or passkey revocation.
//   - Hard wall on approvals: every self-host approval POST (/tap/<token>,
//     /desk/plan/<digest>, /desk/distill/<id>/<action>) requires a FRESH
//     single-use WebAuthn assertion cryptographically bound to the exact
//     target tuple (kind, task, expect hash / plan digest / distill hash,
//     choice, free-text hash, expiry, random nonce).
//   - Interactive enrollment boundary: `quartermaster tap passkey enroll`
//     requires an interactive operator TTY confirmation and stores only the
//     SHA-256 hash of the one-time ceremony code on disk.

//go:embed web/inbox/webauthn.js
var tapWebAuthnEmbeddedJS string

const (
	tapWebAuthnSessionCookie   = "__Host-qm_desk_session"
	tapWebAuthnChallengeTTL    = 2 * time.Minute
	tapWebAuthnMaxChallenges   = 64
	tapWebAuthnMaxSessions     = 32
	tapWebAuthnPostMaxBytes    = 32 * 1024
	tapEnrollDefaultTTL        = 5 * time.Minute
	tapEnrollMaxTTL            = 15 * time.Minute
	tapEnrollMaxFailedAttempts = 5
	tapPasskeyMaxLabelRunes    = 64
	webAuthnPurposeLogin       = "login"
	webAuthnPurposeApproval    = "approval"
	webAuthnPurposeRemoteCard  = "remote-card"
	webAuthnPurposeEnroll      = "enroll"
	webAuthnMaxCredCount       = 32
)

var (
	errSelfHostWebAuthnRequired = errors.New("passkey authentication required")
	tapPasskeyIsTTY             = func(r io.Reader) bool {
		f, ok := r.(*os.File)
		if !ok {
			return false
		}
		return term.IsTerminal(int(f.Fd()))
	}
)

func tapPasskeysPath() string       { return filepath.Join(tapDir(), "passkeys.json") }
func tapPasskeysLockPath() string   { return filepath.Join(tapDir(), "passkeys.lock") }
func tapEnrollCeremonyPath() string { return filepath.Join(tapDir(), "enroll_ceremony.json") }
func tapEnrollLockPath() string     { return filepath.Join(tapDir(), "enroll.lock") }

// tapPasskeyStore persists public WebAuthn credentials and metadata only.
type tapPasskeyStore struct {
	Version    int          `json:"version"`
	Generation uint64       `json:"generation"`
	Passkeys   []tapPasskey `json:"passkeys"`
}

type tapPasskey struct {
	ID            string     `json:"id"`
	Label         string     `json:"label"`
	Algorithm     string     `json:"algorithm"`
	COSEAlg       int64      `json:"cose_alg"`
	COSEPublicKey string     `json:"cose_public_key"`
	AAGUID        string     `json:"aaguid,omitempty"`
	SignCount     uint32     `json:"sign_count"`
	CreatedAt     time.Time  `json:"created_at"`
	LastUsedAt    *time.Time `json:"last_used_at,omitempty"`
	EnrolledBy    string     `json:"enrolled_by,omitempty"`
	RevokedAt     *time.Time `json:"revoked_at,omitempty"`
}

func (pk tapPasskey) active() bool { return pk.RevokedAt == nil }

func (pk tapPasskey) shortID() string {
	if len(pk.ID) > 10 {
		return pk.ID[:10]
	}
	return pk.ID
}

func (pk tapPasskey) parsedPublicKey() (parsedCOSEKey, error) {
	raw, err := base64.RawURLEncoding.DecodeString(pk.COSEPublicKey)
	if err != nil {
		return parsedCOSEKey{}, fmt.Errorf("passkey %s: invalid base64url public key: %w", pk.shortID(), err)
	}
	key, consumed, err := parseCOSEPublicKey(raw)
	if err != nil {
		return parsedCOSEKey{}, fmt.Errorf("passkey %s: %w", pk.shortID(), err)
	}
	if consumed != len(raw) {
		return parsedCOSEKey{}, fmt.Errorf("passkey %s: trailing bytes in COSE public key", pk.shortID())
	}
	if key.Alg != pk.COSEAlg {
		return parsedCOSEKey{}, fmt.Errorf("passkey %s: COSE algorithm mismatch", pk.shortID())
	}
	return key, nil
}

func sha256HexString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func sha256HexIfNonEmpty(s string) string {
	if s == "" {
		return ""
	}
	return sha256HexString(s)
}

func randomB64URL(nBytes int) (string, []byte, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", nil, err
	}
	return base64.RawURLEncoding.EncodeToString(b), b, nil
}

func randomHexID(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func withTapFileLock(lockPath string, shared bool, fn func() error) error {
	if err := rpcPrivateDir(filepath.Dir(lockPath)); err != nil {
		return err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	how := syscall.LOCK_EX
	if shared {
		how = syscall.LOCK_SH
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		return err
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	return fn()
}

func readPasskeyStoreFile() (tapPasskeyStore, error) {
	raw, err := os.ReadFile(tapPasskeysPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return tapPasskeyStore{Version: 1}, nil
		}
		return tapPasskeyStore{}, err
	}
	var store tapPasskeyStore
	if err := json.Unmarshal(raw, &store); err != nil {
		return tapPasskeyStore{}, fmt.Errorf("parse %s: %w", tapPasskeysPath(), err)
	}
	if store.Version != 0 && store.Version != 1 {
		return tapPasskeyStore{}, fmt.Errorf("unsupported passkey store version %d", store.Version)
	}
	if store.Version == 0 {
		store.Version = 1
	}
	return store, nil
}

func writePasskeyStoreFile(store tapPasskeyStore) error {
	if store.Version == 0 {
		store.Version = 1
	}
	data, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writePrivateFileAtomic(tapPasskeysPath(), data)
}

// loadTapPasskeyStore reads <state>/tap/passkeys.json strictly read-only
// (creating no files or locks if absent).
func loadTapPasskeyStore() (tapPasskeyStore, error) {
	if _, err := os.Stat(tapPasskeysPath()); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return tapPasskeyStore{Version: 1}, nil
		}
		return tapPasskeyStore{}, err
	}
	return readPasskeyStoreFile()
}

func loadActiveTapPasskeys() ([]tapPasskey, uint64, error) {
	store, err := loadTapPasskeyStore()
	if err != nil {
		return nil, 0, err
	}
	var active []tapPasskey
	for _, pk := range store.Passkeys {
		if pk.active() {
			active = append(active, pk)
		}
	}
	return active, store.Generation, nil
}

func sanitizePasskeyLabel(raw string) string {
	clean := sanitizeDesktopLine(strings.TrimSpace(raw), tapPasskeyMaxLabelRunes)
	if clean == "" {
		return "operator-passkey"
	}
	return clean
}

func addTapPasskey(pk tapPasskey) error {
	if pk.ID == "" {
		return errors.New("passkey credential ID is empty")
	}
	if _, err := base64.RawURLEncoding.DecodeString(pk.ID); err != nil {
		return fmt.Errorf("passkey credential ID is not valid base64url: %w", err)
	}
	if _, err := pk.parsedPublicKey(); err != nil {
		return err
	}
	pk.Label = sanitizePasskeyLabel(pk.Label)
	pk.RevokedAt = nil
	return withTapFileLock(tapPasskeysLockPath(), false, func() error {
		store, err := readPasskeyStoreFile()
		if err != nil {
			return err
		}
		activeCount := 0
		for _, existing := range store.Passkeys {
			if existing.ID == pk.ID {
				return errors.New("this passkey credential ID is already registered")
			}
			if existing.active() {
				activeCount++
			}
		}
		if activeCount >= webAuthnMaxCredCount {
			return fmt.Errorf("passkey limit reached (%d active passkeys); revoke an unused passkey first", webAuthnMaxCredCount)
		}
		store.Passkeys = append(store.Passkeys, pk)
		return writePasskeyStoreFile(store)
	})
}

func findActivePasskey(passkeys []tapPasskey, credID string) (tapPasskey, bool) {
	for _, pk := range passkeys {
		if pk.active() && pk.ID == credID {
			return pk, true
		}
	}
	return tapPasskey{}, false
}

// commitTapPasskeyUsage atomically checks that credID is still active,
// enforces W3C WebAuthn §7.2 monotonic signCount when either counter > 0, and
// persists the updated signCount and last_used_at timestamp.
func commitTapPasskeyUsage(credID string, authSignCount uint32, now time.Time) (tapPasskey, error) {
	var updated tapPasskey
	err := withTapFileLock(tapPasskeysLockPath(), false, func() error {
		store, err := readPasskeyStoreFile()
		if err != nil {
			return err
		}
		idx := -1
		for i, pk := range store.Passkeys {
			if pk.ID == credID {
				idx = i
				break
			}
		}
		if idx < 0 || !store.Passkeys[idx].active() {
			return errors.New("passkey is unknown or has been revoked")
		}
		pk := store.Passkeys[idx]
		if pk.SignCount > 0 || authSignCount > 0 {
			if authSignCount <= pk.SignCount {
				return fmt.Errorf("webauthn signCount did not advance (%d <= %d)", authSignCount, pk.SignCount)
			}
			pk.SignCount = authSignCount
		}
		ts := now.UTC()
		pk.LastUsedAt = &ts
		store.Passkeys[idx] = pk
		if err := writePasskeyStoreFile(store); err != nil {
			return err
		}
		updated = pk
		return nil
	})
	return updated, err
}

func revokeTapPasskey(query string, now time.Time) (tapPasskey, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return tapPasskey{}, errors.New("passkey ID or prefix is required")
	}
	var revoked tapPasskey
	err := withTapFileLock(tapPasskeysLockPath(), false, func() error {
		store, err := readPasskeyStoreFile()
		if err != nil {
			return err
		}
		var matches []int
		for i, pk := range store.Passkeys {
			if !pk.active() {
				continue
			}
			if pk.ID == query {
				matches = []int{i}
				break
			}
			if len(query) >= 4 && strings.HasPrefix(pk.ID, query) {
				matches = append(matches, i)
			}
		}
		switch len(matches) {
		case 0:
			return fmt.Errorf("no active passkey matching %q", query)
		case 1:
			ts := now.UTC()
			store.Passkeys[matches[0]].RevokedAt = &ts
			store.Generation++
			if err := writePasskeyStoreFile(store); err != nil {
				return err
			}
			revoked = store.Passkeys[matches[0]]
			return nil
		default:
			return fmt.Errorf("prefix %q matches %d active passkeys; supply a longer credential ID", query, len(matches))
		}
	})
	return revoked, err
}

// ---------------------------------------------------------------------------
// Interactive operator enrollment ceremony (<state>/tap/enroll_ceremony.json)

type tapEnrollCeremony struct {
	Version        int       `json:"version"`
	ID             string    `json:"id"`
	TokenHash      string    `json:"token_hash"`
	Label          string    `json:"label"`
	Operator       string    `json:"operator"`
	CreatedAt      time.Time `json:"created_at"`
	ExpiresAt      time.Time `json:"expires_at"`
	FailedAttempts int       `json:"failed_attempts"`
	Completed      bool      `json:"completed"`
	CredentialID   string    `json:"credential_id,omitempty"`
	Algorithm      string    `json:"algorithm,omitempty"`
}

func readEnrollCeremonyUnlocked() (*tapEnrollCeremony, error) {
	raw, err := os.ReadFile(tapEnrollCeremonyPath())
	if err != nil {
		return nil, err
	}
	var c tapEnrollCeremony
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	if c.Version != 1 || c.ID == "" || c.TokenHash == "" {
		return nil, errors.New("malformed enrollment ceremony")
	}
	return &c, nil
}

func writeEnrollCeremonyUnlocked(c tapEnrollCeremony) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writePrivateFileAtomic(tapEnrollCeremonyPath(), data)
}

func startTapEnrollCeremony(label, operator string, ttl time.Duration, now time.Time) (tapEnrollCeremony, string, error) {
	if ttl <= 0 {
		ttl = tapEnrollDefaultTTL
	}
	if ttl > tapEnrollMaxTTL {
		ttl = tapEnrollMaxTTL
	}
	id, err := randomHexID(12)
	if err != nil {
		return tapEnrollCeremony{}, "", err
	}
	rawCode, _, err := randomB64URL(32)
	if err != nil {
		return tapEnrollCeremony{}, "", err
	}
	c := tapEnrollCeremony{
		Version:   1,
		ID:        id,
		TokenHash: sha256HexString(rawCode),
		Label:     sanitizePasskeyLabel(label),
		Operator:  operator,
		CreatedAt: now.UTC(),
		ExpiresAt: now.UTC().Add(ttl),
	}
	if err := withTapFileLock(tapEnrollLockPath(), false, func() error {
		return writeEnrollCeremonyUnlocked(c)
	}); err != nil {
		return tapEnrollCeremony{}, "", err
	}
	return c, rawCode, nil
}

func loadActiveEnrollCeremony(now time.Time) (*tapEnrollCeremony, error) {
	if _, err := os.Stat(tapEnrollCeremonyPath()); err != nil {
		return nil, err
	}
	c, err := readEnrollCeremonyUnlocked()
	if err != nil {
		return nil, err
	}
	if c.Completed || now.After(c.ExpiresAt) || c.FailedAttempts >= tapEnrollMaxFailedAttempts {
		return nil, errors.New("no active enrollment ceremony")
	}
	return c, nil
}

func verifyEnrollCeremonyCode(rawCode string, now time.Time) (*tapEnrollCeremony, error) {
	rawCode = strings.TrimSpace(rawCode)
	if rawCode == "" {
		return nil, errors.New("enrollment code is required")
	}
	var out *tapEnrollCeremony
	err := withTapFileLock(tapEnrollLockPath(), false, func() error {
		c, err := readEnrollCeremonyUnlocked()
		if err != nil {
			return errors.New("no active passkey enrollment ceremony (start `quartermaster tap passkey enroll` in a terminal)")
		}
		if c.Completed || now.After(c.ExpiresAt) {
			return errors.New("passkey enrollment ceremony has expired or already completed")
		}
		gotHash := sha256HexString(rawCode)
		if subtle.ConstantTimeCompare([]byte(gotHash), []byte(c.TokenHash)) != 1 {
			c.FailedAttempts++
			if c.FailedAttempts >= tapEnrollMaxFailedAttempts {
				_ = os.Remove(tapEnrollCeremonyPath())
				return errors.New("invalid enrollment code; ceremony aborted after too many failed attempts")
			}
			_ = writeEnrollCeremonyUnlocked(*c)
			return errors.New("invalid enrollment code")
		}
		out = c
		return nil
	})
	return out, err
}

var errEnrollDuplicateCred = errors.New("this passkey credential ID is already registered")

func commitEnrollCeremonyAndPasskey(ceremonyID, rawCode string, pk tapPasskey, now time.Time) error {
	return withTapFileLock(tapEnrollLockPath(), false, func() error {
		c, err := readEnrollCeremonyUnlocked()
		if err != nil {
			return errors.New("no active passkey enrollment ceremony")
		}
		if c.ID != ceremonyID || c.Completed || now.After(c.ExpiresAt) {
			return errors.New("passkey enrollment ceremony is no longer active")
		}
		gotHash := sha256HexString(strings.TrimSpace(rawCode))
		if subtle.ConstantTimeCompare([]byte(gotHash), []byte(c.TokenHash)) != 1 {
			return errors.New("invalid enrollment code")
		}
		if err := addTapPasskey(pk); err != nil {
			if strings.Contains(err.Error(), "already registered") {
				return errEnrollDuplicateCred
			}
			return err
		}
		c.Completed = true
		c.CredentialID = pk.ID
		c.Algorithm = pk.Algorithm
		return writeEnrollCeremonyUnlocked(*c)
	})
}

func clearTapEnrollCeremony(ceremonyID string) {
	_ = withTapFileLock(tapEnrollLockPath(), false, func() error {
		if ceremonyID != "" {
			if c, err := readEnrollCeremonyUnlocked(); err == nil && c.ID != ceremonyID {
				return nil
			}
		}
		err := os.Remove(tapEnrollCeremonyPath())
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	})
}

// ---------------------------------------------------------------------------
// Ephemeral in-memory sessions & target-bound challenges on tapServer

type tapWebAuthnSession struct {
	ID           string
	TokenHash    string
	PasskeyID    string
	PasskeyLabel string
	CreatedAt    time.Time
	ExpiresAt    time.Time
	LastSeenAt   time.Time
}

// webAuthnApprovalTarget binds a fresh per-approval WebAuthn challenge to the
// exact target tuple being approved so a signed assertion cannot be replayed
// across beads, options, free-text edits, plan digests, or distill proposals.
type webAuthnApprovalTarget struct {
	RequestNonce string `json:"request_nonce,omitempty"` // binds the reviewed one-time link
	DeviceHash   string `json:"device_hash,omitempty"`   // remote-card purpose only
	Kind         string `json:"kind"`                    // "prompt" | "question" | "plan" | "distill"
	Task         string `json:"task"`                    // bead ID or distill proposal ID
	Ref          string `json:"ref"`                     // expect hash, plan digest, or distill action hash
	Action       string `json:"action"`                  // choice ("1", "text") or "approve" | "dismiss"
	TextHash     string `json:"text_hash,omitempty"`     // SHA-256 hex of normalized free text or dismiss reason
}

func (t webAuthnApprovalTarget) passkeyCard() bool {
	return t.Kind == "question" && strings.HasPrefix(t.Ref, tapPasskeyHashPrefix)
}

// Bind an independently authenticated phone, never a fabricated self-host
// session. Other approval targets cannot use the remote-card purpose.
func (t *webAuthnApprovalTarget) bindApprovalCaller(ident tapIdentity) (string, error) {
	if ident.SelfHost && ident.SessionID != "" {
		return webAuthnPurposeApproval, nil
	}
	if ident.SelfHost || !t.passkeyCard() || t.RequestNonce == "" || ident.NodeID == "" || ident.Device == "" {
		return "", errors.New("remote assertions require a passkey-required question and an authorized device with stable identity")
	}
	t.DeviceHash = sha256HexString(ident.NodeID + "\x00" + ident.Device)
	return webAuthnPurposeRemoteCard, nil
}

type tapWebAuthnChallenge struct {
	ID         string
	Purpose    string
	Challenge  []byte
	Target     webAuthnApprovalTarget
	SessionID  string
	CeremonyID string
	CreatedAt  time.Time
	ExpiresAt  time.Time
}

func computeWebAuthnApprovalChallenge(target webAuthnApprovalTarget, exp time.Time, nonce []byte) ([]byte, error) {
	canon, err := json.Marshal(target)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	_, _ = h.Write([]byte("qm-webauthn-approval-v1\x00"))
	_, _ = h.Write(canon)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strconv.FormatInt(exp.Unix(), 10)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(nonce)
	return h.Sum(nil), nil
}

func (s *tapServer) webAuthnOrigin() (string, error) {
	if !s.tlsEnabled {
		return "", errors.New("WebAuthn self-host mode requires HTTPS ([tap] tls = true)")
	}
	u, err := url.Parse(strings.TrimSpace(s.base))
	if err != nil || !strings.EqualFold(u.Scheme, "https") {
		return "", errors.New("WebAuthn self-host origin must be an https:// URL")
	}
	host := normalizeTapHostname(u.Hostname())
	if !isMagicDNSHostname(host) {
		return "", fmt.Errorf("WebAuthn self-host origin host %q must be a valid domain name", u.Hostname())
	}
	port := u.Port()
	if port == "" || port == "443" {
		return "https://" + host, nil
	}
	return "https://" + net.JoinHostPort(host, port), nil
}

func (s *tapServer) webAuthnRPID(tapCfg TapConfig) (string, error) {
	origin, err := s.webAuthnOrigin()
	if err != nil {
		return "", err
	}
	u, _ := url.Parse(origin)
	host := normalizeTapHostname(u.Hostname())
	if rawRP := strings.TrimSpace(tapCfg.SelfHostWebAuthnRPID); rawRP != "" {
		rp := normalizeTapHostname(rawRP)
		if !isMagicDNSHostname(rp) || !webAuthnRPIDMatchesHost(rp, host) {
			return "", fmt.Errorf("configured WebAuthn RP ID %q does not match HTTPS origin host %q", rawRP, host)
		}
		return rp, nil
	}
	return host, nil
}

func (s *tapServer) pruneWebAuthnLocked(now time.Time) {
	for id, ch := range s.webAuthnChallenges {
		if now.After(ch.ExpiresAt) {
			delete(s.webAuthnChallenges, id)
		}
	}
	for th, sess := range s.webAuthnSessions {
		if now.After(sess.ExpiresAt) {
			delete(s.webAuthnSessions, th)
		}
	}
}

func (s *tapServer) mintWebAuthnChallenge(purpose, sessionID, ceremonyID string, target *webAuthnApprovalTarget, now time.Time) (*tapWebAuthnChallenge, error) {
	id, err := randomHexID(16)
	if err != nil {
		return nil, err
	}
	_, nonce, err := randomB64URL(32)
	if err != nil {
		return nil, err
	}
	exp := now.UTC().Add(tapWebAuthnChallengeTTL)
	challengeBytes := nonce
	var tgt webAuthnApprovalTarget
	if purpose == webAuthnPurposeApproval || purpose == webAuthnPurposeRemoteCard {
		if target == nil || target.Kind == "" || target.Task == "" || target.Ref == "" || target.Action == "" {
			return nil, errors.New("approval challenge requires a complete target tuple")
		}
		tgt = *target
		challengeBytes, err = computeWebAuthnApprovalChallenge(tgt, exp, nonce)
		if err != nil {
			return nil, err
		}
	}

	ch := &tapWebAuthnChallenge{
		ID:         id,
		Purpose:    purpose,
		Challenge:  challengeBytes,
		Target:     tgt,
		SessionID:  sessionID,
		CeremonyID: ceremonyID,
		CreatedAt:  now.UTC(),
		ExpiresAt:  exp,
	}

	s.webAuthnMu.Lock()
	defer s.webAuthnMu.Unlock()
	if s.webAuthnChallenges == nil {
		s.webAuthnChallenges = map[string]*tapWebAuthnChallenge{}
	}
	s.pruneWebAuthnLocked(now)
	if len(s.webAuthnChallenges) >= tapWebAuthnMaxChallenges {
		// Evict oldest challenge to keep memory bounded.
		var oldestID string
		var oldestAt time.Time
		for k, v := range s.webAuthnChallenges {
			if oldestID == "" || v.CreatedAt.Before(oldestAt) {
				oldestID = k
				oldestAt = v.CreatedAt
			}
		}
		if oldestID != "" {
			delete(s.webAuthnChallenges, oldestID)
		}
	}
	s.webAuthnChallenges[id] = ch
	return ch, nil
}

// consumeWebAuthnChallenge atomically pops and deletes challenge id so no
// challenge can ever be replayed or raced concurrently.
func (s *tapServer) consumeWebAuthnChallenge(id, purpose, sessionID, ceremonyID string, expectedTarget *webAuthnApprovalTarget, now time.Time) (*tapWebAuthnChallenge, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, errors.New("WebAuthn challenge ID is missing")
	}
	s.webAuthnMu.Lock()
	s.pruneWebAuthnLocked(now)
	ch, ok := s.webAuthnChallenges[id]
	if ok {
		delete(s.webAuthnChallenges, id)
	}
	s.webAuthnMu.Unlock()

	if !ok {
		return nil, errors.New("WebAuthn challenge is unknown, expired, or already used")
	}
	if now.After(ch.ExpiresAt) {
		return nil, errors.New("WebAuthn challenge has expired")
	}
	if ch.Purpose != purpose {
		return nil, errors.New("WebAuthn challenge purpose does not match this action")
	}
	if purpose == webAuthnPurposeApproval || purpose == webAuthnPurposeRemoteCard {
		if purpose == webAuthnPurposeApproval && (ch.SessionID == "" || ch.SessionID != sessionID) {
			return nil, errors.New("WebAuthn challenge does not belong to this session")
		}
		if expectedTarget == nil || ch.Target != *expectedTarget {
			return nil, errors.New("WebAuthn challenge does not match this approval target")
		}
	}
	if purpose == webAuthnPurposeEnroll {
		if ch.CeremonyID == "" || ch.CeremonyID != ceremonyID {
			return nil, errors.New("WebAuthn challenge does not match this enrollment ceremony")
		}
	}
	return ch, nil
}

func (s *tapServer) createWebAuthnSession(pk tapPasskey, ttl time.Duration, now time.Time) (rawCookieToken string, sess *tapWebAuthnSession, err error) {
	if ttl < minSelfHostWebAuthnSessionTTL {
		ttl = defaultSelfHostWebAuthnSessionTTL
	}
	rawToken, _, err := randomB64URL(32)
	if err != nil {
		return "", nil, err
	}
	sessID, err := randomHexID(16)
	if err != nil {
		return "", nil, err
	}
	tokHash := sha256HexString(rawToken)
	sess = &tapWebAuthnSession{
		ID:           sessID,
		TokenHash:    tokHash,
		PasskeyID:    pk.ID,
		PasskeyLabel: pk.Label,
		CreatedAt:    now.UTC(),
		ExpiresAt:    now.UTC().Add(ttl),
		LastSeenAt:   now.UTC(),
	}
	s.webAuthnMu.Lock()
	defer s.webAuthnMu.Unlock()
	if s.webAuthnSessions == nil {
		s.webAuthnSessions = map[string]*tapWebAuthnSession{}
	}
	s.pruneWebAuthnLocked(now)
	if len(s.webAuthnSessions) >= tapWebAuthnMaxSessions {
		var oldestKey string
		var oldestAt time.Time
		for k, v := range s.webAuthnSessions {
			if oldestKey == "" || v.LastSeenAt.Before(oldestAt) {
				oldestKey = k
				oldestAt = v.LastSeenAt
			}
		}
		if oldestKey != "" {
			delete(s.webAuthnSessions, oldestKey)
		}
	}
	s.webAuthnSessions[tokHash] = sess
	return rawToken, sess, nil
}

func (s *tapServer) deleteWebAuthnSessionFromRequest(r *http.Request) bool {
	c, err := r.Cookie(tapWebAuthnSessionCookie)
	if err != nil || strings.TrimSpace(c.Value) == "" {
		return false
	}
	tokHash := sha256HexString(c.Value)
	s.webAuthnMu.Lock()
	defer s.webAuthnMu.Unlock()
	sess, existed := s.webAuthnSessions[tokHash]
	delete(s.webAuthnSessions, tokHash)
	if existed && sess != nil && sess.ID != "" {
		for chID, ch := range s.webAuthnChallenges {
			if ch.SessionID == sess.ID {
				delete(s.webAuthnChallenges, chID)
			}
		}
	}
	return existed
}

func (s *tapServer) validateSelfHostSession(r *http.Request, activePasskeys []tapPasskey, now time.Time) (*tapWebAuthnSession, tapPasskey, bool) {
	c, err := r.Cookie(tapWebAuthnSessionCookie)
	if err != nil || strings.TrimSpace(c.Value) == "" {
		return nil, tapPasskey{}, false
	}
	tokHash := sha256HexString(c.Value)
	s.webAuthnMu.Lock()
	sess, ok := s.webAuthnSessions[tokHash]
	if ok && now.After(sess.ExpiresAt) {
		delete(s.webAuthnSessions, tokHash)
		ok = false
		sess = nil
	}
	var copySess tapWebAuthnSession
	if ok {
		sess.LastSeenAt = now.UTC()
		copySess = *sess
	}
	s.webAuthnMu.Unlock()
	if !ok {
		return nil, tapPasskey{}, false
	}
	pk, active := findActivePasskey(activePasskeys, copySess.PasskeyID)
	if !active {
		// Passkey was revoked: purge session immediately.
		s.webAuthnMu.Lock()
		delete(s.webAuthnSessions, tokHash)
		s.webAuthnMu.Unlock()
		return nil, tapPasskey{}, false
	}
	return &copySess, pk, true
}

func (s *tapServer) isSelfHostSessionActive(sessionID, passkeyID string, now time.Time) bool {
	if sessionID == "" || passkeyID == "" {
		return false
	}
	activePasskeys, _, err := loadActiveTapPasskeys()
	if err != nil || len(activePasskeys) == 0 {
		return false
	}
	if _, ok := findActivePasskey(activePasskeys, passkeyID); !ok {
		// Purge any sessions bound to the revoked passkey.
		s.webAuthnMu.Lock()
		for k, sess := range s.webAuthnSessions {
			if sess.PasskeyID == passkeyID {
				delete(s.webAuthnSessions, k)
			}
		}
		s.webAuthnMu.Unlock()
		return false
	}
	s.webAuthnMu.Lock()
	defer s.webAuthnMu.Unlock()
	for k, sess := range s.webAuthnSessions {
		if sess.ID == sessionID {
			if now.After(sess.ExpiresAt) {
				delete(s.webAuthnSessions, k)
				return false
			}
			return sess.PasskeyID == passkeyID
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Cryptographic W3C WebAuthn registration & assertion verification

type webAuthnClientData struct {
	Type        string `json:"type"`
	Challenge   string `json:"challenge"`
	Origin      string `json:"origin"`
	CrossOrigin bool   `json:"crossOrigin"`
}

func verifyWebAuthnClientData(rawJSON []byte, expectedType string, expectedChallenge []byte, expectedOrigin string) error {
	if len(rawJSON) == 0 || len(rawJSON) > 8*1024 {
		return errors.New("webauthn: clientDataJSON is missing or oversized")
	}
	var cd webAuthnClientData
	if err := json.Unmarshal(rawJSON, &cd); err != nil {
		return fmt.Errorf("webauthn: invalid clientDataJSON: %w", err)
	}
	if cd.Type != expectedType {
		return fmt.Errorf("webauthn: clientDataJSON.type %q != %q", cd.Type, expectedType)
	}
	if cd.CrossOrigin {
		return errors.New("webauthn: cross-origin credential requests are not allowed")
	}
	wantChallenge := base64.RawURLEncoding.EncodeToString(expectedChallenge)
	if subtle.ConstantTimeCompare([]byte(cd.Challenge), []byte(wantChallenge)) != 1 {
		return errors.New("webauthn: clientDataJSON.challenge mismatch")
	}
	if !strings.HasPrefix(cd.Origin, "https://") || cd.Origin != strings.TrimSpace(cd.Origin) || strings.HasSuffix(cd.Origin, "/") {
		return errors.New("webauthn: clientDataJSON.origin must be an exact https:// origin")
	}
	gotCanon, okGot := canonicalTapOrigin(cd.Origin)
	wantCanon, okWant := canonicalTapOrigin(expectedOrigin)
	if !okGot || !okWant || gotCanon != wantCanon {
		return errors.New("webauthn: clientDataJSON.origin mismatch")
	}
	return nil
}

func verifyWebAuthnAuthFlagsAndRP(ad webAuthnAuthData, rpID string, requireUV bool) error {
	wantRP := sha256.Sum256([]byte(rpID))
	if subtle.ConstantTimeCompare(ad.RPIDHash[:], wantRP[:]) != 1 {
		return errors.New("webauthn: authenticatorData rpIdHash mismatch")
	}
	if ad.Flags&webAuthnFlagUP == 0 {
		return errors.New("webauthn: user presence (UP) flag is not set")
	}
	if requireUV && ad.Flags&webAuthnFlagUV == 0 {
		return errors.New("webauthn: user verification (UV) flag is required")
	}
	return nil
}

type webAuthnAssertionPayload struct {
	ID       string `json:"id"`
	RawID    string `json:"rawId"`
	Type     string `json:"type"`
	Response struct {
		AuthenticatorData string `json:"authenticatorData"`
		ClientDataJSON    string `json:"clientDataJSON"`
		Signature         string `json:"signature"`
		UserHandle        string `json:"userHandle,omitempty"`
	} `json:"response"`
}

type webAuthnAttestationPayload struct {
	ID       string `json:"id"`
	RawID    string `json:"rawId"`
	Type     string `json:"type"`
	Response struct {
		AttestationObject string `json:"attestationObject"`
		ClientDataJSON    string `json:"clientDataJSON"`
	} `json:"response"`
}

func verifyWebAuthnRegistration(att webAuthnAttestationPayload, expectedChallenge []byte, rpID, expectedOrigin string, requireUV bool) (webAuthnAuthData, error) {
	if att.Type != "" && att.Type != "public-key" {
		return webAuthnAuthData{}, errors.New("webauthn: unexpected credential type")
	}
	clientDataRaw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(att.Response.ClientDataJSON))
	if err != nil {
		return webAuthnAuthData{}, errors.New("webauthn: invalid clientDataJSON encoding")
	}
	if err := verifyWebAuthnClientData(clientDataRaw, "webauthn.create", expectedChallenge, expectedOrigin); err != nil {
		return webAuthnAuthData{}, err
	}
	attObjRaw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(att.Response.AttestationObject))
	if err != nil {
		return webAuthnAuthData{}, errors.New("webauthn: invalid attestationObject encoding")
	}
	_, authDataRaw, err := parseWebAuthnAttestationObject(attObjRaw)
	if err != nil {
		return webAuthnAuthData{}, err
	}
	ad, err := parseWebAuthnAuthData(authDataRaw, true)
	if err != nil {
		return webAuthnAuthData{}, err
	}
	if err := verifyWebAuthnAuthFlagsAndRP(ad, rpID, requireUV); err != nil {
		return webAuthnAuthData{}, err
	}
	credIDB64 := base64.RawURLEncoding.EncodeToString(ad.CredentialID)
	if att.RawID != "" && att.RawID != credIDB64 {
		return webAuthnAuthData{}, errors.New("webauthn: rawId does not match attested credential ID")
	}
	if att.ID != "" && att.ID != credIDB64 {
		return webAuthnAuthData{}, errors.New("webauthn: id does not match attested credential ID")
	}
	return ad, nil
}

func verifyWebAuthnAssertion(assertion webAuthnAssertionPayload, activePasskeys []tapPasskey, expectedChallenge []byte, rpID, expectedOrigin string, requireUV bool, now time.Time) (tapPasskey, error) {
	if assertion.Type != "" && assertion.Type != "public-key" {
		return tapPasskey{}, errors.New("webauthn: unexpected credential type")
	}
	credID := strings.TrimSpace(assertion.RawID)
	if credID == "" {
		credID = strings.TrimSpace(assertion.ID)
	}
	if assertion.ID != "" && assertion.RawID != "" && assertion.ID != assertion.RawID {
		return tapPasskey{}, errors.New("webauthn: assertion id and rawId mismatch")
	}
	pk, ok := findActivePasskey(activePasskeys, credID)
	if !ok {
		return tapPasskey{}, errors.New("webauthn: unknown or revoked passkey credential")
	}
	pubKey, err := pk.parsedPublicKey()
	if err != nil {
		return tapPasskey{}, err
	}
	clientDataRaw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(assertion.Response.ClientDataJSON))
	if err != nil {
		return tapPasskey{}, errors.New("webauthn: invalid clientDataJSON encoding")
	}
	if err := verifyWebAuthnClientData(clientDataRaw, "webauthn.get", expectedChallenge, expectedOrigin); err != nil {
		return tapPasskey{}, err
	}
	authDataRaw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(assertion.Response.AuthenticatorData))
	if err != nil {
		return tapPasskey{}, errors.New("webauthn: invalid authenticatorData encoding")
	}
	ad, err := parseWebAuthnAuthData(authDataRaw, false)
	if err != nil {
		return tapPasskey{}, err
	}
	if err := verifyWebAuthnAuthFlagsAndRP(ad, rpID, requireUV); err != nil {
		return tapPasskey{}, err
	}
	sigRaw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(assertion.Response.Signature))
	if err != nil {
		return tapPasskey{}, errors.New("webauthn: invalid signature encoding")
	}
	if err := verifyCOSESignature(pubKey, authDataRaw, clientDataRaw, sigRaw); err != nil {
		return tapPasskey{}, err
	}
	updated, err := commitTapPasskeyUsage(pk.ID, ad.SignCount, now)
	if err != nil {
		return tapPasskey{}, err
	}
	return updated, nil
}

// ---------------------------------------------------------------------------
// Self-host peer detection & per-approval assertion check

func (s *tapServer) isPeerSelfHost(peerIP net.IP) (self tapSelfIdentity, isSelf bool, reason string, err error) {
	self, err = s.resolveSelfIdentity()
	if err != nil {
		s.logf("tap: self-identity check failed: %v", err)
		return tapSelfIdentity{}, false, "host self-identity could not be determined", err
	}
	if (s.boundIP != nil && peerIP.Equal(s.boundIP)) || self.matchesIP(peerIP) {
		return self, true, "", nil
	}
	return self, false, "", nil
}

func (s *tapServer) requireSelfHostWebAuthnContext(w http.ResponseWriter, r *http.Request, jsonResp bool) (tapSelfIdentity, TapConfig, bool) {
	fail := func(status int, reason string) (tapSelfIdentity, TapConfig, bool) {
		if jsonResp {
			s.refuseJSON(w, status, "", reason)
		} else {
			s.refuse(w, status, "", reason)
		}
		return tapSelfIdentity{}, TapConfig{}, false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	peerIP := net.ParseIP(host)
	if err != nil || !isTailnetIP(peerIP) {
		return fail(http.StatusForbidden, "the tap did not come over the tailnet")
	}
	tapCfg, reason, ok := s.liveTapGate()
	if !ok {
		return fail(http.StatusForbidden, reason)
	}
	if !tapCfg.SelfHostWebAuthn || !tapCfg.TLS || !s.tlsEnabled || r.TLS == nil {
		return fail(http.StatusForbidden, "self-host WebAuthn passkey mode is not enabled over HTTPS")
	}
	self, isSelf, selfReason, serr := s.isPeerSelfHost(peerIP)
	if serr != nil {
		return fail(http.StatusForbidden, selfReason)
	}
	if !isSelf {
		return fail(http.StatusForbidden, "passkey authentication endpoints are restricted to the host machine")
	}
	return self, tapCfg, true
}

// verifySelfHostApprovalAssertion enforces the fresh per-approval WebAuthn
// hard wall on every self-host approval POST before any nonce is spent or
// mutation is executed.
func (s *tapServer) verifySelfHostApprovalAssertion(w http.ResponseWriter, r *http.Request, ident tapIdentity, bead string, target webAuthnApprovalTarget) (tapPasskey, bool) {
	if !ident.SelfHost {
		s.refuse(w, http.StatusForbidden, bead, "self-host approval requires a self-host session")
		return tapPasskey{}, false
	}
	proof := s.verifyTapApprovalAssertion(w, r, ident, bead, target)
	if proof == nil {
		return tapPasskey{}, false
	}
	return proof.signer, true
}

// Internal result of consuming and verifying a challenge. Never decoded
// from an answer request or inferred from an actor or transport label.
type verifiedTapApproval struct {
	target webAuthnApprovalTarget
	signer tapPasskey
}

func (s *tapServer) verifyTapApprovalAssertion(w http.ResponseWriter, r *http.Request, ident tapIdentity, bead string, target webAuthnApprovalTarget) *verifiedTapApproval {
	purpose, err := target.bindApprovalCaller(ident)
	if err != nil {
		s.refuse(w, http.StatusForbidden, bead, err.Error())
		return nil
	}
	tapCfg, err := s.currentTapConfig()
	if err != nil || (ident.SelfHost && !tapCfg.SelfHostWebAuthn) || !tapCfg.TLS || !s.tlsEnabled || r.TLS == nil {
		s.refuse(w, http.StatusForbidden, bead, "HTTPS passkey verification is not active (nothing was spent)")
		return nil
	}
	challengeID := strings.TrimSpace(r.PostFormValue("webauthn_challenge_id"))
	rawAssertion := strings.TrimSpace(r.PostFormValue("webauthn_assertion"))
	if challengeID == "" || rawAssertion == "" {
		s.refuse(w, http.StatusForbidden, bead, "a fresh WebAuthn passkey assertion is required for this approval (nothing was spent)")
		return nil
	}
	var payload webAuthnAssertionPayload
	if err := json.Unmarshal([]byte(rawAssertion), &payload); err != nil {
		s.refuse(w, http.StatusForbidden, bead, "malformed WebAuthn approval assertion (nothing was spent)")
		return nil
	}
	now := s.now()
	ch, err := s.consumeWebAuthnChallenge(challengeID, purpose, ident.SessionID, "", &target, now)
	if err != nil {
		s.refuse(w, http.StatusForbidden, bead, err.Error()+" (nothing was spent)")
		return nil
	}
	origin, err := s.webAuthnOrigin()
	if err != nil {
		s.refuse(w, http.StatusForbidden, bead, err.Error()+" (nothing was spent)")
		return nil
	}
	rpID, err := s.webAuthnRPID(tapCfg)
	if err != nil {
		s.refuse(w, http.StatusForbidden, bead, err.Error()+" (nothing was spent)")
		return nil
	}
	activePasskeys, _, err := loadActiveTapPasskeys()
	if err != nil || len(activePasskeys) == 0 {
		s.refuse(w, http.StatusForbidden, bead, "no active operator passkeys enrolled (nothing was spent)")
		return nil
	}
	pk, err := verifyWebAuthnAssertion(payload, activePasskeys, ch.Challenge, rpID, origin, target.passkeyCard() || tapCfg.SelfHostWebAuthnRequireUV, now)
	if err != nil {
		s.refuse(w, http.StatusForbidden, bead, err.Error()+" (nothing was spent)")
		return nil
	}
	return &verifiedTapApproval{target: ch.Target, signer: pk}
}

func formatTapVia(ident tapIdentity, approvedBy *tapPasskey) string {
	if !ident.SelfHost {
		if approvedBy != nil {
			return fmt.Sprintf("tap (device %s, verified passkey sha256:%s)", ident.Device, sha256HexString(approvedBy.ID)[:24])
		}
		return "tap (device " + ident.Device + ")"
	}
	label := ident.PasskeyLabel
	shortID := ident.PasskeyID
	if approvedBy != nil && approvedBy.ID != "" {
		label = approvedBy.Label
		shortID = approvedBy.shortID()
	} else if len(shortID) > 10 {
		shortID = shortID[:10]
	}
	if label != "" {
		return fmt.Sprintf("tap (device %s, passkey %s [%s])", ident.Device, label, shortID)
	}
	return fmt.Sprintf("tap (device %s, passkey [%s])", ident.Device, shortID)
}

func (s *tapServer) journalWebAuthnEvent(action, text string) {
	rec := journalRecord{
		At:     s.now(),
		Kind:   journalTap,
		Class:  -1,
		Action: action,
		Pass:   true,
		Text:   text,
	}
	if err := appendJournal(rec); err != nil {
		s.logf("tap: journal %s: %v", action, err)
	}
}

// ---------------------------------------------------------------------------
// HTTP handlers for /desk/auth/*

func writeWebAuthnJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func readWebAuthnJSONBody(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, tapWebAuthnPostMaxBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func webAuthnAllowCredentials(passkeys []tapPasskey) []map[string]string {
	out := make([]map[string]string, 0, len(passkeys))
	for _, pk := range passkeys {
		out = append(out, map[string]string{
			"type": "public-key",
			"id":   pk.ID,
		})
	}
	return out
}

func webAuthnUserVerification(requireUV bool) string {
	if requireUV {
		return "required"
	}
	return "preferred"
}

func (s *tapServer) handleWebAuthnLoginOptions(w http.ResponseWriter, r *http.Request) {
	_, tapCfg, ok := s.requireSelfHostWebAuthnContext(w, r, true)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "login options requires POST")
		return
	}
	if !s.requireSameOriginPost(w, r, "") {
		return
	}
	activePasskeys, _, err := loadActiveTapPasskeys()
	if err != nil {
		s.refuseJSON(w, http.StatusForbidden, "", "passkey store unavailable")
		return
	}
	if len(activePasskeys) == 0 {
		s.refuseJSON(w, http.StatusForbidden, "", "no operator passkeys are enrolled")
		return
	}
	rpID, err := s.webAuthnRPID(tapCfg)
	if err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, "", err.Error())
		return
	}
	ch, err := s.mintWebAuthnChallenge(webAuthnPurposeLogin, "", "", nil, s.now())
	if err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, "", "could not mint WebAuthn challenge")
		return
	}
	writeWebAuthnJSON(w, http.StatusOK, map[string]any{
		"challenge_id": ch.ID,
		"publicKey": map[string]any{
			"challenge":        base64.RawURLEncoding.EncodeToString(ch.Challenge),
			"rpId":             rpID,
			"timeout":          int(tapWebAuthnChallengeTTL.Milliseconds()),
			"userVerification": webAuthnUserVerification(tapCfg.SelfHostWebAuthnRequireUV),
			"allowCredentials": webAuthnAllowCredentials(activePasskeys),
		},
	})
}

func (s *tapServer) handleWebAuthnLoginVerify(w http.ResponseWriter, r *http.Request) {
	self, tapCfg, ok := s.requireSelfHostWebAuthnContext(w, r, true)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "login verify requires POST")
		return
	}
	if !s.requireSameOriginPost(w, r, "") {
		return
	}
	var req struct {
		ChallengeID string                   `json:"challenge_id"`
		Assertion   webAuthnAssertionPayload `json:"assertion"`
	}
	if err := readWebAuthnJSONBody(w, r, &req); err != nil {
		s.refuseJSON(w, http.StatusBadRequest, "", "invalid login verification payload")
		return
	}
	now := s.now()
	ch, err := s.consumeWebAuthnChallenge(req.ChallengeID, webAuthnPurposeLogin, "", "", nil, now)
	if err != nil {
		s.refuseJSON(w, http.StatusForbidden, "", err.Error())
		return
	}
	activePasskeys, _, err := loadActiveTapPasskeys()
	if err != nil || len(activePasskeys) == 0 {
		s.refuseJSON(w, http.StatusForbidden, "", "no operator passkeys are enrolled")
		return
	}
	origin, err := s.webAuthnOrigin()
	if err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, "", err.Error())
		return
	}
	rpID, err := s.webAuthnRPID(tapCfg)
	if err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, "", err.Error())
		return
	}
	pk, err := verifyWebAuthnAssertion(req.Assertion, activePasskeys, ch.Challenge, rpID, origin, tapCfg.SelfHostWebAuthnRequireUV, now)
	if err != nil {
		s.refuseJSON(w, http.StatusForbidden, "", err.Error())
		return
	}
	ttl := tapCfg.selfHostSessionTTL()
	rawToken, sess, err := s.createWebAuthnSession(pk, ttl, now)
	if err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, "", "could not create session")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     tapWebAuthnSessionCookie,
		Value:    rawToken,
		Path:     "/",
		MaxAge:   int(ttl.Seconds()),
		Expires:  sess.ExpiresAt,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteStrictMode,
	})
	s.invalidateInboxCache()
	s.journalWebAuthnEvent("webauthn_unlock", fmt.Sprintf("TAP UNLOCKED: self-host %s via passkey %s [%s]", self.Device, pk.Label, pk.shortID()))
	writeWebAuthnJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"label":      pk.Label,
		"expires_at": sess.ExpiresAt,
	})
}

func (s *tapServer) handleWebAuthnLogout(w http.ResponseWriter, r *http.Request) {
	self, _, ok := s.requireSelfHostWebAuthnContext(w, r, true)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "logout requires POST")
		return
	}
	if !s.requireSameOriginPost(w, r, "") {
		return
	}
	if s.deleteWebAuthnSessionFromRequest(r) {
		s.journalWebAuthnEvent("webauthn_lock", fmt.Sprintf("TAP LOCKED: self-host %s session closed", self.Device))
	}
	http.SetCookie(w, &http.Cookie{
		Name:     tapWebAuthnSessionCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		Expires:  time.Unix(0, 0).UTC(),
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteStrictMode,
	})
	s.invalidateInboxCache()
	writeWebAuthnJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *tapServer) handleWebAuthnAssertionOptions(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.requireDeskAuth(w, r, true)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "assertion options requires POST")
		return
	}
	if !s.requireSameOriginPost(w, r, "") {
		return
	}
	var req struct {
		Kind   string `json:"kind"` // "tap" | "plan" | "distill"
		Token  string `json:"token"`
		Choice string `json:"choice"`
		Text   string `json:"text"`
		Digest string `json:"digest"`
		ID     string `json:"id"`
		Action string `json:"action"`
		Reason string `json:"reason"`
	}
	if err := readWebAuthnJSONBody(w, r, &req); err != nil {
		s.refuseJSON(w, http.StatusBadRequest, "", "invalid assertion options request")
		return
	}
	if !ident.SelfHost && (req.Kind != "tap" || s.fullCfg.isAuthoritativeV2() || s.env.cfg.isAuthoritativeV2() || s.v1Authority != nil) {
		s.refuseJSON(w, http.StatusForbidden, "", "remote passkey confirmation is only available for tap question cards in legacy mode")
		return
	}
	tapCfg, err := s.currentTapConfig()
	if err != nil || (ident.SelfHost && !tapCfg.SelfHostWebAuthn) || !tapCfg.TLS || !s.tlsEnabled || r.TLS == nil {
		s.refuseJSON(w, http.StatusForbidden, "", "HTTPS passkey verification is not active")
		return
	}
	secret, err := s.currentTapSecret()
	if err != nil {
		s.refuseJSON(w, http.StatusForbidden, "", "tap secret is unavailable or revoked")
		return
	}
	now := s.now()
	target, status, errMsg := s.resolveApprovalTargetForOptions(req.Kind, req.Token, req.Choice, req.Text, req.Digest, req.ID, req.Action, req.Reason, ident, secret, now)
	if errMsg != "" {
		s.refuseJSON(w, status, "", errMsg)
		return
	}
	activePasskeys, _, err := loadActiveTapPasskeys()
	if err != nil || len(activePasskeys) == 0 {
		s.refuseJSON(w, http.StatusForbidden, "", "no active operator passkeys are enrolled")
		return
	}
	rpID, err := s.webAuthnRPID(tapCfg)
	if err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, "", err.Error())
		return
	}
	purpose, err := target.bindApprovalCaller(ident)
	if err != nil {
		s.refuseJSON(w, http.StatusForbidden, "", err.Error())
		return
	}
	ch, err := s.mintWebAuthnChallenge(purpose, ident.SessionID, "", &target, now)
	if err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, "", "could not mint approval challenge")
		return
	}
	writeWebAuthnJSON(w, http.StatusOK, map[string]any{
		"challenge_id": ch.ID,
		"publicKey": map[string]any{
			"challenge":        base64.RawURLEncoding.EncodeToString(ch.Challenge),
			"rpId":             rpID,
			"timeout":          int(tapWebAuthnChallengeTTL.Milliseconds()),
			"userVerification": webAuthnUserVerification(target.passkeyCard() || tapCfg.SelfHostWebAuthnRequireUV),
			"allowCredentials": webAuthnAllowCredentials(activePasskeys),
		},
	})
}

func (s *tapServer) resolveApprovalTargetForOptions(kind, token, rawChoice, rawText, refDigest, proposalID, action, rawReason string, ident tapIdentity, secret []byte, now time.Time) (webAuthnApprovalTarget, int, string) {
	switch kind {
	case "tap":
		claims, err := parseTapToken(secret, strings.TrimSpace(token), now)
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, errTapExpired) {
				status = http.StatusGone
			}
			return webAuthnApprovalTarget{}, status, err.Error()
		}
		choice, text, errMsg := validateTapAnswerInput(claims, rawChoice, rawText)
		if errMsg != "" {
			return webAuthnApprovalTarget{}, http.StatusBadRequest, errMsg
		}
		target := buildTapApprovalTarget(claims, choice, text)
		if !ident.SelfHost && !target.passkeyCard() {
			return webAuthnApprovalTarget{}, http.StatusForbidden, "this is not a passkey-required question"
		}
		if err := s.checkLivePasskeyCard(target); err != nil {
			return webAuthnApprovalTarget{}, http.StatusConflict, err.Error()
		}
		return target, 0, ""

	case "plan":
		claims, err := parsePlanTapToken(secret, strings.TrimSpace(token), now)
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, errTapExpired) {
				status = http.StatusGone
			}
			return webAuthnApprovalTarget{}, status, err.Error()
		}
		p, digest, err := loadPlan(strings.TrimSpace(refDigest))
		if err != nil {
			return webAuthnApprovalTarget{}, http.StatusNotFound, err.Error()
		}
		if claims.Digest != digest || claims.Bead != p.Bead {
			return webAuthnApprovalTarget{}, http.StatusBadRequest, "approval token does not match this plan"
		}
		if !strings.EqualFold(claims.Device, ident.Device) {
			return webAuthnApprovalTarget{}, http.StatusForbidden, "approval token was minted for another device"
		}
		return webAuthnApprovalTarget{
			Kind:   tapKindPlan,
			Task:   p.Bead,
			Ref:    digest,
			Action: "approve",
		}, 0, ""

	case "distill":
		if !s.fullCfg.Distill.enabled() {
			return webAuthnApprovalTarget{}, http.StatusForbidden, "distill is disabled in config.toml"
		}
		claims, err := parseDistillTapToken(secret, strings.TrimSpace(token), now)
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, errTapExpired) {
				status = http.StatusGone
			}
			return webAuthnApprovalTarget{}, status, err.Error()
		}
		if claims.ProposalID != strings.TrimSpace(proposalID) || claims.Action != strings.TrimSpace(action) {
			return webAuthnApprovalTarget{}, http.StatusBadRequest, "proposal token does not match this proposal or action"
		}
		if !strings.EqualFold(claims.Device, ident.Device) {
			return webAuthnApprovalTarget{}, http.StatusForbidden, "proposal token was minted for another device"
		}
		reason := strings.TrimSpace(rawReason)
		if claims.Action == "dismiss" && utf8.RuneCountInString(reason) > distillMaxReasonRunes {
			return webAuthnApprovalTarget{}, http.StatusBadRequest, fmt.Sprintf("dismiss reason exceeds %d characters", distillMaxReasonRunes)
		}
		textHash := ""
		if claims.Action == "dismiss" {
			textHash = sha256HexIfNonEmpty(reason)
		}
		return webAuthnApprovalTarget{
			Kind:     tapKindDistill,
			Task:     claims.ProposalID,
			Ref:      claims.ActionHash,
			Action:   claims.Action,
			TextHash: textHash,
		}, 0, ""

	default:
		return webAuthnApprovalTarget{}, http.StatusBadRequest, "unsupported approval kind"
	}
}

// Recheck at options and again at submit before spending the signed link.
func (s *tapServer) checkLivePasskeyCard(target webAuthnApprovalTarget) error {
	if !target.passkeyCard() {
		return nil
	}
	b, q, err := beadQuestion(s.env, target.Task)
	if err != nil || q.Hash != target.Ref {
		return errors.New("this question revision is no longer live")
	}
	if _, a := questionWorker(s.env, b); a != nil && a.Status == "working" {
		return errWorkerWorking
	}
	if target.Action != tapChoiceFreeText {
		_, err = q.choose(target.Action)
	}
	return err
}

func validateTapAnswerInput(c tapClaims, rawChoice, rawText string) (choice, text, errMsg string) {
	text = normalizeTapFreeText(rawText)
	formChoice := strings.TrimSpace(rawChoice)
	choice = c.Choice

	if c.Kind == tapKindPrompt {
		if strings.TrimSpace(text) != "" {
			return "", "", "approval prompts do not accept free text"
		}
		if formChoice != "" && formChoice != c.Choice {
			return "", "", fmt.Sprintf("this tap link is for option %s, not %s", c.Choice, formChoice)
		}
		return choice, "", ""
	}
	if n := utf8.RuneCountInString(text); n > tapMaxFreeTextRunes {
		return "", "", fmt.Sprintf("free-text answer is %d characters, over the %d-character limit (this link was not spent — edit and submit again)", n, tapMaxFreeTextRunes)
	}
	if c.Choice == tapChoiceFreeText {
		if formChoice == "" || formChoice == tapChoiceFreeText {
			choice = tapChoiceFreeText
		} else {
			n, err := strconv.Atoi(formChoice)
			if err != nil || n < 1 || n > maxQuestionOptions {
				return "", "", fmt.Sprintf("invalid option %q (this link was not spent)", formChoice)
			}
			choice = formChoice
		}
	} else {
		switch {
		case formChoice == "" || formChoice == c.Choice:
			choice = c.Choice
		case formChoice == tapChoiceFreeText:
			choice = tapChoiceFreeText
		default:
			return "", "", fmt.Sprintf("this tap link is for option %s, not %s (this link was not spent)", c.Choice, formChoice)
		}
	}
	if choice == tapChoiceFreeText && strings.TrimSpace(text) == "" {
		return "", "", "free-text answer cannot be empty (this link was not spent)"
	}
	if choice != tapChoiceFreeText && strings.TrimSpace(text) == "" {
		text = ""
	}
	return choice, text, ""
}

func buildTapApprovalTarget(c tapClaims, choice, text string) webAuthnApprovalTarget {
	kind := "prompt"
	textHash := ""
	if c.Kind == tapKindQuestion {
		kind = "question"
		textHash = sha256HexIfNonEmpty(text)
	}
	return webAuthnApprovalTarget{
		RequestNonce: c.Nonce,
		Kind:         kind,
		Task:         c.Bead,
		Ref:          c.Hash,
		Action:       choice,
		TextHash:     textHash,
	}
}

func (s *tapServer) handleWebAuthnEnrollPage(w http.ResponseWriter, r *http.Request) {
	_, tapCfg, ok := s.requireSelfHostWebAuthnContext(w, r, false)
	if !ok {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		s.refuse(w, http.StatusMethodNotAllowed, "", "enrollment page is GET only")
		return
	}
	ceremony, err := loadActiveEnrollCeremony(s.now())
	if err != nil {
		s.refuse(w, http.StatusForbidden, "", "no active passkey enrollment ceremony (run `quartermaster tap passkey enroll` in an interactive terminal first)")
		return
	}
	rpID, err := s.webAuthnRPID(tapCfg)
	if err != nil {
		s.refuse(w, http.StatusInternalServerError, "", err.Error())
		return
	}
	nonce := newTapCSPNonce()
	var buf bytes.Buffer
	data := struct {
		CSPNonce   string
		MetaCSP    string
		Label      string
		RPID       string
		Operator   string
		Expires    time.Time
		WebAuthnJS template.JS
	}{
		CSPNonce:   nonce,
		MetaCSP:    tapConfirmMetaCSP(nonce),
		Label:      ceremony.Label,
		RPID:       rpID,
		Operator:   s.fullCfg.operatorName(),
		Expires:    ceremony.ExpiresAt,
		WebAuthnJS: template.JS(tapWebAuthnEmbeddedJS),
	}
	if err := tapWebAuthnEnrollTmpl.Execute(&buf, data); err != nil {
		s.logf("tap: render enroll page: %v", err)
		tapPage(w, http.StatusInternalServerError, "Enrollment error", "Could not render enrollment page.")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", tapFrameAncestorsCSP)
	w.Header().Set("X-Frame-Options", tapXFrameOptions)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", tapReferrerPolicy)
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(buf.Bytes())
	}
}

func (s *tapServer) handleWebAuthnEnrollOptions(w http.ResponseWriter, r *http.Request) {
	_, tapCfg, ok := s.requireSelfHostWebAuthnContext(w, r, true)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "enroll options requires POST")
		return
	}
	if !s.requireSameOriginPost(w, r, "") {
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := readWebAuthnJSONBody(w, r, &req); err != nil {
		s.refuseJSON(w, http.StatusBadRequest, "", "invalid enrollment request")
		return
	}
	now := s.now()
	ceremony, err := verifyEnrollCeremonyCode(req.Code, now)
	if err != nil {
		s.refuseJSON(w, http.StatusForbidden, "", err.Error())
		return
	}
	rpID, err := s.webAuthnRPID(tapCfg)
	if err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, "", err.Error())
		return
	}
	activePasskeys, _, err := loadActiveTapPasskeys()
	if err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, "", "could not read passkey store")
		return
	}
	ch, err := s.mintWebAuthnChallenge(webAuthnPurposeEnroll, "", ceremony.ID, nil, now)
	if err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, "", "could not mint enrollment challenge")
		return
	}
	op := s.fullCfg.operatorName()
	userIDHash := sha256.Sum256([]byte("qm-operator:" + rpID + ":" + op))
	writeWebAuthnJSON(w, http.StatusOK, map[string]any{
		"challenge_id": ch.ID,
		"label":        ceremony.Label,
		"publicKey": map[string]any{
			"challenge": base64.RawURLEncoding.EncodeToString(ch.Challenge),
			"rp": map[string]string{
				"id":   rpID,
				"name": "Quartermaster Desk",
			},
			"user": map[string]string{
				"id":          base64.RawURLEncoding.EncodeToString(userIDHash[:]),
				"name":        op,
				"displayName": op + " (Quartermaster)",
			},
			"pubKeyCredParams": []map[string]any{
				{"type": "public-key", "alg": coseAlgES256},
				{"type": "public-key", "alg": coseAlgEdDSA},
				{"type": "public-key", "alg": coseAlgRS256},
			},
			"timeout":     int(tapWebAuthnChallengeTTL.Milliseconds()),
			"attestation": "none",
			"authenticatorSelection": map[string]any{
				"residentKey":      "preferred",
				"userVerification": webAuthnUserVerification(tapCfg.SelfHostWebAuthnRequireUV),
			},
			"excludeCredentials": webAuthnAllowCredentials(activePasskeys),
		},
	})
}

func (s *tapServer) handleWebAuthnEnrollVerify(w http.ResponseWriter, r *http.Request) {
	self, tapCfg, ok := s.requireSelfHostWebAuthnContext(w, r, true)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "enroll verify requires POST")
		return
	}
	if !s.requireSameOriginPost(w, r, "") {
		return
	}
	var req struct {
		Code        string                     `json:"code"`
		ChallengeID string                     `json:"challenge_id"`
		Attestation webAuthnAttestationPayload `json:"attestation"`
	}
	if err := readWebAuthnJSONBody(w, r, &req); err != nil {
		s.refuseJSON(w, http.StatusBadRequest, "", "invalid enrollment verification payload")
		return
	}
	now := s.now()
	ceremony, err := verifyEnrollCeremonyCode(req.Code, now)
	if err != nil {
		s.refuseJSON(w, http.StatusForbidden, "", err.Error())
		return
	}
	ch, err := s.consumeWebAuthnChallenge(req.ChallengeID, webAuthnPurposeEnroll, "", ceremony.ID, nil, now)
	if err != nil {
		s.refuseJSON(w, http.StatusForbidden, "", err.Error())
		return
	}
	origin, err := s.webAuthnOrigin()
	if err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, "", err.Error())
		return
	}
	rpID, err := s.webAuthnRPID(tapCfg)
	if err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, "", err.Error())
		return
	}
	ad, err := verifyWebAuthnRegistration(req.Attestation, ch.Challenge, rpID, origin, tapCfg.SelfHostWebAuthnRequireUV)
	if err != nil {
		s.refuseJSON(w, http.StatusForbidden, "", err.Error())
		return
	}
	credID := base64.RawURLEncoding.EncodeToString(ad.CredentialID)
	pk := tapPasskey{
		ID:            credID,
		Label:         ceremony.Label,
		Algorithm:     ad.PublicKey.AlgName,
		COSEAlg:       ad.PublicKey.Alg,
		COSEPublicKey: base64.RawURLEncoding.EncodeToString(ad.PublicKey.RawCBOR),
		AAGUID:        hex.EncodeToString(ad.AAGUID[:]),
		SignCount:     ad.SignCount,
		CreatedAt:     now.UTC(),
		EnrolledBy:    ceremony.Operator,
	}
	if err := commitEnrollCeremonyAndPasskey(ceremony.ID, req.Code, pk, now); err != nil {
		status := http.StatusForbidden
		if errors.Is(err, errEnrollDuplicateCred) {
			status = http.StatusConflict
		}
		s.refuseJSON(w, status, "", err.Error())
		return
	}
	s.invalidateInboxCache()
	s.journalWebAuthnEvent("webauthn_enroll", fmt.Sprintf("TAP PASSKEY ENROLLED: %s [%s] (%s) on %s", pk.Label, pk.shortID(), pk.Algorithm, self.Device))
	writeWebAuthnJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"id":        pk.ID,
		"label":     pk.Label,
		"algorithm": pk.Algorithm,
	})
}

func (s *tapServer) renderWebAuthnUnlockPage(w http.ResponseWriter, r *http.Request, device string) {
	nonce := newTapCSPNonce()
	redirectDesk := r.URL.Path == "/" || r.URL.Path == "/inbox" || r.URL.Path == "/inbox/" || r.URL.Path == "/desk/"
	var buf bytes.Buffer
	data := struct {
		CSPNonce     string
		MetaCSP      string
		Device       string
		Operator     string
		RedirectDesk bool
		WebAuthnJS   template.JS
	}{
		CSPNonce:     nonce,
		MetaCSP:      tapConfirmMetaCSP(nonce),
		Device:       device,
		Operator:     s.fullCfg.operatorName(),
		RedirectDesk: redirectDesk,
		WebAuthnJS:   template.JS(tapWebAuthnEmbeddedJS),
	}
	if err := tapWebAuthnUnlockTmpl.Execute(&buf, data); err != nil {
		s.logf("tap: render unlock page: %v", err)
		tapPage(w, http.StatusUnauthorized, "Passkey required", "Unlock Quartermaster Desk with an enrolled passkey.")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", tapFrameAncestorsCSP)
	w.Header().Set("X-Frame-Options", tapXFrameOptions)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", tapReferrerPolicy)
	w.WriteHeader(http.StatusUnauthorized)
	if r.Method == http.MethodGet {
		_, _ = w.Write(buf.Bytes())
	}
}

// tapConfirmMetaCSP returns a strict per-request nonce CSP for confirm,
// unlock, and enrollment HTML pages (no unsafe-inline scripts or styles).
func tapConfirmMetaCSP(nonce string) string {
	return "default-src 'none'; script-src 'nonce-" + nonce + "'; style-src 'nonce-" + nonce +
		"'; connect-src 'self'; img-src 'self' data:; font-src 'none'; object-src 'none'; base-uri 'self'; form-action 'self'"
}

// ---------------------------------------------------------------------------
// Operator CLI: quartermaster tap passkey enroll|list|revoke

func tapPasskeyCmd(cfg Config, pos []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(pos) == 0 {
		return errors.New("usage: quartermaster tap passkey enroll [--label NAME] [--ttl 5m] | list [--all] [--json] | revoke <id-or-prefix>")
	}
	switch pos[0] {
	case "list":
		return tapPasskeyListCmd(pos[1:], stdout)
	case "enroll":
		return tapPasskeyEnrollCmd(cfg, pos[1:], stdin, stdout, stderr)
	case "revoke":
		return tapPasskeyRevokeCmd(cfg, pos[1:], stdin, stdout)
	default:
		return fmt.Errorf("unknown tap passkey command %q (enroll, list, or revoke)", pos[0])
	}
}

func tapPasskeyListCmd(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("tap passkey list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	showAll := fs.Bool("all", false, "include revoked passkeys")
	asJSON := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: quartermaster tap passkey list [--all] [--json]")
	}
	store, err := loadTapPasskeyStore()
	if err != nil {
		return err
	}
	var out []tapPasskey
	for _, pk := range store.Passkeys {
		if *showAll || pk.active() {
			out = append(out, pk)
		}
	}
	if *asJSON {
		if out == nil {
			out = []tapPasskey{}
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}
	if len(out) == 0 {
		fmt.Fprintln(stdout, "No enrolled passkeys.")
		return nil
	}
	for _, pk := range out {
		status := "active"
		if !pk.active() {
			status = "revoked " + pk.RevokedAt.Local().Format("2006-01-02 15:04")
		}
		lastUsed := "never"
		if pk.LastUsedAt != nil {
			lastUsed = pk.LastUsedAt.Local().Format("2006-01-02 15:04")
		}
		fmt.Fprintf(stdout, "%s  %-20s  %-5s  count=%d  created=%s  last_used=%s  [%s]\n",
			pk.ID, pk.Label, pk.Algorithm, pk.SignCount, pk.CreatedAt.Local().Format("2006-01-02 15:04"), lastUsed, status)
	}
	return nil
}

func tapPasskeyEnrollCmd(cfg Config, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if layer2Caller(os.Getenv) {
		return fmt.Errorf("%w: `quartermaster tap passkey enroll` is operator-only", errLayer2Operator)
	}
	fs := flag.NewFlagSet("tap passkey enroll", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	label := fs.String("label", "", "human-friendly passkey label (e.g. Bitwarden, YubiKey)")
	ttl := fs.Duration("ttl", tapEnrollDefaultTTL, "enrollment window duration (max 15m)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: quartermaster tap passkey enroll [--label NAME] [--ttl 5m]")
	}
	if !cfg.Tap.Enabled || !cfg.Tap.TLS || !cfg.Tap.SelfHostWebAuthn {
		return errors.New("passkey enrollment requires [tap] enabled = true, tls = true, and self_host_webauthn = true in config.toml")
	}
	if err := cfg.validateTap(); err != nil {
		return err
	}
	if !tapPasskeyIsTTY(stdin) {
		return errors.New("passkey enrollment requires an interactive operator terminal (TTY); background agents cannot enroll passkeys")
	}
	base, err := tapBaseURL(cfg.Tap)
	if err != nil {
		return err
	}
	domain, err := tapResolveTLSDomain(cfg.Tap)
	if err != nil {
		return err
	}
	rpID := domain
	if rawRP := normalizeTapHostname(cfg.Tap.SelfHostWebAuthnRPID); rawRP != "" {
		if !webAuthnRPIDMatchesHost(rawRP, domain) {
			return fmt.Errorf("tap webauthn: self_host_webauthn_rp_id %q is not a valid domain suffix for %q", rawRP, domain)
		}
		rpID = rawRP
	}
	effTTL := *ttl
	if effTTL <= 0 {
		effTTL = tapEnrollDefaultTTL
	}
	if effTTL > tapEnrollMaxTTL {
		return fmt.Errorf("--ttl %s exceeds maximum %s", effTTL, tapEnrollMaxTTL)
	}
	cleanLabel := sanitizePasskeyLabel(*label)
	if strings.TrimSpace(*label) == "" {
		if host, herr := os.Hostname(); herr == nil && strings.TrimSpace(host) != "" {
			cleanLabel = sanitizePasskeyLabel(host + "-passkey")
		}
	}

	fmt.Fprintf(stdout, "Enroll a self-host WebAuthn passkey for Quartermaster Desk\n")
	fmt.Fprintf(stdout, "  Origin:   %s\n", base)
	fmt.Fprintf(stdout, "  RP ID:    %s\n", rpID)
	fmt.Fprintf(stdout, "  Label:    %s\n", cleanLabel)
	fmt.Fprintf(stdout, "  Window:   %s\n", effTTL)
	fmt.Fprintf(stdout, "\nType 'yes' to open a one-time enrollment window: ")

	reader := bufio.NewReader(stdin)
	line, rerr := reader.ReadString('\n')
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		return rerr
	}
	if !strings.EqualFold(strings.TrimSpace(line), "yes") {
		return errors.New("passkey enrollment cancelled")
	}

	now := time.Now()
	ceremony, rawCode, err := startTapEnrollCeremony(cleanLabel, cfg.operatorName(), effTTL, now)
	if err != nil {
		return err
	}
	defer clearTapEnrollCeremony(ceremony.ID)

	enrollURL := base + "/desk/auth/enroll#code=" + url.QueryEscape(rawCode)
	fmt.Fprintf(stdout, "\nEnrollment window open until %s (keep this terminal open):\n", ceremony.ExpiresAt.Local().Format("15:04:05"))
	fmt.Fprintf(stdout, "  Open on this machine: %s\n", enrollURL)
	fmt.Fprintf(stdout, "  Manual code (if needed): %s\n\n", rawCode)
	fmt.Fprintf(stdout, "Waiting for browser passkey registration (Ctrl-C to cancel)...\n")

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-sigCh:
			fmt.Fprintln(stderr, "\nEnrollment cancelled; window closed.")
			return errors.New("passkey enrollment cancelled")
		case t := <-ticker.C:
			c, err := readEnrollCeremonyUnlocked()
			if err != nil {
				return errors.New("enrollment ceremony was closed or aborted")
			}
			if c.ID != ceremony.ID {
				return errors.New("enrollment ceremony was replaced by another session")
			}
			if c.Completed {
				fmt.Fprintf(stdout, "Passkey enrolled: %q (id=%s, alg=%s)\n", c.Label, c.CredentialID, c.Algorithm)
				return nil
			}
			if t.After(c.ExpiresAt) {
				return errors.New("passkey enrollment window expired")
			}
		}
	}
}

func tapPasskeyRevokeCmd(cfg Config, args []string, stdin io.Reader, stdout io.Writer) error {
	if layer2Caller(os.Getenv) {
		return fmt.Errorf("%w: `quartermaster tap passkey revoke` is operator-only", errLayer2Operator)
	}
	if len(args) == 2 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) != 1 {
		return errors.New("usage: quartermaster tap passkey revoke <id-or-prefix>")
	}
	if !tapPasskeyIsTTY(stdin) {
		return errors.New("passkey revocation requires an interactive operator terminal (TTY)")
	}
	query := strings.TrimSpace(args[0])
	active, _, err := loadActiveTapPasskeys()
	if err != nil {
		return err
	}
	var matched []tapPasskey
	for _, pk := range active {
		if pk.ID == query {
			matched = []tapPasskey{pk}
			break
		}
		if len(query) >= 4 && strings.HasPrefix(pk.ID, query) {
			matched = append(matched, pk)
		}
	}
	if len(matched) == 0 {
		return fmt.Errorf("no active passkey matching %q", query)
	}
	if len(matched) > 1 {
		return fmt.Errorf("prefix %q matches %d active passkeys; supply a longer credential ID", query, len(matched))
	}
	target := matched[0]
	fmt.Fprintf(stdout, "Revoke passkey %q (id=%s, alg=%s)? Active sessions using it will be locked immediately.\nType 'yes' to confirm: ", target.Label, target.ID, target.Algorithm)
	reader := bufio.NewReader(stdin)
	line, rerr := reader.ReadString('\n')
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		return rerr
	}
	if !strings.EqualFold(strings.TrimSpace(line), "yes") {
		return errors.New("passkey revocation cancelled")
	}
	revoked, err := revokeTapPasskey(target.ID, time.Now())
	if err != nil {
		return err
	}
	_ = appendJournal(journalRecord{
		At:     time.Now(),
		Kind:   journalTap,
		Class:  -1,
		Action: "webauthn_revoke",
		Pass:   true,
		Text:   fmt.Sprintf("TAP PASSKEY REVOKED: %s [%s] by %s", revoked.Label, revoked.shortID(), cfg.operatorName()),
	})
	fmt.Fprintf(stdout, "Revoked passkey %q (%s).\n", revoked.Label, revoked.ID)
	return nil
}

// ---------------------------------------------------------------------------
// Unlock & Enroll HTML templates (strict nonce CSP, zero external deps)

var tapWebAuthnUnlockTmpl = template.Must(template.New("webauthn-unlock").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
<meta http-equiv="Content-Security-Policy" content="{{.MetaCSP}}">
<title>Unlock Quartermaster Desk</title>
<style nonce="{{.CSPNonce}}">
*{box-sizing:border-box}
body{font-family:system-ui,-apple-system,sans-serif;margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;padding:20px;background:#f6f8fa;color:#1f2328}
.card{width:100%;max-width:26rem;background:#fff;border:1px solid #d0d7de;border-radius:14px;padding:24px;box-shadow:0 8px 24px rgba(31,35,40,.08)}
h1{font-size:1.3rem;margin:0 0 8px}
p{margin:0 0 14px;color:#59636e;line-height:1.5;font-size:.95rem}
button{width:100%;font-size:1rem;font-weight:700;padding:12px 16px;border-radius:10px;border:none;background:#0969da;color:#fff;cursor:pointer}
button:disabled{opacity:.6;cursor:wait}
.wa-status{margin-top:12px;font-size:.9rem;min-height:1.3em;color:#59636e}
.wa-status.err{color:#cf222e}
.meta{margin-top:16px;font-size:.82rem;color:#6e7781;border-top:1px solid #d8dee4;padding-top:12px}
@media (prefers-color-scheme:dark){
  body{background:#0d1117;color:#e6edf3}
  .card{background:#161b22;border-color:#30363d;box-shadow:0 8px 24px rgba(0,0,0,.4)}
  p,.wa-status,.meta{color:#8b949e}
  .wa-status.err{color:#f85149}
  button{background:#1f6feb}
  .meta{border-color:#30363d}
}
</style>
</head>
<body>
<main class="card">
  <h1>Unlock Quartermaster Desk</h1>
  <p>Sign in with an enrolled passkey to view Desk and chat on <strong>{{.Device}}</strong> as {{.Operator}}. Every approval still requires a fresh passkey tap.</p>
  <button type="button" id="qm-unlock-btn"{{if .RedirectDesk}} data-redirect-desk="1"{{end}}>Unlock with Passkey</button>
  <div id="qm-unlock-status" class="wa-status" role="status" aria-live="polite"></div>
  <div class="meta">Tailnet-only HTTPS · Self-host WebAuthn passkey gate</div>
</main>
<script nonce="{{.CSPNonce}}">{{.WebAuthnJS}}</script>
</body>
</html>`))

var tapWebAuthnEnrollTmpl = template.Must(template.New("webauthn-enroll").Funcs(tapInboxFuncs).Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
<meta http-equiv="Content-Security-Policy" content="{{.MetaCSP}}">
<title>Enroll Passkey — Quartermaster Desk</title>
<style nonce="{{.CSPNonce}}">
*{box-sizing:border-box}
body{font-family:system-ui,-apple-system,sans-serif;margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;padding:20px;background:#f6f8fa;color:#1f2328}
.card{width:100%;max-width:28rem;background:#fff;border:1px solid #d0d7de;border-radius:14px;padding:24px;box-shadow:0 8px 24px rgba(31,35,40,.08)}
h1{font-size:1.3rem;margin:0 0 8px}
p{margin:0 0 12px;color:#59636e;line-height:1.5;font-size:.94rem}
label{display:block;font-weight:600;font-size:.88rem;margin:10px 0 6px}
input[type="text"]{width:100%;font-family:ui-monospace,monospace;font-size:.9rem;padding:10px;border:1px solid #c9d1d9;border-radius:8px;margin-bottom:12px}
button{width:100%;font-size:1rem;font-weight:700;padding:12px 16px;border-radius:10px;border:none;background:#0969da;color:#fff;cursor:pointer}
button:disabled{opacity:.6;cursor:wait}
.wa-status{margin-top:12px;font-size:.9rem;min-height:1.3em;color:#59636e}
.wa-status.err{color:#cf222e}
.hidden{display:none}
.done{margin-top:14px}
.done a{color:#0969da;font-weight:600}
.meta{margin-top:16px;font-size:.82rem;color:#6e7781;border-top:1px solid #d8dee4;padding-top:12px}
@media (prefers-color-scheme:dark){
  body{background:#0d1117;color:#e6edf3}
  .card{background:#161b22;border-color:#30363d}
  p,.wa-status,.meta{color:#8b949e}
  .wa-status.err{color:#f85149}
  input[type="text"]{background:#0d1117;color:#e6edf3;border-color:#30363d}
  button{background:#1f6feb}
  .done a{color:#58a6ff}
  .meta{border-color:#30363d}
}
</style>
</head>
<body>
<main class="card">
  <h1>Enroll Operator Passkey</h1>
  <p>Registering <strong>{{.Label}}</strong> for <strong>{{.Operator}}</strong> on RP <code>{{.RPID}}</code> (ceremony expires {{fmtTime .Expires}}). Only the public key is stored.</p>
  <form id="qm-enroll-form" autocomplete="off">
    <label for="qm-enroll-code">One-time terminal enrollment code</label>
    <input id="qm-enroll-code" type="text" required placeholder="Paste code from terminal">
    <button type="submit" id="qm-enroll-btn">Create &amp; Enroll Passkey</button>
  </form>
  <div id="qm-enroll-status" class="wa-status" role="status" aria-live="polite"></div>
  <div id="qm-enroll-done" class="done hidden"><a href="/desk">Continue to Quartermaster Desk →</a></div>
  <div class="meta">Public credential only · No private key leaves your authenticator</div>
</main>
<script nonce="{{.CSPNonce}}">{{.WebAuthnJS}}</script>
</body>
</html>`))
