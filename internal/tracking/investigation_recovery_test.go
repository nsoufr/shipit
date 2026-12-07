package tracking

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
)

func TestInvestigationStartupScansPastFirstPages(t *testing.T) {
	l, db, task, initial, spec := investigationStoreFixture(t)
	reservations := l.Reservations(reservationSettings(t, ""))
	_, err := reservations.Release(task.ProjectID, initial.ID, initial.Revision, "operator")
	require(t, err)
	for i := 1; i <= DefaultPageSize; i++ {
		createProject(t, l, projectID(i))
	}
	var runs []RunID
	for range DefaultPageSize + 1 {
		task := createTask(t, l, task.ProjectID)
		claim := takeReservation(t, reservations, task)
		run, err := l.BindInvestigation(claim, spec)
		require(t, err)
		require(t, l.FinishInvestigation(run.ProjectID, run.ID, InvestigationResult{Outcome: InvestigationDeferred}))
		runs = append(runs, run.ID)
	}
	require(t, l.CheckInvestigationRunPurposes(t.Context()))
	last := slices.Max(runs)
	investigationWriteFault(t, db, investigationNamespace, string(last), nil)
	assertError(t, l.CheckInvestigationRunPurposes(t.Context()), store.ErrCorrupt)
	investigationWriteFault(t, db, runNamespace(task.ProjectID), string(last), nil)
	require(t, l.CheckInvestigationRunPurposes(t.Context()))
	investigationWriteFault(t, db, runNamespace(task.ProjectID), string(last), "invalid canonical run")
	assertError(t, l.CheckInvestigationRunPurposes(t.Context()), store.ErrCorrupt)
	investigationWriteFault(t, db, projectNamespace, string(task.ProjectID), "invalid project")
	assertError(t, l.CheckInvestigationRunPurposes(t.Context()), store.ErrCorrupt)
}

func TestInvestigationHandoffLookupFailsForAbsentAndOrdinaryRuns(t *testing.T) {
	l, _, task, claim, _ := investigationStoreFixture(t)
	id := runIDForClaim(claim.ID)
	assertError(t, l.CheckInvestigationHandoff(task.ProjectID, id), store.ErrCorrupt)
	run := bindFixtureRun(t, l, claim)
	assertError(t, l.CheckInvestigationHandoff(task.ProjectID, run.ID), store.ErrCorrupt)
}

func TestInvestigationPrerequisiteNoticePublication(t *testing.T) {
	l, db := backendFixture(t)
	owner := projectID(1)
	const reason = "route"
	const message = "Investigation route unavailable"
	const action = "Set the investigation route"
	assertError(t, l.NoticeInvestigationPrerequisite(owner, reason, message, action), ErrNotFound)
	createProject(t, l, owner)
	assertError(t, l.NoticeInvestigationPrerequisite(owner, reason, "", action), ErrInvalid)
	future := NewLocal(db, func() time.Time { return time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) })
	assertError(t, future.NoticeInvestigationPrerequisite(owner, reason, message, action), ErrInvalid)

	// Both reports observe the absent state before trying to publish.
	var entered sync.WaitGroup
	entered.Add(2)
	concurrent := NewLocal(db, func() time.Time {
		entered.Done()
		entered.Wait()
		return fixtureTime
	})
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- concurrent.NoticeInvestigationPrerequisite(owner, reason, message, action) }()
	}
	first, second := <-results, <-results
	if first == nil {
		assertError(t, second, ErrConflict)
	} else {
		assertError(t, first, ErrConflict)
		require(t, second)
	}
	entries, err := l.ListInboxEntries(owner, InboxFilter{Unresolved: true}, PageRequest{})
	require(t, err)
	assertEqual(t, len(entries.Items), 1)
	entry := entries.Items[0]
	require(t, l.ConfirmInvestigationPrerequisite(owner, reason))
	require(t, l.NoticeInvestigationPrerequisite(owner, reason, message, action))
	require(t, l.NoticeInvestigationPrerequisite(owner, reason, message, action))
	entries, err = l.ListInboxEntries(owner, InboxFilter{Unresolved: true}, PageRequest{})
	require(t, err)
	assertEqual(t, len(entries.Items), 1)
	assertEqual(t, entries.Items[0].ID, entry.ID)
	investigationWriteFault(t, db, inboxNamespace(owner), string(entry.ID), nil)
	assertError(t, l.ConfirmInvestigationPrerequisite(owner, reason), store.ErrCorrupt)
}
