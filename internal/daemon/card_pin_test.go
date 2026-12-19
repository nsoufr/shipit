package daemon

import (
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/tracking"
)

func TestCardPinOverSocket(t *testing.T) {
	f := newResourceFixture(t)
	task, err := f.local.CreateTask(f.owner, tracking.NewTask{Title: "Pinned"})
	resourceOK(t, err)
	client := serveNativeFixture(t, f, Config{})
	ctx := t.Context()

	pin, err := client.SetCardPin(ctx, f.owner, task.ID, true)
	resourceOK(t, err)
	if pin != (tracking.CardPin{ProjectID: f.owner, TaskID: task.ID, Pinned: true}) {
		t.Fatalf("pin reply: %+v", pin)
	}
	snapshot, err := client.Overview(ctx, tracking.OverviewRequest{ProjectID: f.owner, Phase: "overview"})
	resourceOK(t, err)
	if len(snapshot.Cards) != 1 || !snapshot.Cards[0].Pinned {
		t.Fatalf("pinned card missing from the board: %+v", snapshot.Cards)
	}
	pin, err = client.SetCardPin(ctx, f.owner, task.ID, false)
	resourceOK(t, err)
	if pin.Pinned {
		t.Fatalf("unpin reply: %+v", pin)
	}

	_, err = client.SetCardPin(ctx, f.owner, "invalid", true)
	resourceError(t, err, tracking.ErrInvalid)
	_, err = client.SetCardPin(ctx, f.owner, tracking.TaskID(strings.Repeat("f", 32)), true)
	resourceError(t, err, tracking.ErrNotFound)

	// Pins are the operator's: a flow run cannot set them, even on its own task.
	key, revoke := f.resources.flowCredentials.issue(flowGrant{role: flowAgent, owner: f.owner, task: task.ID})
	defer revoke()
	t.Setenv(FlowLeaseEnv, key)
	_, err = client.SetCardPin(ctx, f.owner, task.ID, true)
	resourceError(t, err, ErrFlowCredential)
}
