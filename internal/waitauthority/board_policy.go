package waitauthority

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

// BoardReportPolicy is the storage owner's verification policy for Board
// command reports (profile board-report/1). It names who may sign a report and
// who may certify an imported occurrence. It carries public material only.
//
// A nil policy, an unreadable or malformed file, or a policy for another
// installation all mean "reporting disabled". There is no default policy.
type BoardReportPolicy struct {
	Profile        string `json:"profile"`
	Scope          string `json:"scope"`
	InstallationID string `json:"installation_id"`
	HistoryLineage string `json:"history_lineage"`
	// Generation is monotonic. Revoking or rotating a channel publishes a
	// higher generation; outstanding challenges bound to an older one fail.
	Generation       uint64                 `json:"generation"`
	Channels         []BoardReportChannel   `json:"channels"`
	ImportCertifiers []BoardImportCertifier `json:"import_certifiers,omitempty"`
}

// BoardReportChannel is one operator signer allowed to report command outcomes.
type BoardReportChannel struct {
	ChannelID   string `json:"channel_id"`
	Principal   string `json:"principal"`
	PublicKey   string `json:"ed25519_public_key"`
	Fingerprint string `json:"fingerprint"`
	NotBefore   string `json:"not_before"`
	NotAfter    string `json:"not_after"`
	Enabled     bool   `json:"enabled"`

	key       ed25519.PublicKey
	notBefore time.Time
	notAfter  time.Time
}

// BoardImportCertifier is a storage-owner key that signs cutover bindings for
// structured waits carried across an import.
type BoardImportCertifier struct {
	CertifierID string `json:"certifier_id"`
	PublicKey   string `json:"ed25519_public_key"`
	Fingerprint string `json:"fingerprint"`

	key ed25519.PublicKey
}

// BoardReportPolicySource supplies the current policy at each use. It must read
// owner-controlled state; a Board or worker must not be able to choose it.
type BoardReportPolicySource interface {
	BoardReportPolicy(ctx context.Context) (*BoardReportPolicy, error)
}

// StaticBoardReportPolicy is a fixed in-process policy (tests only).
type StaticBoardReportPolicy struct{ Policy *BoardReportPolicy }

func (s StaticBoardReportPolicy) BoardReportPolicy(context.Context) (*BoardReportPolicy, error) {
	if s.Policy == nil {
		return nil, errBoardPolicyDisabled
	}
	return s.Policy, nil
}

// BoardReportPolicyFile reads the policy from a file on every use, so a
// revocation written by the storage owner takes effect for the next request.
type BoardReportPolicyFile string

const maxBoardPolicyBytes = 64 << 10

var errBoardPolicyDisabled = errors.New("board report policy is not configured")

func (p BoardReportPolicyFile) BoardReportPolicy(context.Context) (*BoardReportPolicy, error) {
	path := string(p)
	if path == "" {
		return nil, errBoardPolicyDisabled
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("board report policy %s is not a regular file", path)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("board report policy %s is writable by group or others", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxBoardPolicyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxBoardPolicyBytes {
		return nil, fmt.Errorf("board report policy %s is too large", path)
	}
	return ParseBoardReportPolicy(raw)
}

// ParseBoardReportPolicy strictly parses and validates a policy document.
// Duplicate or unknown members, a fingerprint that does not match its key, a
// key used twice, or an unusable validity window are all errors.
func ParseBoardReportPolicy(raw []byte) (*BoardReportPolicy, error) {
	if _, err := StrictParseJSON(raw); err != nil {
		return nil, fmt.Errorf("board report policy: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var p BoardReportPolicy
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("board report policy: %w", err)
	}
	if err := p.validate(); err != nil {
		return nil, fmt.Errorf("board report policy: %w", err)
	}
	return &p, nil
}

func decodeBoardKey(b64, fingerprint string) (ed25519.PublicKey, error) {
	raw, err := base64.StdEncoding.Strict().DecodeString(b64)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil, errors.New("ed25519_public_key must be 32 bytes of standard base64")
	}
	if SHA256Digest(raw) != fingerprint {
		return nil, errors.New("fingerprint does not match ed25519_public_key")
	}
	return ed25519.PublicKey(raw), nil
}

func (p *BoardReportPolicy) validate() error {
	if p.Profile != BoardReportProfile || p.Scope != string(ScopeHumanCommandReport) {
		return fmt.Errorf("profile must be %q and scope %q", BoardReportProfile, ScopeHumanCommandReport)
	}
	if !ValidateIdentifier(p.InstallationID) || !ValidateIdentifier(p.HistoryLineage) {
		return errors.New("installation_id and history_lineage are required")
	}
	if p.Generation < 1 || p.Generation > uint64(MaxSafeJSONInt) {
		return errors.New("generation must be a positive safe integer")
	}
	if len(p.Channels) == 0 {
		return errors.New("at least one channel is required")
	}
	keys := map[string]bool{}
	ids := map[string]bool{}
	for i := range p.Channels {
		c := &p.Channels[i]
		if !ValidateIdentifier(c.ChannelID) || !ValidateIdentifier(c.Principal) {
			return fmt.Errorf("channel %d: channel_id and principal are required identifiers", i)
		}
		if ids[c.ChannelID] {
			return fmt.Errorf("duplicate channel %s", c.ChannelID)
		}
		ids[c.ChannelID] = true
		key, err := decodeBoardKey(c.PublicKey, c.Fingerprint)
		if err != nil {
			return fmt.Errorf("channel %s: %w", c.ChannelID, err)
		}
		if keys[c.Fingerprint] {
			return fmt.Errorf("channel %s reuses a key", c.ChannelID)
		}
		keys[c.Fingerprint] = true
		c.key = key
		if c.notBefore, err = ParseRFC3339UTC(c.NotBefore); err != nil {
			return fmt.Errorf("channel %s not_before: %w", c.ChannelID, err)
		}
		if c.notAfter, err = ParseRFC3339UTC(c.NotAfter); err != nil {
			return fmt.Errorf("channel %s not_after: %w", c.ChannelID, err)
		}
		if !c.notBefore.Before(c.notAfter) {
			return fmt.Errorf("channel %s has an empty validity window", c.ChannelID)
		}
	}
	for i := range p.ImportCertifiers {
		c := &p.ImportCertifiers[i]
		if !ValidateIdentifier(c.CertifierID) || ids[c.CertifierID] {
			return fmt.Errorf("import certifier %d: certifier_id is missing or duplicated", i)
		}
		ids[c.CertifierID] = true
		key, err := decodeBoardKey(c.PublicKey, c.Fingerprint)
		if err != nil {
			return fmt.Errorf("import certifier %s: %w", c.CertifierID, err)
		}
		// A report key never certifies imports, and the reverse.
		if keys[c.Fingerprint] {
			return fmt.Errorf("import certifier %s reuses a key", c.CertifierID)
		}
		keys[c.Fingerprint] = true
		c.key = key
	}
	return nil
}

// channel returns the enabled channel valid at now.
func (p *BoardReportPolicy) channel(id string, now time.Time) (*BoardReportChannel, bool) {
	for i := range p.Channels {
		c := &p.Channels[i]
		if c.ChannelID == id {
			if !c.Enabled || c.key == nil || now.Before(c.notBefore) || !now.Before(c.notAfter) {
				return nil, false
			}
			return c, true
		}
	}
	return nil, false
}

func (p *BoardReportPolicy) certifier(id string) (*BoardImportCertifier, bool) {
	for i := range p.ImportCertifiers {
		if c := &p.ImportCertifiers[i]; c.CertifierID == id && c.key != nil {
			return c, true
		}
	}
	return nil, false
}
