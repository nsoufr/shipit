package daemon

import (
	"errors"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/tracking"
)

// Each decision refusal keeps its own wire code and its conflict or
// transition class, so the CLI can name the cause.
func TestDecisionRefusalsPropagateOnWire(t *testing.T) {
	for _, tc := range decisionRefusals {
		t.Run(string(tc.code), func(t *testing.T) {
			class := tracking.ErrConflict
			if errors.Is(tc.err, tracking.ErrTransition) {
				class = tracking.ErrTransition
			}
			value, code := resultOrError(DecisionReceipt{}, errors.Join(class, tc.err))
			if value != nil || code != tc.code {
				t.Fatalf("refusal returned %#v, %q", value, code)
			}
			client, finish := trackingReplyPeer(t, decisionRecord, []byte("{\"version\":1,\"error\":\""+string(tc.code)+"\"}\n"))
			task := tracking.TaskID(strings.Repeat("b", 32))
			_, err := client.RecordHumanDecision(t.Context(), projectOne, task, 4, tracking.DecisionInput{Action: tracking.Stop, Actor: "operator"})
			finish()
			if !errors.Is(err, tc.err) || !errors.Is(err, class) || errors.Is(err, ErrUncertainWrite) {
				t.Fatalf("client returned %v", err)
			}
		})
	}
	if decisionRefusal(tracking.ErrConflict) != "" {
		t.Fatal("a generic conflict has a specific code")
	}
}
