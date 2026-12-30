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
	_, err = f.local.CreateInboxEntry(f.owner, tracking.InboxDraft{Kind: tracking.InboxNotification, Message: "Needs you",
		Provenance: tracking.Provenance{Source: tracking.SourceHarness, Author: "synthetic", Reference: "run-1"}})
	resourceOK(t, err)
	client := serveFixture(t, f, Config{})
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
	// The daemon's reply carries the card's update time and the open inbox count.
	if !snapshot.Cards[0].UpdatedAt.Equal(task.UpdatedAt) || task.UpdatedAt.IsZero() {
		t.Fatalf("card updated_at %v over the socket, task %v", snapshot.Cards[0].UpdatedAt, task.UpdatedAt)
	}
	if snapshot.OpenInbox == nil || *snapshot.OpenInbox != 1 {
		t.Fatalf("open inbox count over the socket: %v", snapshot.OpenInbox)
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
