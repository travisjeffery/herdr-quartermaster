package waitauthority

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	generic403WireSHA256 = "92a8e0f1d7d9bc6854a3335c066b5d980ffe19d13d2e441ccb27b7fc64f049ef"
	g8cBlock2WireSHA256  = "7c56690088df9e3a6a0ece9616fcb78e7a5bc11fb9bda3077bfc3aacbf4f2b7c"
	g8dBlock2WireSHA256  = "43ea632807da95719a1674225ffccc782c549bd4fe15630d088e68840f17a53f"

	testInstallID = "inst-auth-0000000000000001"
	testBeadID    = "work-0142"
	testHeadSHA   = "4f5e6d7c8b9a0123456789abcdef0123456789ab"
)

type deterministicKeySet struct {
	choicePub  ed25519.PublicKey
	choicePriv ed25519.PrivateKey
	cmdPub     ed25519.PublicKey
	cmdPriv    ed25519.PrivateKey
	evalPub    ed25519.PublicKey
	evalPriv   ed25519.PrivateKey
}

func newDeterministicKeySet() deterministicKeySet {
	mk := func(label string) (ed25519.PublicKey, ed25519.PrivateKey) {
		seed := sha256.Sum256([]byte("waitauthority-test-key:" + label))
		priv := ed25519.NewKeyFromSeed(seed[:])
		return priv.Public().(ed25519.PublicKey), priv
	}
	cPub, cPriv := mk("op-signer-key-1")
	rPub, rPriv := mk("op-cmd-signer-key-1")
	ePub, ePriv := mk("op-eval-signer-key-1")
	return deterministicKeySet{
		choicePub: cPub, choicePriv: cPriv,
		cmdPub: rPub, cmdPriv: rPriv,
		evalPub: ePub, evalPriv: ePriv,
	}
}

func newMechanismACustody(ks deterministicKeySet) CustodyConfig {
	return CustodyConfig{
		MechanismAConfigured: true,
		MechanismAKeys: map[string]PinnedOperatorKey{
			"op-signer-key-1": {
				OperatorChannelID:    "op-signer-key-1",
				Scope:                ScopeHumanChoice,
				Algorithm:            "ed25519",
				PublicKey:            ks.choicePub,
				KeyFingerprintSHA256: "sha256:f42d300ccde16b630c02097c34a50b9e0b7930f754645ce00506dc5a808a8482",
				OperatorName:         "operator",
			},
			"op-cmd-signer-key-1": {
				OperatorChannelID:    "op-cmd-signer-key-1",
				Scope:                ScopeHumanCommandReport,
				Algorithm:            "ed25519",
				PublicKey:            ks.cmdPub,
				KeyFingerprintSHA256: "sha256:b41204734715196917bb119a806b910ff5f36d80a4478468f4f23230a68094b9",
				OperatorName:         "operator",
			},
			"op-eval-signer-key-1": {
				OperatorChannelID:    "op-eval-signer-key-1",
				Scope:                ScopeHumanEval,
				Algorithm:            "ed25519",
				PublicKey:            ks.evalPub,
				KeyFingerprintSHA256: "sha256:fe67bf64bf0d355af861401745aa99352c395998e381cfcb53a28f41936477c6",
				OperatorName:         "operator",
			},
		},
	}
}

func newB1OnlyCustody() CustodyConfig {
	return CustodyConfig{
		MechanismAConfigured:  false,
		MechanismB1Configured: true,
		ConfiguredOperatorUID: 1000,
		WorkerUIDs:            []uint32{2001, 2002},
		B1Sockets: map[CapabilityScope]B1SocketConfig{
			ScopeHumanChoice: {
				OperatorChannelID: "op-socket-choice-uid-1000",
				Scope:             ScopeHumanChoice,
				SocketPath:        "/run/waitauthority/op-choice.sock",
				Mode:              0o600,
				OperatorName:      "operator",
			},
			ScopeHumanCommandReport: {
				OperatorChannelID: "op-socket-cmd-uid-1000",
				Scope:             ScopeHumanCommandReport,
				SocketPath:        "/run/waitauthority/op-cmd.sock",
				Mode:              0o600,
				OperatorName:      "operator",
			},
			ScopeHumanEval: {
				OperatorChannelID: "op-socket-eval-uid-1000",
				Scope:             ScopeHumanEval,
				SocketPath:        "/run/waitauthority/op-eval.sock",
				Mode:              0o600,
				OperatorName:      "operator",
			},
		},
	}
}

func newDualAB1Custody(ks deterministicKeySet) CustodyConfig {
	cfg := newMechanismACustody(ks)
	b1 := newB1OnlyCustody()
	cfg.MechanismB1Configured = true
	cfg.ConfiguredOperatorUID = b1.ConfiguredOperatorUID
	cfg.WorkerUIDs = b1.WorkerUIDs
	cfg.B1Sockets = b1.B1Sockets
	return cfg
}

func newTestEngine(t *testing.T, custody CustodyConfig, now time.Time) (*Engine, *MemoryStore, *InMemoryWitness, *FixedClock, *atomic.Int64) {
	t.Helper()
	return newTestEngineWithBeads(t, custody, now)
}

func defaultTaskBead(beadID string, status BeadStatus) *BeadRecord {
	return &BeadRecord{
		BeadID:               beadID,
		Kind:                 BeadKindTask,
		Incarnation:          1,
		Status:               status,
		CriteriaRev:          1,
		CriteriaDigest:       "sha256:bca679b4e902049d4d5fdcf6b722e7326a9241cae365dbf7ba2c5be404595b2a",
		DeliverableDigest:    "sha256:e021f3a85dc4d703a35b2fcbc08ab30023ebe10ca11262bccd663f31d0e3e63d",
		EvidenceBundleDigest: "sha256:b9caae967a5c6eb8ee1df0a695204f3686b15950dc6da4bb4314f441e375d25e",
		VerifierContextHash:  "sha256:ec43f8c5c199024004fe5bd6c456653d76171b8d13f9a6178b062159c26565c1",
		MaxVerifierRounds:    2,
	}
}

func newTestEngineWithBeads(t *testing.T, custody CustodyConfig, now time.Time, beads ...*BeadRecord) (*Engine, *MemoryStore, *InMemoryWitness, *FixedClock, *atomic.Int64) {
	t.Helper()
	snap := NewStateSnapshot(InstallationMeta{
		InstallationID: testInstallID,
		HistoryLineage: testInstallID,
		Mode:           AuthorityGradeAuthoritativeV2,
		MinVersion:     ProtocolVersion,
		Epoch:          1,
		FenceTerm:      1,
		Barrier:        BarrierActive,
	})
	for _, b := range beads {
		snap.Beads[b.BeadID] = b
	}
	store := NewMemoryStore(snap)
	witness, err := NewInMemoryWitness(snap)
	if err != nil {
		t.Fatalf("NewInMemoryWitness: %v", err)
	}
	clock := NewFixedClock(now)
	var verifyCalls atomic.Int64
	eng, err := NewEngine(EngineConfig{
		Custody:     custody,
		VerifyCalls: &verifyCalls,
	}, store, witness, clock)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return eng, store, witness, clock, &verifyCalls
}

func mustParseTime(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := ParseRFC3339UTC(s)
	if err != nil {
		t.Fatalf("ParseRFC3339UTC(%q): %v", s, err)
	}
	return ts
}

func strPtr(s string) *string { return &s }
func i64Ptr(n int64) *int64   { return &n }

func wireSHA256Hex(t *testing.T, v any) (string, []byte) {
	t.Helper()
	b, err := MarshalWirePretty(v)
	if err != nil {
		t.Fatalf("MarshalWirePretty: %v", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), b
}

func assertGenericSanitized403(t *testing.T, perr *ProtocolError) {
	t.Helper()
	if perr == nil {
		t.Fatalf("expected generic sanitized 403 error, got nil")
	}
	if perr.Code != CodeNotAuthorized || perr.HTTPStatus() != http.StatusForbidden || perr.ExitCode() != 14 {
		t.Fatalf("unexpected error metadata: code=%s http=%d exit=%d", perr.Code, perr.HTTPStatus(), perr.ExitCode())
	}
	digest, raw := wireSHA256Hex(t, perr.Envelope())
	if len(raw) != 118 {
		t.Fatalf("expected 118-byte generic 403 wire envelope, got %d bytes:\n%s", len(raw), string(raw))
	}
	if digest != generic403WireSHA256 {
		t.Fatalf("generic 403 SHA-256 mismatch:\n got: %s\nwant: %s\nbody:\n%s", digest, generic403WireSHA256, string(raw))
	}
}

func parseErrorWireMap(t *testing.T, perr *ProtocolError) map[string]any {
	t.Helper()
	if perr == nil {
		t.Fatalf("expected non-nil ProtocolError")
	}
	raw, err := MarshalWirePretty(perr.Envelope())
	if err != nil {
		t.Fatalf("MarshalWirePretty: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("json.Unmarshal: %v\n%s", err, string(raw))
	}
	return m
}

func errorDetailsMap(t *testing.T, perr *ProtocolError) map[string]any {
	t.Helper()
	env := parseErrorWireMap(t, perr)
	errObj, ok := env["error"].(map[string]any)
	if !ok {
		t.Fatalf("missing error object in %v", env)
	}
	det, ok := errObj["details"].(map[string]any)
	if !ok {
		t.Fatalf("missing details object in %v", errObj)
	}
	return det
}

// Reference structured decision_terms_v1 manifests from §7.5 goldens.
const (
	manifestG8g1Pretty = `{
  "schema_version": 1,
  "manifest_kind": "decision_terms_v1",
  "installation_id": "inst-auth-0000000000000001",
  "history_lineage": "inst-auth-0000000000000001",
  "bead_id": "work-0142",
  "bead_incarnation": 1,
  "supersedes_decision_id": "dec-8e9f0a1b2c3d",
  "supersedes_rev": 1,
  "successor_decision_id": "dec-8e9f0a1b2c3d",
  "successor_rev": 2,
  "question_kind": "execution_approval",
  "text": "Re-confirm merge <main> & branch/sha:\u2028select option 1 or 2\u2029after rebase.",
  "allowed_text_mode": "comment_only",
  "order_is_priority": false,
  "options": [
    {
      "option_id": "opt-1",
      "ordinal": 1,
      "label": "Merge rebased head",
      "description": "Squash-merge head 4f5e6d7c8b9a0123456789abcdef0123456789ab into main/release.",
      "action_kind": "merge",
      "action_class": 5,
      "effect_slot_ids": [
        "slot-merge-1"
      ]
    },
    {
      "option_id": "opt-2",
      "ordinal": 2,
      "label": "Hold merge",
      "description": "Keep PR open without merging.",
      "action_kind": "hold",
      "action_class": 2,
      "effect_slot_ids": []
    }
  ],
  "recommendation": {
    "option_id": "opt-1",
    "rationale": "CI green on rebased head <4f5e6d7c> & zero new holds."
  },
  "reasons": [
    "Rebased PR head changed from old SHA to 4f5e6d7c8b9a0123456789abcdef0123456789ab."
  ],
  "actor_binding": {
    "owner_actor": "coordinator",
    "channel_scope": "operator_only",
    "recipient_id": "operator"
  },
  "target_binding": {
    "target_kind": "run",
    "target_ref": "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
    "target_attempt": 1,
    "target_head_sha": "4f5e6d7c8b9a0123456789abcdef0123456789ab",
    "effect_manifest_digest": "sha256:19ae026d73b214f30db10d757f8e451bd72cdee94f48617808335f00792a70f9",
    "checked_preview_digest": "sha256:f587d5bb1366d4c3589e1c800e0fcd3cc5ffd746e39a17ca1b568873b6a3783f"
  },
  "class_and_counts": {
    "stated_class": 5,
    "computed_floor_class": 5,
    "option_count": 2,
    "effect_slot_count": 1
  },
  "deadlines": {
    "answer_by": "2026-12-06T12:00:00Z",
    "use_ttl_seconds": 3600,
    "absolute_use_until_cap": "2026-12-06T13:00:00Z"
  },
  "policy": {
    "policy_digest": "sha256:71bd328279025332e7a321f6041b2a6b288f2dde9c9a40d0fb42ed0b48fa54cf",
    "autonomy_level_ceiling": 5,
    "human_only": true,
    "critical": false
  },
  "obligation_bindings": []
}`

	manifestG8g2MutatedPretty = `{
  "schema_version": 1,
  "manifest_kind": "decision_terms_v1",
  "installation_id": "inst-auth-0000000000000001",
  "history_lineage": "inst-auth-0000000000000001",
  "bead_id": "work-0142",
  "bead_incarnation": 1,
  "supersedes_decision_id": "dec-8e9f0a1b2c3d",
  "supersedes_rev": 1,
  "successor_decision_id": "dec-8e9f0a1b2c3d",
  "successor_rev": 2,
  "question_kind": "execution_approval",
  "text": "Re-confirm merge <main> & branch/sha:\u2028select option 1 or 2\u2029after rebase.",
  "allowed_text_mode": "comment_only",
  "order_is_priority": false,
  "options": [
    {
      "option_id": "opt-1",
      "ordinal": 1,
      "label": "Merge rebased head",
      "description": "Squash-merge head 4f5e6d7c8b9a0123456789abcdef0123456789ab into main/release (extended TTL).",
      "action_kind": "merge",
      "action_class": 6,
      "effect_slot_ids": [
        "slot-merge-1"
      ]
    },
    {
      "option_id": "opt-2",
      "ordinal": 2,
      "label": "Hold merge",
      "description": "Keep PR open without merging.",
      "action_kind": "hold",
      "action_class": 2,
      "effect_slot_ids": []
    }
  ],
  "recommendation": {
    "option_id": "opt-1",
    "rationale": "CI green on rebased head <4f5e6d7c> & zero new holds."
  },
  "reasons": [
    "Rebased PR head changed from old SHA to 4f5e6d7c8b9a0123456789abcdef0123456789ab."
  ],
  "actor_binding": {
    "owner_actor": "coordinator",
    "channel_scope": "operator_only",
    "recipient_id": "operator"
  },
  "target_binding": {
    "target_kind": "run",
    "target_ref": "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
    "target_attempt": 1,
    "target_head_sha": "4f5e6d7c8b9a0123456789abcdef0123456789ab",
    "effect_manifest_digest": "sha256:19ae026d73b214f30db10d757f8e451bd72cdee94f48617808335f00792a70f9",
    "checked_preview_digest": "sha256:f587d5bb1366d4c3589e1c800e0fcd3cc5ffd746e39a17ca1b568873b6a3783f"
  },
  "class_and_counts": {
    "stated_class": 6,
    "computed_floor_class": 6,
    "option_count": 2,
    "effect_slot_count": 1
  },
  "deadlines": {
    "answer_by": "2026-12-06T12:00:00Z",
    "use_ttl_seconds": 7200,
    "absolute_use_until_cap": "2026-12-06T13:00:00Z"
  },
  "policy": {
    "policy_digest": "sha256:71bd328279025332e7a321f6041b2a6b288f2dde9c9a40d0fb42ed0b48fa54cf",
    "autonomy_level_ceiling": 5,
    "human_only": true,
    "critical": false
  },
  "obligation_bindings": []
}`

	manifestG8g3AbsoluteOnlyPretty = `{
  "schema_version": 1,
  "manifest_kind": "decision_terms_v1",
  "installation_id": "inst-auth-0000000000000001",
  "history_lineage": "inst-auth-0000000000000001",
  "bead_id": "work-0142",
  "bead_incarnation": 1,
  "supersedes_decision_id": "dec-9f0a1b2c3d4e",
  "supersedes_rev": 1,
  "successor_decision_id": "dec-9f0a1b2c3d4e",
  "successor_rev": 2,
  "question_kind": "execution_approval",
  "text": "Re-confirm merge <main> & branch/sha:\u2028select option 1 or 2\u2029after rebase.",
  "allowed_text_mode": "comment_only",
  "order_is_priority": false,
  "options": [
    {
      "option_id": "opt-1",
      "ordinal": 1,
      "label": "Merge rebased head",
      "description": "Squash-merge head 4f5e6d7c8b9a0123456789abcdef0123456789ab into main/release.",
      "action_kind": "merge",
      "action_class": 5,
      "effect_slot_ids": [
        "slot-merge-1"
      ]
    },
    {
      "option_id": "opt-2",
      "ordinal": 2,
      "label": "Hold merge",
      "description": "Keep PR open without merging.",
      "action_kind": "hold",
      "action_class": 2,
      "effect_slot_ids": []
    }
  ],
  "recommendation": {
    "option_id": "opt-1",
    "rationale": "CI green on rebased head <4f5e6d7c> & zero new holds."
  },
  "reasons": [
    "Rebased PR head changed from old SHA to 4f5e6d7c8b9a0123456789abcdef0123456789ab."
  ],
  "actor_binding": {
    "owner_actor": "coordinator",
    "channel_scope": "operator_only",
    "recipient_id": "operator"
  },
  "target_binding": {
    "target_kind": "run",
    "target_ref": "run-a-4c9d5e0f6a1b7c2d8e3f9a0b5c6d7e8f",
    "target_attempt": 1,
    "target_head_sha": "4f5e6d7c8b9a0123456789abcdef0123456789ab",
    "effect_manifest_digest": "sha256:19ae026d73b214f30db10d757f8e451bd72cdee94f48617808335f00792a70f9",
    "checked_preview_digest": "sha256:f587d5bb1366d4c3589e1c800e0fcd3cc5ffd746e39a17ca1b568873b6a3783f"
  },
  "class_and_counts": {
    "stated_class": 5,
    "computed_floor_class": 5,
    "option_count": 2,
    "effect_slot_count": 1
  },
  "deadlines": {
    "answer_by": "2026-12-06T12:00:00Z",
    "use_ttl_seconds": null,
    "absolute_use_until_cap": "2026-12-06T13:00:00Z"
  },
  "policy": {
    "policy_digest": "sha256:71bd328279025332e7a321f6041b2a6b288f2dde9c9a40d0fb42ed0b48fa54cf",
    "autonomy_level_ceiling": 5,
    "human_only": true,
    "critical": false
  },
  "obligation_bindings": []
}`

	manifestG8g4MissingDeadlinePretty = `{
  "schema_version": 1,
  "manifest_kind": "decision_terms_v1",
  "installation_id": "inst-auth-0000000000000001",
  "history_lineage": "inst-auth-0000000000000001",
  "bead_id": "work-0142",
  "bead_incarnation": 1,
  "supersedes_decision_id": "dec-9f0a1b2c3d4e",
  "supersedes_rev": 1,
  "successor_decision_id": "dec-9f0a1b2c3d4e",
  "successor_rev": 2,
  "question_kind": "execution_approval",
  "text": "Re-confirm merge <main> & branch/sha:\u2028select option 1 or 2\u2029after rebase.",
  "allowed_text_mode": "comment_only",
  "order_is_priority": false,
  "options": [
    {
      "option_id": "opt-1",
      "ordinal": 1,
      "label": "Merge rebased head",
      "description": "Squash-merge head 4f5e6d7c8b9a0123456789abcdef0123456789ab into main/release.",
      "action_kind": "merge",
      "action_class": 5,
      "effect_slot_ids": [
        "slot-merge-1"
      ]
    },
    {
      "option_id": "opt-2",
      "ordinal": 2,
      "label": "Hold merge",
      "description": "Keep PR open without merging.",
      "action_kind": "hold",
      "action_class": 2,
      "effect_slot_ids": []
    }
  ],
  "recommendation": {
    "option_id": "opt-1",
    "rationale": "CI green on rebased head <4f5e6d7c> & zero new holds."
  },
  "reasons": [
    "Rebased PR head changed from old SHA to 4f5e6d7c8b9a0123456789abcdef0123456789ab."
  ],
  "actor_binding": {
    "owner_actor": "coordinator",
    "channel_scope": "operator_only",
    "recipient_id": "operator"
  },
  "target_binding": {
    "target_kind": "run",
    "target_ref": "run-a-4c9d5e0f6a1b7c2d8e3f9a0b5c6d7e8f",
    "target_attempt": 1,
    "target_head_sha": "4f5e6d7c8b9a0123456789abcdef0123456789ab",
    "effect_manifest_digest": "sha256:19ae026d73b214f30db10d757f8e451bd72cdee94f48617808335f00792a70f9",
    "checked_preview_digest": "sha256:f587d5bb1366d4c3589e1c800e0fcd3cc5ffd746e39a17ca1b568873b6a3783f"
  },
  "class_and_counts": {
    "stated_class": 5,
    "computed_floor_class": 5,
    "option_count": 2,
    "effect_slot_count": 1
  },
  "deadlines": {
    "answer_by": "2026-12-06T12:00:00Z",
    "use_ttl_seconds": null,
    "absolute_use_until_cap": null
  },
  "policy": {
    "policy_digest": "sha256:71bd328279025332e7a321f6041b2a6b288f2dde9c9a40d0fb42ed0b48fa54cf",
    "autonomy_level_ceiling": 5,
    "human_only": true,
    "critical": false
  },
  "obligation_bindings": []
}`

	manifestG8g5CapWinsPretty = `{
  "schema_version": 1,
  "manifest_kind": "decision_terms_v1",
  "installation_id": "inst-auth-0000000000000001",
  "history_lineage": "inst-auth-0000000000000001",
  "bead_id": "work-0142",
  "bead_incarnation": 1,
  "supersedes_decision_id": "dec-a01b2c3d4e5f",
  "supersedes_rev": 1,
  "successor_decision_id": "dec-a01b2c3d4e5f",
  "successor_rev": 2,
  "question_kind": "execution_approval",
  "text": "Re-confirm merge <main> & branch/sha:\u2028select option 1 or 2\u2029after rebase.",
  "allowed_text_mode": "comment_only",
  "order_is_priority": false,
  "options": [
    {
      "option_id": "opt-1",
      "ordinal": 1,
      "label": "Merge rebased head",
      "description": "Squash-merge head 4f5e6d7c8b9a0123456789abcdef0123456789ab into main/release.",
      "action_kind": "merge",
      "action_class": 5,
      "effect_slot_ids": [
        "slot-merge-1"
      ]
    },
    {
      "option_id": "opt-2",
      "ordinal": 2,
      "label": "Hold merge",
      "description": "Keep PR open without merging.",
      "action_kind": "hold",
      "action_class": 2,
      "effect_slot_ids": []
    }
  ],
  "recommendation": {
    "option_id": "opt-1",
    "rationale": "CI green on rebased head <4f5e6d7c> & zero new holds."
  },
  "reasons": [
    "Rebased PR head changed from old SHA to 4f5e6d7c8b9a0123456789abcdef0123456789ab."
  ],
  "actor_binding": {
    "owner_actor": "coordinator",
    "channel_scope": "operator_only",
    "recipient_id": "operator"
  },
  "target_binding": {
    "target_kind": "run",
    "target_ref": "run-a-5d0e6f1a2b3c8d4e9f0a1b2c6d7e8f9a",
    "target_attempt": 1,
    "target_head_sha": "4f5e6d7c8b9a0123456789abcdef0123456789ab",
    "effect_manifest_digest": "sha256:19ae026d73b214f30db10d757f8e451bd72cdee94f48617808335f00792a70f9",
    "checked_preview_digest": "sha256:f587d5bb1366d4c3589e1c800e0fcd3cc5ffd746e39a17ca1b568873b6a3783f"
  },
  "class_and_counts": {
    "stated_class": 5,
    "computed_floor_class": 5,
    "option_count": 2,
    "effect_slot_count": 1
  },
  "deadlines": {
    "answer_by": "2026-12-06T12:00:00Z",
    "use_ttl_seconds": 3600,
    "absolute_use_until_cap": "2026-12-06T12:10:00Z"
  },
  "policy": {
    "policy_digest": "sha256:71bd328279025332e7a321f6041b2a6b288f2dde9c9a40d0fb42ed0b48fa54cf",
    "autonomy_level_ceiling": 5,
    "human_only": true,
    "critical": false
  },
  "obligation_bindings": []
}`
)

func stockGoBadEncodeManifest(t *testing.T, prettyJSON string) []byte {
	t.Helper()
	val, err := StrictParseJSON([]byte(prettyJSON))
	if err != nil {
		t.Fatalf("StrictParseJSON: %v", err)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(val); err != nil {
		t.Fatalf("stock json encode: %v", err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

func TestErrorCatalogParityAndSanitized403Digest(t *testing.T) {
	if len(ErrorCatalog) != 27 {
		t.Fatalf("expected unified 27-code error catalog, got %d", len(ErrorCatalog))
	}
	// Spot-check key statuses and exit codes across catalog classes.
	want := map[Code][2]int{
		CodeInvalidRequest:       {400, ExitInvalid},
		CodeCursorInvalid:        {400, ExitInvalid},
		CodeNotAuthorized:        {403, ExitNotPermitted},
		CodeNotFound:             {404, ExitNotFound},
		CodeKeyConflict:          {409, ExitConflict},
		CodeAlreadyAnswered:      {409, ExitConflict},
		CodeAlreadyAdmitted:      {409, ExitConflict},
		CodePendingObligation:    {409, ExitConflict},
		CodeNonceSpent:           {409, ExitConflict},
		CodeCloseUnproven:        {409, ExitConflict},
		CodeEffectIndeterminate:  {409, ExitConflict},
		CodeDecisionExpired:      {410, ExitGone},
		CodeNonceExpired:         {410, ExitGone},
		CodeCursorExpired:        {410, ExitGone},
		CodeUnavailable:          {503, ExitUnavailable},
		CodeUnsupportedAuthority: {503, ExitUnavailable},
	}
	for code, pair := range want {
		spec, ok := ErrorCatalog[code]
		if !ok {
			t.Fatalf("missing catalog entry for %s", code)
		}
		if spec.HTTP != pair[0] || spec.Exit != pair[1] {
			t.Fatalf("catalog %s: got http=%d exit=%d, want http=%d exit=%d", code, spec.HTTP, spec.Exit, pair[0], pair[1])
		}
	}
	assertGenericSanitized403(t, GenericNotAuthorizedError("private_reason_must_never_leak"))
}

func TestSignedVectorsAllSixExactBytesAndDigests(t *testing.T) {
	ks := newDeterministicKeySet()

	// 1. G8d human_choice option_with_comment (791 B, sha256:580af53e...)
	comment := "proceed only while head stays clean"
	commentDigest := SHA256Digest([]byte(FormNormalizeCRLF(comment)))
	if commentDigest != "sha256:5e09834e057aef8475da9db30fb160da0694dacae3c02b28e0569138200c1e6d" {
		t.Fatalf("G8d comment_digest mismatch: %s", commentDigest)
	}
	tamperedDigest := SHA256Digest([]byte(FormNormalizeCRLF("proceed even if head changed")))
	if tamperedDigest != "sha256:a1bfd26666f88bcad77b258322fcc0bf6411589e3f9ed8b45a11f5dd22cb1ab3" {
		t.Fatalf("G8e tampered comment_digest mismatch: %s", tamperedDigest)
	}
	g8dInput := HumanChoiceSigningInput{
		AuthDigest:           "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
		BeadID:               testBeadID,
		BeadIncarnation:      1,
		ChallengeID:          "chg-445566778899",
		ChoiceTag:            "option_with_comment",
		CommentDigest:        strPtr(commentDigest),
		CommentPresent:       true,
		ConfirmNonce:         "nonce-v9-universe-b-choice-01",
		DecisionID:           "dec-7a8b9c0d1e2f",
		Disposition:          "answer",
		ExpiresAt:            "2026-12-06T10:05:00Z",
		HistoryLineage:       testInstallID,
		InstallationID:       testInstallID,
		IssuedAt:             "2026-12-06T10:00:00Z",
		OperatorChannelID:    "op-signer-key-1",
		OptionIDOrTextDigest: strPtr("opt-1"),
		ReasonDigest:         nil,
		Rev:                  1,
		SuccessorTermsDigest: nil,
		TargetRef:            "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d",
	}
	g8dPreimage, perr := g8dInput.ValidateAndBuildPreimage()
	if perr != nil {
		t.Fatalf("HumanChoiceSigningInput(G8d): %v", perr)
	}
	g8dDigest := SHA256Digest(g8dPreimage)
	if len(g8dPreimage) != 791 || g8dDigest != "sha256:580af53e5330d2754ebec63cfbffb7392bb3906e2902775642a82a22f1ba4f5b" {
		t.Fatalf("G8d preimage mismatch: len=%d digest=%s\n%s", len(g8dPreimage), g8dDigest, string(g8dPreimage))
	}
	sigG8d := ed25519.Sign(ks.choicePriv, g8dPreimage)
	if !VerifyEd25519(ks.choicePub, g8dPreimage, sigG8d, nil) {
		t.Fatalf("G8d Ed25519 verify failed")
	}

	// 2. G6(c) human_eval (788 B, sha256:c705afca...)
	priorDigest, priorNorm, perr := ComputePriorFailuresAcknowledgedDigest([]string{"vrd-1100aa"})
	if perr != nil {
		t.Fatalf("ComputePriorFailuresAcknowledgedDigest: %v", perr)
	}
	if len(priorNorm) != 1 || priorNorm[0] != "vrd-1100aa" || priorDigest != "sha256:89b8b4c45c0ee52f3a3d39fef485fa11f9cd7972651b60a956859bad16ac5e9a" {
		t.Fatalf("G6(c) prior_failures_acknowledged_digest mismatch: %s", priorDigest)
	}
	g6cPreimage, perr := (HumanEvalSigningInput{
		BeadID:                          testBeadID,
		BeadIncarnation:                 1,
		CriteriaDigest:                  "sha256:bca679b4e902049d4d5fdcf6b722e7326a9241cae365dbf7ba2c5be404595b2a",
		CriteriaRev:                     1,
		EvalChallengeID:                 "chg-778899aabbcc",
		EvalNonce:                       "eval-nonce-v10-universe-v-01",
		EvaluatedDeliverableDigest:      "sha256:e021f3a85dc4d703a35b2fcbc08ab30023ebe10ca11262bccd663f31d0e3e63d",
		EvaluatedEvidenceBundleDigest:   "sha256:b9caae967a5c6eb8ee1df0a695204f3686b15950dc6da4bb4314f441e375d25e",
		ExpiresAt:                       "2026-12-06T02:37:00Z",
		HistoryLineage:                  testInstallID,
		InstallationID:                  testInstallID,
		IssuedAt:                        "2026-12-06T02:32:00Z",
		OperatorChannelID:               "op-eval-signer-key-1",
		PriorFailuresAcknowledgedDigest: priorDigest,
	}).ValidateAndBuildPreimage()
	if perr != nil {
		t.Fatalf("HumanEvalSigningInput(G6c): %v", perr)
	}
	g6cDigest := SHA256Digest(g6cPreimage)
	if len(g6cPreimage) != 788 || g6cDigest != "sha256:c705afcabd5607166c7894ca8e077f3eeac5ac5344e291a381b469ff254dfdcc" {
		t.Fatalf("G6(c) preimage mismatch: len=%d digest=%s\n%s", len(g6cPreimage), g6cDigest, string(g6cPreimage))
	}
	sigG6c := ed25519.Sign(ks.evalPriv, g6cPreimage)
	if !VerifyEd25519(ks.evalPub, g6cPreimage, sigG6c, nil) {
		t.Fatalf("G6(c) Ed25519 verify failed")
	}
	// Raw field concatenation (not domain-separated canonical JSON) must never verify.
	rawConcat := []byte("qm/v2/human_eval\x00work-0142|1|chg-778899aabbcc|eval-nonce-v10-universe-v-01")
	if VerifyEd25519(ks.evalPub, rawConcat, sigG6c, nil) {
		t.Fatalf("raw concatenation must never verify against canonical G6(c) signature")
	}

	// 3. G8c human_command_report (677 B, sha256:a46ca514...)
	g8cPreimage, perr := (HumanCommandReportSigningInput{
		BeadID:                testBeadID,
		BeadIncarnation:       1,
		ChallengeID:           "chg-112233445566",
		CommandDigest:         "sha256:21be59917325447596eeedaa57bca3544cfe2598eff80ba9f0595656718da7fc",
		ConfirmNonce:          "nonce-v10-universe-c-cmd-01",
		Disposition:           "resolved",
		ExpiresAt:             "2026-12-06T02:28:00Z",
		HistoryLineage:        testInstallID,
		HumanReportedAt:       "2026-12-06T02:24:55Z",
		InstallationID:        testInstallID,
		IssuedAt:              "2026-12-06T02:23:00Z",
		ObligationID:          "obl-223344556677",
		ObligationVersion:     1,
		OperatorChannelID:     "op-cmd-signer-key-1",
		ReportedOutcomeDigest: "sha256:a33359a633cec87ca63ae8fd0c8e9e9a3485303ab1d11f76c46a1f2ff0388cc7",
	}).ValidateAndBuildPreimage()
	if perr != nil {
		t.Fatalf("HumanCommandReportSigningInput(G8c): %v", perr)
	}
	g8cDigest := SHA256Digest(g8cPreimage)
	if len(g8cPreimage) != 677 || g8cDigest != "sha256:a46ca514c0f82130e06bbf610c04339850d9cae01618b6f63ea09e14dfac0561" {
		t.Fatalf("G8c preimage mismatch: len=%d digest=%s\n%s", len(g8cPreimage), g8cDigest, string(g8cPreimage))
	}
	sigG8c := ed25519.Sign(ks.cmdPriv, g8cPreimage)
	if !VerifyEd25519(ks.cmdPub, g8cPreimage, sigG8c, nil) {
		t.Fatalf("G8c Ed25519 verify failed")
	}
	// Alternate key name "nonce" instead of "confirm_nonce" must never verify.
	altNoncePreimage := bytes.ReplaceAll(g8cPreimage, []byte(`"confirm_nonce"`), []byte(`"nonce"`))
	if VerifyEd25519(ks.cmdPub, altNoncePreimage, sigG8c, nil) {
		t.Fatalf("alternate 'nonce' key must never verify against canonical G8c signature")
	}

	// 4. G8g-1 supersede (1,992 B manifest sha256:8f503b55..., 850 B preimage sha256:61df5ee3...)
	m1, canon1, perr := ParseAndValidateDecisionTermsV1([]byte(manifestG8g1Pretty))
	if perr != nil {
		t.Fatalf("ParseAndValidateDecisionTermsV1(G8g-1): %v", perr)
	}
	if len(canon1) != 1992 || SHA256Digest(canon1) != "sha256:8f503b55ca5e5a374726dc8673acc80e153aa4c4bc04e8435400039cb1a2b732" {
		t.Fatalf("G8g-1 canonical manifest mismatch: len=%d digest=%s", len(canon1), SHA256Digest(canon1))
	}
	// Verify raw UTF-8 U+2028 (e2 80 a8) and U+2029 (e2 80 a9) and unescaped <, >, &, /.
	if !bytes.Contains(canon1, []byte{0x3a, 0xe2, 0x80, 0xa8, 0x73}) || !bytes.Contains(canon1, []byte{0x32, 0xe2, 0x80, 0xa9, 0x61}) {
		t.Fatalf("G8g-1 canonical bytes missing raw UTF-8 U+2028/U+2029")
	}
	if bytes.Contains(canon1, []byte(`\u2028`)) || bytes.Contains(canon1, []byte(`\u2029`)) || bytes.Contains(canon1, []byte(`\u003c`)) {
		t.Fatalf("G8g-1 canonical bytes must NOT escape U+2028, U+2029, or HTML chars")
	}
	// Verify stock Go encoding/json produces the exact 1,998 B bad vector sha256:cabf3ea0...
	badStock1 := stockGoBadEncodeManifest(t, manifestG8g1Pretty)
	if len(badStock1) != 1998 || SHA256Digest(badStock1) != "sha256:cabf3ea07a623159e25786c5e3ed544919ae4a52d2abd3d2f399fd160cdf977b" {
		t.Fatalf("stock Go G8g-1 mismatch: len=%d digest=%s", len(badStock1), SHA256Digest(badStock1))
	}
	// Verify mutated G8g-2 manifest is exact 2,007 B sha256:34e4da16...
	_, canonMut, perr := ParseAndValidateDecisionTermsV1([]byte(manifestG8g2MutatedPretty))
	if perr != nil {
		t.Fatalf("ParseAndValidateDecisionTermsV1(G8g-2): %v", perr)
	}
	if len(canonMut) != 2007 || SHA256Digest(canonMut) != "sha256:34e4da16fd47d9a13f8ecf5c8d27379633886869e618a9d8813e0af9f6b537cc" {
		t.Fatalf("G8g-2 canonical manifest mismatch: len=%d digest=%s", len(canonMut), SHA256Digest(canonMut))
	}
	// PrepareAndSignSupersede builds & verifies exact 850 B preimage sha256:61df5ee3...
	reason1 := "Rebased target PR onto updated main; re-present with new head SHA."
	if SHA256Digest([]byte(reason1)) != "sha256:bca1bdc98c9c5ad18ffe2b93170a886897a3909c79d50a86abd495632d36988c" {
		t.Fatalf("G8g-1 reason_digest mismatch")
	}
	pre1, sig1, dig1, perr := PrepareAndSignSupersede(ks.choicePriv, canon1, reason1, HumanChoiceSigningInput{
		AuthDigest:        "sha256:c3d383028227faf94e4579063ee417b4ede571a3c9aaf514f5787c3cd48a5449",
		BeadID:            m1.BeadID,
		BeadIncarnation:   m1.BeadIncarnation,
		ChallengeID:       "chg-66778899aabb",
		ConfirmNonce:      "nonce-v11-universe-s-supersede-01",
		DecisionID:        "dec-8e9f0a1b2c3d",
		ExpiresAt:         "2026-12-06T10:15:00Z",
		HistoryLineage:    testInstallID,
		InstallationID:    testInstallID,
		IssuedAt:          "2026-12-06T10:10:00Z",
		OperatorChannelID: "op-signer-key-1",
		Rev:               1,
		TargetRef:         "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
	})
	if perr != nil {
		t.Fatalf("PrepareAndSignSupersede(G8g-1): %v", perr)
	}
	if dig1 != SHA256Digest(canon1) || len(pre1) != 850 || SHA256Digest(pre1) != "sha256:61df5ee359041df4616a109511d9e783750c7784dd9e2b5401503408b5b8c249" {
		t.Fatalf("G8g-1 signing preimage mismatch: len=%d digest=%s", len(pre1), SHA256Digest(pre1))
	}
	if !VerifyEd25519(ks.choicePub, pre1, sig1, nil) {
		t.Fatalf("G8g-1 Ed25519 verify failed")
	}

	// 5. G8g-3 absolute-only supersede (1,992 B manifest sha256:8d9abea9..., 849 B preimage sha256:b6782565...)
	m3, canon3, perr := ParseAndValidateDecisionTermsV1([]byte(manifestG8g3AbsoluteOnlyPretty))
	if perr != nil {
		t.Fatalf("ParseAndValidateDecisionTermsV1(G8g-3): %v", perr)
	}
	if len(canon3) != 1992 || SHA256Digest(canon3) != "sha256:8d9abea961f600e29092e6c847baa5a906f703629869224b094550aab38b5ade" {
		t.Fatalf("G8g-3 canonical manifest mismatch: len=%d digest=%s", len(canon3), SHA256Digest(canon3))
	}
	reason3 := "Rebased target PR onto updated main; re-present with absolute-only use cutoff."
	if SHA256Digest([]byte(reason3)) != "sha256:0e639e660dca2b95133d08c7370fb6c719c0446d7fa9aa3219701c448e2aa467" {
		t.Fatalf("G8g-3 reason_digest mismatch")
	}
	pre3, _, _, perr := PrepareAndSignSupersede(ks.choicePriv, canon3, reason3, HumanChoiceSigningInput{
		AuthDigest:        "sha256:134d3da61fe59c658030972a9956b2835bc2a76f027b708a7f8a002bdf3e2d51",
		BeadID:            m3.BeadID,
		BeadIncarnation:   m3.BeadIncarnation,
		ChallengeID:       "chg-8899aabbccdd",
		ConfirmNonce:      "nonce-v12-universe-s-abs-only-01",
		DecisionID:        "dec-9f0a1b2c3d4e",
		ExpiresAt:         "2026-12-06T10:15:00Z",
		HistoryLineage:    testInstallID,
		InstallationID:    testInstallID,
		IssuedAt:          "2026-12-06T10:10:00Z",
		OperatorChannelID: "op-signer-key-1",
		Rev:               1,
		TargetRef:         "run-a-4c9d5e0f6a1b7c2d8e3f9a0b5c6d7e8f",
	})
	if perr != nil {
		t.Fatalf("PrepareAndSignSupersede(G8g-3): %v", perr)
	}
	if len(pre3) != 849 || SHA256Digest(pre3) != "sha256:b67825654b28f8f5b9289ca8e8f3535bbb208c5e3458cd93f11549ec566174d2" {
		t.Fatalf("G8g-3 signing preimage mismatch: len=%d digest=%s", len(pre3), SHA256Digest(pre3))
	}

	// 6. G8g-5 timely cap-wins supersede (1,992 B manifest sha256:9f39981e..., 849 B preimage sha256:0e33f2e8...)
	m5, canon5, perr := ParseAndValidateDecisionTermsV1([]byte(manifestG8g5CapWinsPretty))
	if perr != nil {
		t.Fatalf("ParseAndValidateDecisionTermsV1(G8g-5): %v", perr)
	}
	if len(canon5) != 1992 || SHA256Digest(canon5) != "sha256:9f39981e656810d75b6fc73b2f4a85b6581ff6b8dee4a290cc7c661173e7c3a9" {
		t.Fatalf("G8g-5 canonical manifest mismatch: len=%d digest=%s", len(canon5), SHA256Digest(canon5))
	}
	badStock5 := stockGoBadEncodeManifest(t, manifestG8g5CapWinsPretty)
	if len(badStock5) != 1998 || SHA256Digest(badStock5) != "sha256:243e0ac3a97a38aee5b635b4bca99798c8926806dce5be7e6747e6bcb4e776dc" {
		t.Fatalf("stock Go G8g-5 mismatch: len=%d digest=%s", len(badStock5), SHA256Digest(badStock5))
	}
	reason5 := "Rebased target PR onto updated main; re-present with tighter absolute use cap."
	if SHA256Digest([]byte(reason5)) != "sha256:c3e4201a5568c5f0ec2fc71f334b7a7b81c3ad1ae512e88160e4ae926f9e0ce4" {
		t.Fatalf("G8g-5 reason_digest mismatch")
	}
	pre5, _, _, perr := PrepareAndSignSupersede(ks.choicePriv, canon5, reason5, HumanChoiceSigningInput{
		AuthDigest:        "sha256:24ab00feb7120edc3f32994fa47ec15677edc0e390263818e384af98303601b7",
		BeadID:            m5.BeadID,
		BeadIncarnation:   m5.BeadIncarnation,
		ChallengeID:       "chg-99aabbccddee",
		ConfirmNonce:      "nonce-v13-universe-s-cap-wins-01",
		DecisionID:        "dec-a01b2c3d4e5f",
		ExpiresAt:         "2026-12-06T10:15:00Z",
		HistoryLineage:    testInstallID,
		InstallationID:    testInstallID,
		IssuedAt:          "2026-12-06T10:10:00Z",
		OperatorChannelID: "op-signer-key-1",
		Rev:               1,
		TargetRef:         "run-a-5d0e6f1a2b3c8d4e9f0a1b2c6d7e8f9a",
	})
	if perr != nil {
		t.Fatalf("PrepareAndSignSupersede(G8g-5): %v", perr)
	}
	if len(pre5) != 849 || SHA256Digest(pre5) != "sha256:0e33f2e8c7ec528c986bfd822dc6102cba4d00e2ae44bcbbcd93aca19cb842aa" {
		t.Fatalf("G8g-5 signing preimage mismatch: len=%d digest=%s", len(pre5), SHA256Digest(pre5))
	}
}

func TestStrictJSONParserAndPreSignRejection(t *testing.T) {
	ks := newDeterministicKeySet()
	_, canon1, perr := ParseAndValidateDecisionTermsV1([]byte(manifestG8g1Pretty))
	if perr != nil {
		t.Fatalf("parse G8g-1: %v", perr)
	}

	// Pretty-printed outer request envelope preserves exact 1,992-byte compact inner token.
	prettyOuter := "{\n  \"decision_id\": \"dec-8e9f0a1b2c3d\",\n  \"rev\": 1,\n  \"successor_terms_manifest\": " + string(canon1) + "\n}\n"
	extracted, found, err := ExtractRawObjectMember([]byte(prettyOuter), "successor_terms_manifest")
	if err != nil || !found {
		t.Fatalf("ExtractRawObjectMember failed: found=%v err=%v", found, err)
	}
	if !bytes.Equal([]byte(extracted), canon1) {
		t.Fatalf("extracted raw manifest token differs from exact 1,992-byte canonical bytes")
	}

	// Pre-signing rejection of non-ASCII operator_channel_id containing U+2028 / U+2029.
	for _, badChan := range []string{"op\u2028west", "op\u2029west", "op west", ""} {
		_, _, _, perr := PrepareAndSignSupersede(ks.choicePriv, canon1, "reason", HumanChoiceSigningInput{
			AuthDigest:        "sha256:c3d383028227faf94e4579063ee417b4ede571a3c9aaf514f5787c3cd48a5449",
			BeadID:            testBeadID,
			BeadIncarnation:   1,
			ChallengeID:       "chg-66778899aabb",
			ConfirmNonce:      "nonce-v11-universe-s-supersede-01",
			DecisionID:        "dec-8e9f0a1b2c3d",
			ExpiresAt:         "2026-12-06T10:15:00Z",
			HistoryLineage:    testInstallID,
			InstallationID:    testInstallID,
			IssuedAt:          "2026-12-06T10:10:00Z",
			OperatorChannelID: badChan,
			Rev:               1,
			TargetRef:         "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
		})
		if perr == nil || perr.Code != CodeInvalidRequest {
			t.Fatalf("expected 400 invalid_request for bad operator_channel_id %q, got %v", badChan, perr)
		}
	}

	// Pre-signing rejection of stock-Go 1,998-byte manifest.
	badStock1 := stockGoBadEncodeManifest(t, manifestG8g1Pretty)
	if _, _, _, perr := PrepareAndSignSupersede(ks.choicePriv, badStock1, "reason", HumanChoiceSigningInput{
		AuthDigest:        "sha256:c3d383028227faf94e4579063ee417b4ede571a3c9aaf514f5787c3cd48a5449",
		BeadID:            testBeadID,
		BeadIncarnation:   1,
		ChallengeID:       "chg-66778899aabb",
		ConfirmNonce:      "nonce-v11-universe-s-supersede-01",
		DecisionID:        "dec-8e9f0a1b2c3d",
		ExpiresAt:         "2026-12-06T10:15:00Z",
		HistoryLineage:    testInstallID,
		InstallationID:    testInstallID,
		IssuedAt:          "2026-12-06T10:10:00Z",
		OperatorChannelID: "op-signer-key-1",
		Rev:               1,
		TargetRef:         "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
	}); perr == nil {
		t.Fatalf("PrepareAndSignSupersede must reject stock-Go non-canonical 1,998 B manifest")
	}

	// StrictParseJSON rejects duplicate keys, floats, -0, leading zeros, BOM, invalid UTF-8, unpaired surrogates, trailing data.
	badInputs := []struct {
		name string
		raw  []byte
	}{
		{"bom", append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"a":1}`)...)},
		{"duplicate_key", []byte(`{"a":1,"a":2}`)},
		{"nested_duplicate_key", []byte(`{"x":{"k":1,"k":2}}`)},
		{"float", []byte(`{"n":1.5}`)},
		{"exponent", []byte(`{"n":1e2}`)},
		{"neg_zero", []byte(`{"n":-0}`)},
		{"leading_zero", []byte(`{"n":01}`)},
		{"unsafe_int", []byte(`{"n":9007199254740992}`)},
		{"unpaired_high_surrogate", []byte(`{"s":"\uD800"}`)},
		{"unpaired_low_surrogate", []byte(`{"s":"\uDC00"}`)},
		{"invalid_utf8", []byte("{\"s\":\"\xff\"}")},
		{"trailing_tokens", []byte(`{"a":1} {"b":2}`)},
	}
	for _, tc := range badInputs {
		if _, err := StrictParseJSON(tc.raw); err == nil {
			t.Errorf("StrictParseJSON(%s) succeeded, want error", tc.name)
		}
	}

	// Delegated "close" option in decision_terms_v1 rejected pre-lookup (D1 Option 2).
	withCloseOpt := strings.Replace(manifestG8g1Pretty, `"action_kind": "merge"`, `"action_kind": "close"`, 1)
	if _, _, perr := ParseAndValidateDecisionTermsV1([]byte(withCloseOpt)); perr == nil || perr.Code != CodeInvalidRequest {
		t.Fatalf("expected 400 invalid_request for delegated close option in decision_terms_v1, got %v", perr)
	}
	// Non-positive use_ttl_seconds rejected pre-lookup.
	withZeroTTL := strings.Replace(manifestG8g1Pretty, `"use_ttl_seconds": 3600`, `"use_ttl_seconds": 0`, 1)
	if _, _, perr := ParseAndValidateDecisionTermsV1([]byte(withZeroTTL)); perr == nil || perr.Code != CodeInvalidRequest {
		t.Fatalf("expected 400 invalid_request for use_ttl_seconds=0, got %v", perr)
	}
	// Mnemonic decision_id rejected at syntax validation.
	withMnemonicID := strings.Replace(manifestG8g1Pretty, `"dec-8e9f0a1b2c3d"`, `"dec-merge-0142"`, 2)
	if _, _, perr := ParseAndValidateDecisionTermsV1([]byte(withMnemonicID)); perr == nil || perr.Code != CodeInvalidRequest {
		t.Fatalf("expected 400 invalid_request for mnemonic decision_id, got %v", perr)
	}
}
