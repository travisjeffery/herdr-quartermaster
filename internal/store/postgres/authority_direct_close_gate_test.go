package postgres

import (
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

func TestAuthValidDirectCloseModes(t *testing.T) {
	ok := func(mode, eval, verifier string) *waitauthority.DirectCloseRecord {
		return &waitauthority.DirectCloseRecord{TaskID: "t-1", Incarnation: 1, CommitPos: 1, ClosedAt: time.Unix(1, 0),
			CloseMode: mode, EvalState: eval, VerifierStatus: verifier}
	}
	for _, r := range []*waitauthority.DirectCloseRecord{
		ok(waitauthority.DirectCloseModeOperator, waitauthority.DirectCloseEvalOperator, string(waitauthority.VerifierNotRun)),
		ok(waitauthority.DirectCloseModeVerifier, waitauthority.DirectCloseEvalVerified, string(waitauthority.VerifierPass)),
		ok(waitauthority.DirectCloseModeVerifier, waitauthority.DirectCloseEvalSkipped, string(waitauthority.VerifierNotRun)),
	} {
		if err := authValidDirectClose(r); err != nil {
			t.Errorf("%s/%s/%s: %v", r.CloseMode, r.EvalState, r.VerifierStatus, err)
		}
	}
	// A skipped verifier can never be recorded as a pass, nor a pass as skipped.
	for _, r := range []*waitauthority.DirectCloseRecord{
		ok(waitauthority.DirectCloseModeVerifier, waitauthority.DirectCloseEvalSkipped, string(waitauthority.VerifierPass)),
		ok(waitauthority.DirectCloseModeVerifier, waitauthority.DirectCloseEvalVerified, string(waitauthority.VerifierNotRun)),
		ok(waitauthority.DirectCloseModeOperator, waitauthority.DirectCloseEvalSkipped, string(waitauthority.VerifierNotRun)),
	} {
		if err := authValidDirectClose(r); err == nil {
			t.Errorf("%s/%s/%s accepted", r.CloseMode, r.EvalState, r.VerifierStatus)
		}
	}
}
