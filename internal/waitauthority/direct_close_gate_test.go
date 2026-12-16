package waitauthority

import (
	"context"
	"testing"
)

// A close that the CLI's fast gate mode admitted without the verifier seals
// as verifier not run, never as a pass; operator closes ignore the flag.
func TestDirectCloseRecordsSkippedVerifier(t *testing.T) {
	f := newFileWitnessFixture(t)
	w := f.enroll(t)
	e := f.engine(t, w)
	for _, tc := range []struct {
		id                   string
		req                  DirectCloseRequest
		mode, eval, verifier string
	}{
		{"t-pass", DirectCloseRequest{}, DirectCloseModeVerifier, DirectCloseEvalVerified, string(VerifierPass)},
		{"t-skip", DirectCloseRequest{VerifierSkipped: true}, DirectCloseModeVerifier, DirectCloseEvalSkipped, string(VerifierNotRun)},
		{"t-op", DirectCloseRequest{Operator: true, VerifierSkipped: true}, DirectCloseModeOperator, DirectCloseEvalOperator, string(VerifierNotRun)},
	} {
		req := tc.req
		req.TaskID, req.Incarnation, req.Actor, req.Reason = tc.id, 1, "worker", "done"
		rec, perr := e.CommitDirectClose(context.Background(), req)
		if perr != nil {
			t.Fatalf("%s: %v", tc.id, perr)
		}
		if rec.CloseMode != tc.mode || rec.EvalState != tc.eval || rec.VerifierStatus != tc.verifier {
			t.Errorf("%s: sealed %s/%s/%s, want %s/%s/%s", tc.id, rec.CloseMode, rec.EvalState, rec.VerifierStatus, tc.mode, tc.eval, tc.verifier)
		}
	}
}
