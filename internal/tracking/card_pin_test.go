package tracking

import (
	"testing"

	"github.com/contribyard/shipit/internal/store"
)

func overviewPin(t *testing.T, local *Local, q OverviewRequest, id TaskID) bool {
	t.Helper()
	snapshot, err := local.Overview(t.Context(), q)
	require(t, err)
	for _, card := range snapshot.Cards {
		if card.TaskID == id {
			return card.Pinned
		}
	}
	t.Fatalf("card %s missing from %+v", id, snapshot.Cards)
	return false
}

func TestCardPinIsRecordedOnTheBoardWithoutChangingTheTask(t *testing.T) {
	local, _ := backendFixture(t)
	owner := createProject(t, local, projectID(1)).ID
	other := createProject(t, local, projectID(2)).ID
	task := createTask(t, local, owner)
	neighbour := createTask(t, local, owner)
	board := OverviewRequest{ProjectID: owner, Phase: "overview"}
	phase := OverviewRequest{ProjectID: owner, Phase: task.Phase}
	if overviewPin(t, local, board, task.ID) {
		t.Fatal("new card pinned")
	}

	before, err := local.ProjectChanges(owner, 0)
	require(t, err)
	pin, err := local.SetCardPin(t.Context(), owner, task.ID, true)
	require(t, err)
	assertEqual(t, pin, CardPin{ProjectID: owner, TaskID: task.ID, Pinned: true})
	if !overviewPin(t, local, board, task.ID) || !overviewPin(t, local, phase, task.ID) || overviewPin(t, local, board, neighbour.ID) {
		t.Fatal("pin not shown on exactly the pinned card of every tab")
	}
	mark, err := local.ProjectChanges(owner, before.Watermark)
	require(t, err)
	if !mark.Changed {
		t.Fatal("pin did not wake the project's overviews")
	}
	foreign, err := local.ProjectChanges(other, before.Watermark)
	require(t, err)
	if foreign.Changed {
		t.Fatal("pin woke another project's overviews")
	}
	stored, err := local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, stored, task)

	// Setting the current state again records nothing, so a retried
	// request is safe.
	again, err := local.SetCardPin(t.Context(), owner, task.ID, true)
	require(t, err)
	assertEqual(t, again, pin)
	repeat, err := local.ProjectChanges(owner, mark.Watermark)
	require(t, err)
	if repeat.Changed || repeat.Watermark != mark.Watermark {
		t.Fatalf("repeated pin recorded an event: %+v", repeat)
	}

	unpin, err := local.SetCardPin(t.Context(), owner, task.ID, false)
	require(t, err)
	assertEqual(t, unpin, CardPin{ProjectID: owner, TaskID: task.ID})
	if overviewPin(t, local, board, task.ID) {
		t.Fatal("unpinned card still pinned")
	}
	cleared, err := local.ProjectChanges(owner, mark.Watermark)
	require(t, err)
	if !cleared.Changed {
		t.Fatal("unpin did not wake the project's overviews")
	}
	_, err = local.SetCardPin(t.Context(), owner, task.ID, false)
	require(t, err)
	stored, err = local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, stored, task)
}

func TestCardPinRefusesUnknownCardsAndCorruptRecords(t *testing.T) {
	local, db := backendFixture(t)
	owner := createProject(t, local, projectID(1)).ID
	other := createProject(t, local, projectID(2)).ID
	task := createTask(t, local, owner)
	_, err := local.SetCardPin(t.Context(), "invalid", task.ID, true)
	assertError(t, err, ErrInvalid)
	_, err = local.SetCardPin(t.Context(), owner, "invalid", true)
	assertError(t, err, ErrInvalid)
	_, err = local.SetCardPin(t.Context(), owner, taskID(99), true)
	assertError(t, err, ErrNotFound)
	_, err = local.SetCardPin(t.Context(), other, task.ID, true)
	assertError(t, err, ErrNotFound)

	require(t, db.Write([]store.Change{{Namespace: "tracking.card_pins." + string(owner), Key: string(task.ID), Value: []byte("pinned")}},
		[]store.NewEvent{{Namespace: "fixture", Data: []byte(`{}`)}}))
	_, err = local.SetCardPin(t.Context(), owner, task.ID, false)
	assertError(t, err, store.ErrCorrupt)
	_, err = local.Overview(t.Context(), OverviewRequest{ProjectID: owner, Phase: "overview"})
	assertError(t, err, store.ErrCorrupt)
}
