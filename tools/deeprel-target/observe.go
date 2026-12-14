package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"time"
)

type deeprelObservation struct {
	Schema    int                `json:"schema"`
	Kind      string             `json:"kind"`
	Fixture   string             `json:"fixture,omitempty"`
	Invariant string             `json:"invariant,omitempty"`
	Exercised bool               `json:"exercised"`
	Metrics   map[string]float64 `json:"metrics,omitempty"`
	Facts     map[string]any     `json:"facts,omitempty"`
}

func cleanupTrackedProcs(st *harnessState) {
	if st == nil {
		return
	}
	for i := len(st.TrackedProcs) - 1; i >= 0; i-- {
		p := st.TrackedProcs[i]
		killAndWaitGone(p.PID, p.Start, 1500*time.Millisecond)
	}
}

func readStubPromptLog(path string) ([]stubPromptRecord, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	var out []stubPromptRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 4096), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec stubPromptRecord
		if json.Unmarshal([]byte(line), &rec) == nil {
			out = append(out, rec)
		}
	}
	return out, sc.Err()
}

func canonicalEffectKey(rec stubPromptRecord) string {
	id := strings.TrimPrefix(rec.ID, "desk-input-")
	// Normalize negative-control duplicate suffix (`<id>-deeprel-dup-<ns>`) back
	// to the logical effect key without colliding with ordinary IDs containing "-dup-".
	if base, _, ok := strings.Cut(id, "-deeprel-dup-"); ok && base != "" {
		return base
	}
	if id != "" {
		return id
	}
	return rec.Message
}

func writeObservation(env *sandboxEnv, mode, obsFile string) error {
	if obsFile == "" {
		return errors.New("DEEPREL_OBSERVATION_FILE is not set")
	}
	st, err := env.loadState()
	if err != nil {
		return err
	}
	// Always stop and reap every background process before finalizing observation.
	cleanupTrackedProcs(st)

	prompts, err := readStubPromptLog(env.promptLogPath())
	if err != nil {
		return err
	}

	counts := make(map[string]int)
	for _, p := range prompts {
		key := canonicalEffectKey(p)
		counts[key]++
	}
	for key, extra := range st.SimulatedExtraDeliveries {
		if extra > 0 {
			counts[key] += extra
		}
	}

	deliveriesByEffect := make(map[string]any, len(counts))
	totalDeliveries := 0
	dupDeliveries := 0
	maxPerEffect := 0
	for key, c := range counts {
		deliveriesByEffect[key] = float64(c)
		totalDeliveries += c
		if c > 1 {
			dupDeliveries += c - 1
		}
		if c > maxPerEffect {
			maxPerEffect = c
		}
	}

	sessionPreserved := st.RPCInitialSessionID != "" &&
		st.RPCLatestSessionID == st.RPCInitialSessionID &&
		st.RPCLatestSessionFile == st.RPCInitialSessionFile
	sessionLost := st.RPCStartCount >= 2 && !sessionPreserved

	fixture := st.Fixture
	if fixture == "" {
		fixture = "quartermaster-stage2"
	}
	invariant := st.Invariant
	if invariant == "" {
		switch {
		case st.RPCOutputChecked || st.DeskTranscriptChecked:
			invariant = "idempotent_apply_and_durable_state"
		case st.Subsystem != "":
			invariant = "at_most_once_delivery"
		}
	}

	metrics := map[string]float64{
		"total_deliveries":          float64(totalDeliveries),
		"duplicate_deliveries":      float64(dupDeliveries),
		"max_deliveries_per_effect": float64(maxPerEffect),
		"unique_effects":            float64(len(counts)),
		"duplicate_applies":         float64(dupDeliveries),
		"actual_total":              float64(totalDeliveries),
		"expected_unique_total":     float64(len(counts)),
		"rpc_lease_blocked_count":   float64(st.RPCLeaseBlockedCount),
		"rpc_lease_breach_count":    float64(st.RPCLeaseBreachCount),
		"desk_dedup_count":          float64(st.DeskDedupCount),
		"desk_latest_seq":           float64(st.DeskLatestSeq),
	}

	facts := map[string]any{
		"mode":                         mode,
		"subsystem":                    st.Subsystem,
		"state_corrupted":              st.StateCorrupted,
		"corrupt_reason":               st.CorruptReason,
		"deliveries_by_effect":         deliveriesByEffect,
		"rpc_session_preserved":        sessionPreserved,
		"rpc_session_lost":             sessionLost,
		"rpc_conflict_rejected":        st.RPCConflictRejected,
		"rpc_stale_status_degraded":    st.RPCStaleStatusDegraded,
		"rpc_stale_socket_recovered":   st.RPCStaleSocketRecovered,
		"rpc_stale_socket_failed":      st.RPCStaleSocketFailed,
		"rpc_output_checked":           st.RPCOutputChecked,
		"rpc_output_ok":                st.RPCOutputOK,
		"rpc_output_error":             st.RPCOutputError,
		"rpc_output_contains_expected": st.RPCOutputContainsExpected,
		"rpc_epipe_handled":            st.RPCEPIPEHandled,
		"rpc_torn_status_refused":      st.RPCTornStatusRefused,
		"rpc_torn_receipt_refused":     st.RPCTornReceiptRefused,
		"rpc_receipt_reconciled":       st.RPCReceiptReconciled,
		"desk_conflict_rejected":       st.DeskConflictRejected,
		"desk_offline_status_ok":       st.DeskOfflineStatusOK,
		"desk_offline_submit_503":      st.DeskOfflineSubmit503,
		"desk_stale_socket_recovered":  st.DeskStaleSocketRecovered,
		"desk_stale_socket_failed":     st.DeskStaleSocketFailed,
		"desk_uncertain_surfaced":      st.DeskUncertainSurfaced,
		"desk_reconciled_ok":           st.DeskReconciledOK,
		"desk_epipe_handled":           st.DeskEPIPEHandled,
		"desk_torn_meta_refused":       st.DeskTornMetaRefused,
		"desk_torn_input_refused":      st.DeskTornInputRefused,
		"desk_sse_reset_observed":      st.DeskSSEResetObserved,
		"desk_sse_reset_reason":        st.DeskSSEResetReason,
		"desk_sse_replay_ok":           st.DeskSSEReplayOK,
		"desk_sse_silent_event_drop":   st.DeskSSESilentEventDrop,
		"desk_sse_monotonic_ok":        st.DeskSSEMonotonicOK,
		"desk_transcript_checked":      st.DeskTranscriptChecked,
		"desk_transcript_valid":        st.DeskTranscriptValid,
	}

	obs := deeprelObservation{
		Schema:    1,
		Kind:      "deeprel-observation",
		Fixture:   fixture,
		Invariant: invariant,
		Exercised: st.Exercised,
		Metrics:   metrics,
		Facts:     facts,
	}
	raw, err := json.MarshalIndent(obs, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicFile(obsFile, append(raw, '\n'), 0o600)
}
