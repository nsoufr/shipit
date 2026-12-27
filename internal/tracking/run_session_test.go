package tracking

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
)

// A database the last version with native sessions wrote, with one card for
// every state a handoff could be left in: held, uncertain with and without
// an exit code, exited, and failed to start.
//
//go:embed testdata/native/sessions.db.gz
var nativeSessionDatabase []byte

const (
	oldNativeSessions = "execution.native_sessions"
	oldNativeLeases   = "execution.native_sessions.leases"
)

type runSessionFixture struct {
	local *Local
	db    *store.Store
	view  FlowView
	task  Task
	run   endedRun
	// opened counts the sessions, which never start in the same instant.
	opened, runs int
}

// newRunSessionFixture has a queued card whose manual autopilot run ended
// with a conversation and a ready workspace.
func newRunSessionFixture(t *testing.T) *runSessionFixture {
	t.Helper()
	local, db, view, _ := triggerFixture(t, `,"retries":0`)
	f := &runSessionFixture{local: local, db: db, view: view}
	task, err := local.CreateFlowTask(view, NewTask{Title: "Reopen the run"})
	require(t, err)
	f.task = task
	f.run = f.again(t)
	return f
}

// again runs the card once more and queues it again.
func (f *runSessionFixture) again(t *testing.T) endedRun {
	t.Helper()
	claim, _, err := f.local.TriggerAutopilot(f.view, "intake", f.task.ID, f.task.Revision, "operator")
	require(t, err)
	// Each run has a conversation of its own, as in a harness.
	f.runs++
	run := finishRunAs(t, f.local, claim, fmt.Sprintf("%s%d", runFixtureConversation[:len(runFixtureConversation)-1], f.runs+2))
	task, err := f.local.GetTask(f.task.ProjectID, f.task.ID)
	require(t, err)
	receipt, err := f.local.UpdateCard(f.view, task.ID, task.Revision, CardUpdate{Phase: task.Phase, Status: StatusQueued, Actor: "operator"}, false)
	require(t, err)
	f.task = receipt.Task
	return run
}

func (f *runSessionFixture) draft(run RunID) DispatchSession {
	return DispatchSession{Session: "shipit-resume-" + string(run), ProjectID: f.task.ProjectID, TaskID: f.task.ID, Run: run,
		Dir: "/synthetic/data/checkout"}
}

func (f *runSessionFixture) open(t *testing.T) DispatchSession {
	t.Helper()
	f.opened++
	at := fixtureTime.Add(time.Duration(f.opened))
	record, err := NewLocal(f.db, func() time.Time { return at }).RecordRunSession(t.Context(), f.draft(f.run.RunID), f.task.Revision)
	require(t, err)
	return record
}

func (f *runSessionFixture) end(t *testing.T, record DispatchSession) {
	t.Helper()
	_, err := f.local.EndDispatchSession(t.Context(), record.Session, DispatchEndExited)
	require(t, err)
}

// removable is what the removal of the run's workspace answers, before and
// inside its journal transition.
func (f *runSessionFixture) removable(t *testing.T, local *Local, want error) {
	t.Helper()
	reopened, err := local.CheckRunResourceRemoval(f.run.ProjectID, f.run.RunID)
	assertError(t, err, want)
	assertEqual(t, reopened, want == nil)
	if want != nil {
		_, err = local.AdvanceRunResources(f.run.ProjectID, f.run.RunID, f.run.ResourceRevision, ResourcesRemoving, resourceFixtureProof())
		assertError(t, err, want)
	}
}

func TestTask81RunSessionHoldsTheCardAndTheWorkspace(t *testing.T) {
	f := newRunSessionFixture(t)
	owner := f.task.ProjectID
	f.removable(t, f.local, nil)
	record := f.open(t)
	want := f.draft(f.run.RunID)
	want.ID, want.StartedAt = record.ID, record.StartedAt
	want.Kind, want.Harness, want.Conversation, want.Phase = DispatchKindResume, "codex", runFixtureConversation, f.task.Phase
	assertEqual(t, record, want)

	// The hold is durable: a daemon that restarts reads the same one.
	copied := filepath.Join(t.TempDir(), "restart.db")
	require(t, f.db.Backup(copied))
	view := f.view
	for _, local := range []*Local{f.local, NewLocal(openFixture(t, copied), func() time.Time { return fixtureTime })} {
		open, err := local.OpenDispatchSessions()
		require(t, err)
		assertEqual(t, open, []DispatchSession{record})
		f.removable(t, local, ErrRunBusy)
		_, _, err = local.TriggerAutopilot(f.view, "intake", f.task.ID, f.task.Revision, "operator")
		assertError(t, err, ErrConflict)
		f.view, err = local.ObserveAutopilots(t.Context(), view, "intake", view.Autopilots["intake"].Revision)
		require(t, err)
		claim, _, err := local.SelectAutopilot(f.view, "intake")
		require(t, err)
		assertEqual(t, claim.ID, "")
		expectEligibility(t, local.Eligibility(nil), f.task, EligibilityReserved)
		_, err = local.RecordRunSession(t.Context(), f.draft(f.run.RunID), f.task.Revision)
		assertError(t, err, ErrRunBusy)
	}
	// The card itself did not change.
	stored, err := f.local.GetTask(owner, f.task.ID)
	require(t, err)
	assertEqual(t, stored, f.task)

	confirmed, err := f.local.ConfirmRunSession(t.Context(), record.Session, 42)
	require(t, err)
	record.ServerPID = 42
	assertEqual(t, confirmed, record)
	_, err = f.local.ConfirmRunSession(t.Context(), record.Session, -1)
	assertError(t, err, ErrInvalid)
	f.removable(t, f.local, ErrRunBusy)

	f.end(t, record)
	_, err = f.local.ConfirmRunSession(t.Context(), record.Session, 42)
	assertError(t, err, ErrNotFound)
	f.removable(t, f.local, nil)
	expectEligibility(t, f.local.Eligibility(nil), f.task, EligibilityReady)
	// The conversation opens again, and once that ended the card runs.
	f.end(t, f.open(t))
	second := f.again(t)

	// One session holds the whole card, and only its own run's workspace.
	record = f.open(t)
	_, err = f.local.RecordRunSession(t.Context(), f.draft(second.RunID), f.task.Revision)
	assertError(t, err, ErrRunBusy)
	_, err = f.local.CheckRunResourceRemoval(owner, second.RunID)
	require(t, err)
	f.removable(t, f.local, ErrRunBusy)
}

func TestTask81RunSessionNeedsTheReviewedEndedRun(t *testing.T) {
	f := newRunSessionFixture(t)
	owner := f.task.ProjectID
	refused := func(run RunID, revision uint64, want error) {
		t.Helper()
		_, err := f.local.FindRunConversation(owner, f.task.ID, run, revision)
		assertError(t, err, want)
		_, err = f.local.RecordRunSession(t.Context(), f.draft(run), revision)
		assertError(t, err, want)
		open, err := f.local.OpenDispatchSessions()
		require(t, err)
		assertEqual(t, len(open), 0)
	}
	for _, bad := range []struct {
		run      RunID
		revision uint64
	}{{"run", f.task.Revision}, {f.run.RunID, 0}} {
		_, err := f.local.FindRunConversation(owner, f.task.ID, bad.run, bad.revision)
		assertError(t, err, ErrInvalid)
	}
	refused(f.run.RunID, f.task.Revision-1, ErrConflict)
	refused(RunID("run_"+strings.Repeat("1", 32)), f.task.Revision, ErrRunMissing)

	// The conversation of another card's run is not this card's.
	other, err := f.local.CreateFlowTask(f.view, NewTask{Title: "Another card"})
	require(t, err)
	claim, _, err := f.local.TriggerAutopilot(f.view, "intake", other.ID, other.Revision, "operator")
	require(t, err)
	foreign := finishRunFixture(t, f.local, claim)
	refused(foreign.RunID, f.task.Revision, ErrRunMissing)
	missing := f.draft(f.run.RunID)
	missing.TaskID = TaskID(strings.Repeat("0", 32))
	_, err = f.local.RecordRunSession(t.Context(), missing, 1)
	assertError(t, err, ErrNotFound)

	// The record names what the daemon's records say, never the caller.
	forged := f.draft(f.run.RunID)
	forged.Harness, forged.Conversation, forged.Phase, forged.Kind = "claude", strings.Repeat("f", 8)+runFixtureConversation[8:], "done", DispatchKindDispatch
	record, err := f.local.RecordRunSession(t.Context(), forged, f.task.Revision)
	require(t, err)
	assertEqual(t, []string{record.Harness, record.Conversation, string(record.Phase), record.Kind},
		[]string{"codex", runFixtureConversation, string(f.task.Phase), DispatchKindResume})
	f.end(t, record)
	for _, change := range []func(*DispatchSession){
		func(s *DispatchSession) { s.Dir = "relative" }, func(s *DispatchSession) { s.Session = "other" },
		func(s *DispatchSession) { s.Skill = "inspect" }, func(s *DispatchSession) { s.End = DispatchEndExited },
	} {
		bad := f.draft(f.run.RunID)
		change(&bad)
		_, err = f.local.RecordRunSession(t.Context(), bad, f.task.Revision)
		assertError(t, err, ErrInvalid)
	}
	// Only RecordRunSession records the session of a run.
	plain := f.draft(f.run.RunID)
	plain.Kind, plain.Harness, plain.Conversation, plain.Phase = DispatchKindResume, "codex", runFixtureConversation, f.task.Phase
	_, err = f.local.RecordDispatchSession(t.Context(), plain)
	assertError(t, err, ErrInvalid)

	// One conversation has one session, whichever card or window reopened it.
	plain.Run, plain.Session = "", "shipit-other-codex-1"
	record, err = f.local.RecordDispatchSession(t.Context(), plain)
	require(t, err)
	_, err = f.local.RecordRunSession(t.Context(), f.draft(f.run.RunID), f.task.Revision)
	assertError(t, err, ErrRunBusy)
	f.end(t, record)
	record = f.open(t)
	_, err = f.local.RecordDispatchSession(t.Context(), plain)
	assertError(t, err, ErrRunBusy)
	f.end(t, record)

	// A run that starts after the review owns the card; a prepared one is
	// refused at its launch instead.
	claim, _, err = f.local.TriggerAutopilot(f.view, "intake", f.task.ID, f.task.Revision, "operator")
	require(t, err)
	f.end(t, f.open(t))
	run, bundle := readyHarnessRun(t, f.local, claim)
	record = f.open(t)
	_, _, err = f.local.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, "codex", nil)
	assertError(t, err, ErrConflict)
	f.end(t, record)
	_, _, err = f.local.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, "codex", nil)
	require(t, err)
	current, err := f.local.GetTask(owner, f.task.ID)
	require(t, err)
	refused(f.run.RunID, current.Revision, ErrRunBusy)
}

// Every pair of writers that depend on the hold is ordered by the committed
// records: the later one finds what it read changed.
func TestTask81RunSessionRacesResolveInTheStore(t *testing.T) {
	// during runs once between a writer's reads and its commit.
	during := func(f *runSessionFixture, work func()) *Local {
		return NewLocal(f.db, func() time.Time {
			if work != nil {
				do := work
				work = nil
				do()
			}
			return fixtureTime
		})
	}
	removal := func(f *runSessionFixture, local *Local) error {
		_, err := local.AdvanceRunResources(f.run.ProjectID, f.run.RunID, f.run.ResourceRevision, ResourcesRemoving, resourceFixtureProof())
		return err
	}
	admission := func(f *runSessionFixture, local *Local) error {
		_, _, err := local.TriggerAutopilot(f.view, "intake", f.task.ID, f.task.Revision, "operator")
		return err
	}
	for name, writer := range map[string]func(*runSessionFixture, *Local) error{"removal": removal, "admission": admission} {
		t.Run("open during "+name, func(t *testing.T) {
			f := newRunSessionFixture(t)
			opened := false
			assertError(t, writer(f, during(f, func() { f.open(t); opened = true })), ErrConflict)
			assertEqual(t, opened, true)
			open, err := f.local.OpenDispatchSessions()
			require(t, err)
			assertEqual(t, len(open), 1)
		})
		t.Run("reopen during "+name, func(t *testing.T) {
			// The card has a pointer already: the ended record behind it
			// changes nothing until another session opens.
			f := newRunSessionFixture(t)
			f.end(t, f.open(t))
			later := NewLocal(f.db, func() time.Time { return fixtureTime.Add(time.Second) })
			assertError(t, writer(f, during(f, func() {
				_, err := later.RecordRunSession(t.Context(), f.draft(f.run.RunID), f.task.Revision)
				require(t, err)
			})), ErrConflict)
		})
	}
	t.Run("open after removal began", func(t *testing.T) {
		f := newRunSessionFixture(t)
		_, err := during(f, func() { require(t, removal(f, f.local)) }).RecordRunSession(t.Context(), f.draft(f.run.RunID), f.task.Revision)
		assertError(t, err, ErrRunWorkspace)
	})
	t.Run("open after the card changed", func(t *testing.T) {
		f := newRunSessionFixture(t)
		_, err := during(f, func() { editEligibilityTask(t, f.local, f.task) }).RecordRunSession(t.Context(), f.draft(f.run.RunID), f.task.Revision)
		assertError(t, err, ErrConflict)
	})
	t.Run("two opens", func(t *testing.T) {
		f := newRunSessionFixture(t)
		_, err := during(f, func() { f.open(t) }).RecordRunSession(t.Context(), f.draft(f.run.RunID), f.task.Revision)
		assertError(t, err, ErrRunBusy)
	})
}

// A record of the held card that cannot be read holds it.
func TestTask81DamagedRunSessionFailsClosed(t *testing.T) {
	for name, damage := range map[string]func(*testing.T, *runSessionFixture, DispatchSession){
		"pointer to nothing": func(t *testing.T, f *runSessionFixture, _ DispatchSession) {
			overwriteHistory(t, f.db, dispatchSessionRun, reservationActiveKey(f.task.ProjectID, f.task.ID), []byte("missing"))
		},
		"open index": func(t *testing.T, f *runSessionFixture, record DispatchSession) {
			f.end(t, record)
			overwriteHistory(t, f.db, dispatchSessionOpen, "shipit-other-codex-1", []byte("{}"))
			_, err := f.local.RecordRunSession(t.Context(), f.draft(f.run.RunID), f.task.Revision)
			assertError(t, err, store.ErrCorrupt)
			overwriteHistory(t, f.db, dispatchSessionRun, reservationActiveKey(f.task.ProjectID, f.task.ID), []byte("missing"))
		},
		"record": func(t *testing.T, f *runSessionFixture, record DispatchSession) {
			overwriteHistory(t, f.db, dispatchSessionNamespace(record.ProjectID), record.key(), []byte("{}"))
		},
		"another card's record": func(t *testing.T, f *runSessionFixture, _ DispatchSession) {
			other, err := f.local.CreateFlowTask(f.view, NewTask{Title: "Another card"})
			require(t, err)
			record, err := f.local.RecordDispatchSession(t.Context(), DispatchSession{Session: "shipit-other-codex-1", ProjectID: other.ProjectID, TaskID: other.ID,
				Harness: "codex", Kind: DispatchKindResume, Conversation: "11111111-1111-4111-8111-111111111111", Phase: other.Phase, Dir: "/synthetic"})
			require(t, err)
			overwriteHistory(t, f.db, dispatchSessionRun, reservationActiveKey(f.task.ProjectID, f.task.ID), []byte(record.key()))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRunSessionFixture(t)
			damage(t, f, f.open(t))
			f.removable(t, f.local, store.ErrCorrupt)
			_, _, err := f.local.TriggerAutopilot(f.view, "intake", f.task.ID, f.task.Revision, "operator")
			assertError(t, err, store.ErrCorrupt)
			_, err = f.local.Eligibility(nil).InspectTask(f.task.ProjectID, f.task.ID)
			assertError(t, err, store.ErrCorrupt)
			_, err = f.local.RecordRunSession(t.Context(), f.draft(f.run.RunID), f.task.Revision)
			assertError(t, err, store.ErrCorrupt)
		})
	}
	t.Run("claim", func(t *testing.T) {
		f := newRunSessionFixture(t)
		overwriteHistory(t, f.db, reservationHeadNamespace, reservationHeadKey, []byte("{}"))
		_, err := f.local.FindRunConversation(f.task.ProjectID, f.task.ID, f.run.RunID, f.task.Revision)
		assertError(t, err, store.ErrCorrupt)
	})
}

// Rows of the native sessions Shipit no longer has stay as they are and
// hold nothing: the daemon that owned each terminal has stopped, and a
// process that outlived it is found in the checkout, not in the row.
func TestTask81OldNativeSessionsHoldNothing(t *testing.T) {
	reader, err := gzip.NewReader(bytes.NewReader(nativeSessionDatabase))
	require(t, err)
	data, err := io.ReadAll(reader)
	require(t, err)
	path := filepath.Join(t.TempDir(), "sessions.db")
	require(t, os.WriteFile(path, data, 0o600))
	db := openFixture(t, path)
	before := readRawDatabase(t, db)
	assertEqual(t, len(before.records[oldNativeSessions]), 5)
	assertEqual(t, len(before.records[oldNativeLeases]), 3)

	local := NewLocal(db, func() time.Time { return fixtureTime })
	owner := projectID(65)
	require(t, local.RecoverInterruptedExecutions(t.Context()))
	_, _, view, _ := triggerFixture(t, `,"retries":0`)
	view, err = local.ObserveAutopilots(t.Context(), FlowView{ProjectID: owner, Source: "user", Definition: view.Definition}, "", 0)
	require(t, err)
	tasks, err := local.ListTasks(owner, PageRequest{})
	require(t, err)
	assertEqual(t, len(tasks.Items), 5)
	for _, task := range tasks.Items {
		t.Run(task.Title, func(t *testing.T) {
			runs, err := local.GetTaskRuns(owner, task.ID)
			require(t, err)
			if !runs.Valid() || len(runs.Candidates) != 1 || runs.CandidateDetails[runs.Candidates[0]].Reason != "exited without a task report" {
				t.Fatalf("the run of the old session changed: %+v", runs)
			}
			run := runs.Candidates[0]
			expectEligibility(t, local.Eligibility(nil), task, EligibilityReady)
			f := &runSessionFixture{local: local, db: db, view: view, task: task, run: endedRun{owner, task.ID, run, 2}}
			f.removable(t, local, nil)
			f.end(t, f.open(t))
			claim, _, err := local.TriggerAutopilot(view, "intake", task.ID, task.Revision, "operator")
			require(t, err)
			_, err = local.Reservations(reservationSettings(t, "")).Release(owner, claim.ID, claim.Revision, "fixture")
			require(t, err)
			removing, err := local.AdvanceRunResources(owner, run, 2, ResourcesRemoving, resourceFixtureProof())
			require(t, err)
			_, err = local.AdvanceRunResources(owner, run, removing.Revision, ResourcesReleased, resourceFixtureProof())
			require(t, err)
		})
	}
	after := readRawDatabase(t, db)
	for _, namespace := range []string{oldNativeSessions, oldNativeLeases} {
		assertEqual(t, after.records[namespace], before.records[namespace])
	}
	assertEqual(t, after.events[:len(before.events)], before.events)
}

// Task 81 review, F1. The session that a reply calls lost is an open one
// that reopened a run of the same task.
func TestTask81TaskRunsNameOnlyALostSessionOfTheTask(t *testing.T) {
	f := newRunSessionFixture(t)
	record := f.open(t)
	runs, err := f.local.GetTaskRuns(f.task.ProjectID, f.task.ID)
	require(t, err)
	if runs.Lost != nil || !runs.Valid() {
		t.Fatalf("the records alone say that a session is lost: %+v", runs)
	}
	runs.Lost = &record
	if !runs.Valid() {
		t.Fatalf("a lost session was refused: %+v", record)
	}
	for name, change := range map[string]func(*DispatchSession){
		"invalid":         func(s *DispatchSession) { s.Session = "other" },
		"ended":           func(s *DispatchSession) { s.End, s.EndedAt = DispatchEndExited, s.StartedAt },
		"without a run":   func(s *DispatchSession) { s.Run = "" },
		"another project": func(s *DispatchSession) { s.ProjectID = projectID(66) },
		"another task":    func(s *DispatchSession) { s.TaskID = TaskID(strings.Repeat("0", 32)) },
	} {
		changed := record
		change(&changed)
		if runs.Lost = &changed; runs.Valid() {
			t.Errorf("%s: accepted %+v", name, changed)
		}
	}
}
