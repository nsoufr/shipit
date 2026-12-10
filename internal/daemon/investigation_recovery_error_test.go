package daemon

import (
	"errors"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/tracking"
)

// Return-to-shaping recovery preconditions keep their own wire codes, so the
// CLI can name the failed condition instead of a generic conflict.
func TestInvestigationRecoveryErrorsPropagateOnWire(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code errorCode
	}{
		{tracking.ErrInvestigationUnconfirmed, "investigation_unconfirmed"},
		{tracking.ErrInvestigationMismatch, "investigation_mismatch"},
	} {
		t.Run(string(tc.code), func(t *testing.T) {
			value, code := resultOrError(DecisionReceipt{}, errors.Join(tracking.ErrConflict, tc.err))
			if value != nil || code != tc.code {
				t.Fatalf("recovery precondition returned %#v, %q", value, code)
			}
			client, finish := trackingReplyPeer(t, decisionRecord, []byte("{\"version\":1,\"error\":\""+string(tc.code)+"\"}\n"))
			task := tracking.TaskID(strings.Repeat("b", 32))
			_, err := client.RecordHumanDecision(t.Context(), projectOne, task, 4, tracking.DecisionInput{Action: tracking.ReturnToShaping, Actor: "operator"})
			finish()
			if !errors.Is(err, tc.err) || !errors.Is(err, tracking.ErrConflict) || errors.Is(err, ErrUncertainWrite) {
				t.Fatalf("client returned %v", err)
			}
		})
	}
}
