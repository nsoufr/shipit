package tracking

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const (
	fixtureClaims = "execution.reservations."
	fixtureActive = "execution.reservations.active"
	fixtureHead   = "execution.reservations.head"
	fixtureAudit  = "execution.reservations"
)

func reservationSettings(t *testing.T, document string) config.Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if document != "" {
		require(t, os.WriteFile(path, []byte(document), 0o600))
	}
	cfg, err := config.Load(path)
	require(t, err)
	return cfg
}

func enableReservations(t *testing.T, backend *Local, owner project.ID) {
	t.Helper()
	createProject(t, backend, owner)
	_, err := backend.EnableProjectExecution(owner, 0, "test operator")
	require(t, err)
}

func takeReservation(t *testing.T, ledger *Reservations, task Task) Reservation {
	t.Helper()
	claim, err := ledger.Reserve(task.ProjectID, task.ID, task.Revision)
	require(t, err)
	return claim
}

type stampedReservation struct {
	Kind string `json:"kind"`
	Reservation
}

func reservationEvents(t *testing.T, db *store.Store) []stampedReservation {
	t.Helper()
	var records []stampedReservation
	for _, event := range inboxEvents(t, db) {
		if event.Namespace == fixtureAudit {
			var record stampedReservation
			require(t, json.Unmarshal(event.Data, &record))
			records = append(records, record)
		}
	}
	return records
}

func TestReservationValidationAndWorkflowBoundary(t *testing.T) {
	backend, db := backendFixture(t)
	cfg := reservationSettings(t, "")
	ledger := backend.Reservations(cfg)
	owner, other := projectID(1), projectID(2)
	createProject(t, backend, owner)
	enableReservations(t, backend, other)
	task := createTask(t, backend, owner)

	_, err := ledger.Reserve(owner, task.ID, task.Revision)
	assertError(t, err, ErrConflict)
	_, err = backend.EnableProjectExecution(owner, 0, "test operator")
	require(t, err)
	for _, tc := range []struct {
		owner project.ID
		id    TaskID
		rev   uint64
		want  error
	}{
		{"bad", task.ID, 1, ErrInvalid},
		{owner, "bad", 1, ErrInvalid},
		{owner, task.ID, 0, ErrInvalid},
		{owner, task.ID, 2, ErrConflict},
		{other, task.ID, 1, ErrNotFound},
		{projectID(3), task.ID, 1, ErrNotFound},
	} {
		_, err := ledger.Reserve(tc.owner, tc.id, tc.rev)
		assertError(t, err, tc.want)
	}
	_, err = backend.Reservations(config.Config{}).Reserve(owner, task.ID, task.Revision)
	assertError(t, err, ErrInvalid)
	_, err = ledger.ActiveForTask(owner, task.ID)
	assertError(t, err, ErrNotFound)
	_, err = ledger.ActiveForTask("bad", task.ID)
	assertError(t, err, ErrInvalid)
	_, err = ledger.ActiveForTask(owner, "bad")
	assertError(t, err, ErrInvalid)
	_, err = ledger.ActiveForTask(other, task.ID)
	assertError(t, err, ErrNotFound)
	_, err = ledger.List(projectID(3), PageRequest{})
	assertError(t, err, ErrNotFound)
	_, err = ledger.List(owner, PageRequest{Limit: MaxPageSize + 1})
	assertError(t, err, ErrInvalid)
	_, err = ledger.List(owner, PageRequest{Cursor: "broken"})
	assertError(t, err, ErrInvalid)

	waiting := shape(t, backend, createTask(t, backend, owner))
	_, err = ledger.Reserve(owner, waiting.ID, waiting.Revision)
	assertError(t, err, ErrConflict)
	stopped, _, err := backend.RecordHumanDecision(owner, waiting.ID, waiting.Revision, DecisionInput{Action: Stop, Actor: "fixture"})
	require(t, err)
	_, err = ledger.Reserve(owner, stopped.ID, stopped.Revision)
	assertError(t, err, ErrConflict)
	assertEqual(t, len(reservationEvents(t, db)), 0)

	claim := takeReservation(t, ledger, task)
	assertEqual(t, claim, Reservation{
		ID: claim.ID, ProjectID: owner, TaskID: task.ID, TaskRevision: task.Revision, Revision: 1, ReservedAt: fixtureTime,
	})
	if claim.ID == "" {
		t.Fatal("reservation has no identity")
	}
	_, err = ledger.Reserve(owner, task.ID, task.Revision)
	assertError(t, err, ErrConflict)
	got, err := backend.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, got, task)
	_, err = backend.TransitionTask(owner, task.ID, task.Revision, StartBuild, PRRevision{})
	assertError(t, err, ErrTransition)
	decisions, err := backend.ListTaskDecisions(owner, task.ID, PageRequest{})
	require(t, err)
	assertEqual(t, len(decisions.Items), 0)
	assertEqual(t, reservationEvents(t, db), []stampedReservation{{"reserved", claim}})
}

func TestReservationDefaultCapacityAndUnlimitedGlobal(t *testing.T) {
	backend, db := backendFixture(t)
	settings := reservationSettings(t, "")
	ledger := backend.Reservations(settings)
	first, second := projectID(1), projectID(2)
	enableReservations(t, backend, first)
	enableReservations(t, backend, second)
	for range 23 {
		createTask(t, backend, first)
	}
	_ = shape(t, backend, createTask(t, backend, second))
	var claims []Reservation
	for _, owner := range []project.ID{first, second} {
		for range 20 {
			claims = append(claims, takeReservation(t, ledger, createTask(t, backend, owner)))
		}
		extra := createTask(t, backend, owner)
		_, err := ledger.Reserve(owner, extra.ID, extra.Revision)
		assertError(t, err, ErrReservationCapacity)
	}
	_, err := ledger.Release(first, claims[0].ID, 1, "release fixture")
	require(t, err)
	takeReservation(t, ledger, createTask(t, backend, first))
	assertEqual(t, len(reservationEvents(t, db)), 42)
}

func TestReservationLimitsReduceWithoutEvicting(t *testing.T) {
	backend, db := backendFixture(t)
	owner, other := projectID(1), projectID(2)
	enableReservations(t, backend, owner)
	enableReservations(t, backend, other)
	loaded := reservationSettings(t, fmt.Sprintf(`{"version":1,"backend":"todoist","project_concurrency":1,"global_concurrency":3,"projects":{%q:{"concurrency":2}}}`, owner))
	ledger := backend.Reservations(loaded)
	first := takeReservation(t, ledger, createTask(t, backend, owner))
	second := takeReservation(t, ledger, createTask(t, backend, owner))
	_, err := ledger.Reserve(owner, createTask(t, backend, owner).ID, 1)
	assertError(t, err, ErrReservationCapacity)
	third := takeReservation(t, ledger, createTask(t, backend, other))
	_, err = ledger.Reserve(other, createTask(t, backend, other).ID, 1)
	assertError(t, err, ErrReservationCapacity)

	reduced := backend.Reservations(reservationSettings(t, `{"version":1,"project_concurrency":1,"global_concurrency":1}`))
	_, err = reduced.Reserve(other, createTask(t, backend, other).ID, 1)
	assertError(t, err, ErrReservationCapacity)
	_, err = backend.PauseProjectExecution(owner, 1, "maintenance")
	require(t, err)
	for _, claim := range []Reservation{first, second, third} {
		got, err := reduced.ActiveForTask(claim.ProjectID, claim.TaskID)
		require(t, err)
		assertEqual(t, got, claim)
		_, err = reduced.Release(claim.ProjectID, claim.ID, claim.Revision, "operator")
		require(t, err)
	}
	next := createTask(t, backend, other)
	takeReservation(t, reduced, next)
	assertEqual(t, len(reservationEvents(t, db)), 7)
}

func TestReservationHistoryReopenAndOldRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reservations.db")
	db := openFixture(t, path)
	zone := time.FixedZone("fixture", -3*60*60)
	at := fixtureTime.In(zone)
	backend := NewLocal(db, func() time.Time { return at })
	settings := reservationSettings(t, "")
	ledger := backend.Reservations(settings)
	owner, other := projectID(1), projectID(2)
	enableReservations(t, backend, owner)
	enableReservations(t, backend, other)
	task := createTask(t, backend, owner)
	first := takeReservation(t, ledger, task)
	assertEqual(t, first.ReservedAt, fixtureTime)
	require(t, db.Close())

	db = openFixture(t, path)
	backend = NewLocal(db, func() time.Time { return at.Add(-time.Hour) })
	ledger = backend.Reservations(settings)
	got, err := ledger.ActiveForTask(owner, task.ID)
	require(t, err)
	assertEqual(t, got, first)
	for _, tc := range []struct {
		owner project.ID
		id    ClaimID
		rev   uint64
		actor string
		want  error
	}{
		{"bad", first.ID, 1, "fixture", ErrInvalid},
		{owner, "bad", 1, "fixture", ErrInvalid},
		{owner, first.ID, 0, "fixture", ErrInvalid},
		{owner, first.ID, 1, " ", ErrInvalid},
		{other, first.ID, 1, "fixture", ErrNotFound},
		{owner, first.ID, 2, "fixture", ErrConflict},
	} {
		_, err := ledger.Release(tc.owner, tc.id, tc.rev, tc.actor)
		assertError(t, err, tc.want)
	}
	released, err := ledger.Release(owner, first.ID, 1, "first operator")
	require(t, err)
	want := first
	want.Revision, want.ReleasedAt, want.ReleasedBy = 2, first.ReservedAt, "first operator"
	assertEqual(t, released, want)
	_, err = ledger.ActiveForTask(owner, task.ID)
	assertError(t, err, ErrNotFound)

	task, err = backend.UpdateTask(owner, task.ID, task.Revision, TaskDraft{Title: "Edited after first release"})
	require(t, err)
	second := takeReservation(t, ledger, task)
	if second.ID == first.ID {
		t.Fatal("reservation identity reused")
	}
	assertEqual(t, second.TaskRevision, task.Revision)
	assertEqual(t, second.ReservedAt, first.ReservedAt)
	takeReservation(t, ledger, createTask(t, backend, other))
	readOnly := NewLocal(db, func() time.Time {
		t.Fatal("history, stale release and current-revision replay consulted the clock")
		return time.Time{}
	}).Reservations(settings)
	_, err = readOnly.Release(owner, first.ID, 1, "stale")
	assertError(t, err, ErrConflict)
	replayed, err := readOnly.Release(owner, first.ID, 2, "repeat from different actor")
	require(t, err)
	assertEqual(t, replayed, released)
	got, err = readOnly.ActiveForTask(owner, task.ID)
	require(t, err)
	assertEqual(t, got, second)
	page, err := readOnly.List(owner, PageRequest{Limit: 1})
	require(t, err)
	ordered := []Reservation{released, second}
	slices.SortFunc(ordered, func(left, right Reservation) int { return strings.Compare(string(left.ID), string(right.ID)) })
	assertEqual(t, page.Items, ordered[:1])
	if page.NextCursor == "" {
		t.Fatal("missing history continuation")
	}
	_, err = readOnly.List(other, PageRequest{Cursor: page.NextCursor})
	assertError(t, err, ErrInvalid)
	page, err = readOnly.List(owner, PageRequest{Cursor: page.NextCursor})
	require(t, err)
	assertEqual(t, page, Page[Reservation]{Items: ordered[1:]})
	history := reservationEvents(t, db)
	assertEqual(t, history[:3], []stampedReservation{{"reserved", first}, {"released", released}, {"reserved", second}})
	assertEqual(t, len(history), 4)
	gotTask, err := backend.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, gotTask, task)
}

func TestReservationCompetingWrappers(t *testing.T) {
	for _, scope := range []string{"same task", "same project", "different projects", "double release", "capacity ABA"} {
		t.Run(scope, func(t *testing.T) {
			backend, db := backendFixture(t)
			first, second := projectID(1), projectID(2)
			enableReservations(t, backend, first)
			enableReservations(t, backend, second)
			settings := reservationSettings(t, `{"version":1,"project_concurrency":1,"global_concurrency":1}`)
			ledger := backend.Reservations(settings)
			task := createTask(t, backend, first)
			other := task
			if scope == "same project" || scope == "capacity ABA" {
				other = createTask(t, backend, first)
			}
			if scope == "different projects" {
				other = createTask(t, backend, second)
			}
			var initial Reservation
			if scope == "double release" {
				initial = takeReservation(t, ledger, task)
			}

			arrived, resume := make(chan struct{}), make(chan struct{})
			defer closeIfOpen(resume)
			waiting := NewLocal(db, func() time.Time {
				close(arrived)
				<-resume
				return fixtureTime
			}).Reservations(settings)
			type outcome struct {
				claim Reservation
				err   error
			}
			result := make(chan outcome, 1)
			go func() {
				var got outcome
				if scope == "double release" {
					got.claim, got.err = waiting.Release(first, initial.ID, initial.Revision, "loser")
				} else {
					got.claim, got.err = waiting.Reserve(task.ProjectID, task.ID, task.Revision)
				}
				result <- got
			}()
			select {
			case <-arrived:
			case got := <-result:
				t.Fatalf("operation returned before commit window: %+v", got)
			case <-time.After(3 * time.Second):
				t.Fatal("operation did not reach the commit window")
			}
			if scope == "double release" {
				_, err := ledger.Release(first, initial.ID, initial.Revision, "winner")
				require(t, err)
				takeReservation(t, ledger, task)
			} else {
				winner := takeReservation(t, ledger, other)
				if scope == "capacity ABA" {
					_, err := ledger.Release(winner.ProjectID, winner.ID, winner.Revision, "winner")
					require(t, err)
				}
			}
			before := inboxEvents(t, db)
			close(resume)
			failed := <-result
			assertError(t, failed.err, ErrConflict)
			assertEqual(t, failed.claim, Reservation{})
			assertEqual(t, inboxEvents(t, db), before)
			if scope == "double release" {
				got, err := ledger.ActiveForTask(first, task.ID)
				require(t, err)
				if got.ID == initial.ID {
					t.Fatal("old claim still active")
				}
			}
		})
	}
}

func TestReservationObservesTaskAndControlCAS(t *testing.T) {
	for _, change := range []string{"task edit", "pause", "pause and re-enable", "project edit"} {
		t.Run(change, func(t *testing.T) {
			backend, db := backendFixture(t)
			owner := projectID(1)
			enableReservations(t, backend, owner)
			task := createTask(t, backend, owner)
			settings := reservationSettings(t, "")
			ledger := NewLocal(db, func() time.Time {
				switch change {
				case "task edit":
					_, err := backend.UpdateTask(owner, task.ID, task.Revision, TaskDraft{Title: "Current title"})
					require(t, err)
				case "pause", "pause and re-enable":
					paused, err := backend.PauseProjectExecution(owner, 1, "operator")
					require(t, err)
					if change == "pause and re-enable" {
						_, err = backend.EnableProjectExecution(owner, paused.Revision, "operator")
						require(t, err)
					}
				case "project edit":
					_, err := backend.UpdateProject(owner, 1, ProjectDraft{Name: "New project title"})
					require(t, err)
				}
				return fixtureTime
			}).Reservations(settings)
			failed, err := ledger.Reserve(owner, task.ID, task.Revision)
			assertError(t, err, ErrConflict)
			assertEqual(t, failed, Reservation{})
			assertEqual(t, len(reservationEvents(t, db)), 0)
			_, err = ledger.ActiveForTask(owner, task.ID)
			assertError(t, err, ErrNotFound)
		})
	}
}

func TestReservationClockAndStoreFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reservation.db")
	db := openFixture(t, path)
	backend := NewLocal(db, func() time.Time { return fixtureTime })
	cfg := reservationSettings(t, "")
	owner := projectID(1)
	enableReservations(t, backend, owner)
	task := createTask(t, backend, owner)
	ledger := backend.Reservations(cfg)
	for _, at := range []time.Time{{}, time.Date(0, 12, 31, 0, 0, 0, 0, time.UTC), time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)} {
		invalid := NewLocal(db, func() time.Time { return at }).Reservations(cfg)
		_, err := invalid.Reserve(owner, task.ID, task.Revision)
		assertError(t, err, ErrInvalid)
	}
	backward := NewLocal(db, func() time.Time { return fixtureTime.Add(-time.Hour) }).Reservations(cfg)
	claim := takeReservation(t, backward, task)
	assertEqual(t, claim.ReservedAt, fixtureTime)
	invalid := NewLocal(db, func() time.Time { return time.Time{} }).Reservations(cfg)
	_, err := invalid.Release(owner, claim.ID, 1, "operator")
	assertError(t, err, ErrInvalid)
	before := inboxEvents(t, db)
	broken := NewLocal(db, func() time.Time {
		require(t, db.Close())
		return fixtureTime
	}).Reservations(cfg)
	_, err = broken.Release(owner, claim.ID, claim.Revision, "operator")
	assertError(t, err, store.ErrClosed)
	_, err = ledger.ActiveForTask(owner, task.ID)
	assertError(t, err, store.ErrClosed)
	_, err = ledger.List(owner, PageRequest{})
	assertError(t, err, store.ErrClosed)
	_, err = ledger.Reserve(owner, task.ID, task.Revision)
	assertError(t, err, store.ErrClosed)

	db = openFixture(t, path)
	ledger = NewLocal(db, func() time.Time { return fixtureTime.Add(time.Minute) }).Reservations(cfg)
	got, err := ledger.ActiveForTask(owner, task.ID)
	require(t, err)
	assertEqual(t, got, claim)
	assertEqual(t, inboxEvents(t, db), before)
	released, err := ledger.Release(owner, claim.ID, 1, "operator")
	require(t, err)
	assertEqual(t, released.ReleasedAt, fixtureTime.Add(time.Minute))
}

func TestReservationRejectsObservedCorruption(t *testing.T) {
	for _, scenario := range []string{
		"malformed head", "missing head", "missing count", "null count", "mismatching count",
		"count parity", "undercounted index", "foreign index", "bad index key", "bad index value", "dangling index",
		"missing index", "foreign claim", "bad reserved time", "bad release time", "invalid revision",
		"unexpected release metadata", "missing task", "task revision regression", "bad task",
		"missing project", "clock head before reservation", "unexpected claim field",
	} {
		t.Run(scenario, func(t *testing.T) {
			backend, db := backendFixture(t)
			cfg := reservationSettings(t, "")
			ledger := backend.Reservations(cfg)
			owner, other := projectID(1), projectID(2)
			enableReservations(t, backend, owner)
			enableReservations(t, backend, other)
			task := createTask(t, backend, owner)
			edit, err := backend.UpdateTask(owner, task.ID, task.Revision, TaskDraft{Title: "changed"})
			require(t, err)
			claim := takeReservation(t, ledger, edit)
			extra := createTask(t, backend, other)
			head, err := db.Get(fixtureHead, "global")
			require(t, err)
			raw, err := db.Get(fixtureClaims+string(owner), string(claim.ID))
			require(t, err)
			if len(head) == 0 || len(raw) == 0 {
				t.Fatal("missing fixture head or claim")
			}
			headChange := store.Change{Namespace: fixtureHead, Key: "global", Value: head}
			indexChange := store.Change{Namespace: fixtureActive, Key: string(owner) + "/" + string(task.ID), Value: []byte(claim.ID)}
			claimChange := store.Change{Namespace: fixtureClaims + string(owner), Key: string(claim.ID), Value: raw}
			taskChange := store.Change{Namespace: taskNamespace(owner), Key: string(task.ID)}
			mutations := []store.Change{}
			switch scenario {
			case "malformed head":
				headChange.Value = []byte("null")
			case "missing head":
				headChange.Delete = true
			case "missing count":
				headChange.Value = []byte(strings.Replace(string(head), `"active":1,`, "", 1))
			case "null count":
				headChange.Value = []byte(strings.Replace(string(head), `"active":1`, `"active":null`, 1))
			case "mismatching count":
				headChange.Value = []byte(strings.NewReplacer(`"active":1`, `"active":3`, `"generation":1`, `"generation":3`).Replace(string(head)))
			case "undercounted index":
				headChange.Value = []byte(strings.NewReplacer(`"active":1`, `"active":0`, `"generation":1`, `"generation":2`).Replace(string(head)))
			case "count parity":
				headChange.Value = []byte(strings.Replace(string(head), `"generation":1`, `"generation":2`, 1))
			case "foreign index":
				indexChange.Value = []byte(taskID(198))
			case "bad index key":
				mutations = append(mutations, store.Change{Namespace: indexChange.Namespace, Key: indexChange.Key, Delete: true})
				indexChange.Key = "malformed"
			case "bad index value":
				indexChange.Value = []byte("malformed")
			case "dangling index":
				claimChange.Delete = true
			case "missing index":
				indexChange.Delete = true
			case "foreign claim":
				claimChange.Value = []byte(strings.Replace(string(raw), string(owner), string(other), 1))
			case "bad reserved time":
				claimChange.Value = []byte(strings.Replace(string(raw), ".000000006Z", ".0000000061Z", 1))
			case "bad release time":
				claimChange.Value = []byte(strings.NewReplacer(
					`"kind":"reserved"`, `"kind":"released"`,
					`"revision":1,`, `"revision":2,"released_at":"2026-01-02T03:04:05+00:00","released_by":"test",`,
				).Replace(string(raw)))
			case "invalid revision":
				claimChange.Value = []byte(strings.Replace(string(raw), `"revision":1`, `"revision":3`, 1))
			case "unexpected release metadata":
				claimChange.Value = []byte(strings.Replace(string(raw), `"revision":1,`, `"revision":1,"released_by":null,`, 1))
			case "missing task":
				taskChange.Delete = true
			case "task revision regression":
				taskChange.Value, err = json.Marshal(task)
				require(t, err)
			case "bad task":
				taskChange.Value = []byte("malformed")
			case "missing project":
				mutations = append(mutations, store.Change{Namespace: projectNamespace, Key: string(owner), Delete: true})
			case "clock head before reservation":
				headChange.Value = []byte(strings.Replace(string(head), ".000000006Z", ".000000005Z", 1))
			case "unexpected claim field":
				claimChange.Value = []byte(strings.Replace(string(raw), `"revision":1,`, `"revision":1,"unknown":true,`, 1))
			}
			mutations = append(mutations, headChange, indexChange, claimChange)
			if taskChange.Delete || taskChange.Value != nil {
				mutations = append(mutations, taskChange)
			}
			require(t, db.Write(mutations, []store.NewEvent{{Namespace: "fixture"}}))
			before := inboxEvents(t, db)
			_, err = ledger.Reserve(other, extra.ID, extra.Revision)
			assertError(t, err, store.ErrCorrupt)
			assertEqual(t, inboxEvents(t, db), before)
			for _, change := range mutations[len(mutations)-3:] {
				data, err := db.Get(change.Namespace, change.Key)
				require(t, err)
				if change.Delete {
					assertEqual(t, data, []byte(nil))
				} else {
					assertEqual(t, data, change.Value)
				}
			}
		})
	}
}

func TestReservationHeadOverflow(t *testing.T) {
	backend, db := backendFixture(t)
	owner := projectID(1)
	enableReservations(t, backend, owner)
	task := createTask(t, backend, owner)
	ledger := backend.Reservations(reservationSettings(t, ""))
	claim := takeReservation(t, ledger, task)
	payload := fmt.Appendf(nil, `{"generation":%d,"active":1,"updated_at":"2026-01-02T03:04:05.000000006Z"}`, ^uint64(0))
	require(t, db.Write([]store.Change{{Namespace: fixtureHead, Key: "global", Value: payload}}, []store.NewEvent{{Namespace: "fixture"}}))
	before := inboxEvents(t, db)
	_, err := ledger.Reserve(owner, createTask(t, backend, owner).ID, 1)
	assertError(t, err, ErrConflict)
	_, err = ledger.Release(owner, claim.ID, 1, "operator")
	assertError(t, err, ErrConflict)
	events := inboxEvents(t, db)
	assertEqual(t, events[:len(before)], before)
	assertEqual(t, len(events), len(before)+1)
}

func TestReservationCapacityErrorsAreDifferentFromStaleWrites(t *testing.T) {
	if errors.Is(ErrReservationCapacity, ErrConflict) || errors.Is(ErrReservationCapacity, ErrInvalid) {
		t.Fatal("capacity error conflicts with another condition")
	}
}

func TestReservationRejectsAmbiguousTaskInputs(t *testing.T) {
	backend, db := backendFixture(t)
	owner := projectID(1)
	enableReservations(t, backend, owner)
	task := createTask(t, backend, owner)
	ledger := backend.Reservations(reservationSettings(t, ""))
	raw, err := db.Get(taskNamespace(owner), string(task.ID))
	require(t, err)
	for _, extra := range []string{
		`"ID":"not the task"`, `"PROJECT_ID":"not the project"`, `"Revision":7`,
		`"Status":"running"`, `"Phase":"build"`, `"Stopped":true`, `"stopped":null`,
	} {
		t.Run(extra, func(t *testing.T) {
			payload := fmt.Appendf(nil, "{%s,%s", extra, raw[1:])
			require(t, db.Write([]store.Change{{Namespace: taskNamespace(owner), Key: string(task.ID), Value: payload}}, []store.NewEvent{{Namespace: "fixture"}}))
			_, err := ledger.Reserve(owner, task.ID, task.Revision)
			assertError(t, err, store.ErrCorrupt)
			assertEqual(t, len(reservationEvents(t, db)), 0)
		})
	}
}

func TestReservationAcceptsLegacyQueuedTask(t *testing.T) {
	backend, db := backendFixture(t)
	owner := projectID(1)
	enableReservations(t, backend, owner)
	task := createTask(t, backend, owner)
	raw, err := db.Get(taskNamespace(owner), string(task.ID))
	require(t, err)
	payload := []byte(strings.Replace(string(raw), `,"phase":"backlog","status":"queued"`, "", 1))
	if string(payload) == string(raw) {
		t.Fatal("fixture did not remove workflow fields")
	}
	require(t, db.Write([]store.Change{{Namespace: taskNamespace(owner), Key: string(task.ID), Value: payload}}, []store.NewEvent{{Namespace: "fixture"}}))
	claim := takeReservation(t, backend.Reservations(reservationSettings(t, "")), task)
	assertEqual(t, claim.TaskRevision, task.Revision)
}

func TestReservationReleaseAfterTaskStateChanges(t *testing.T) {
	backend, db := backendFixture(t)
	owner := projectID(1)
	enableReservations(t, backend, owner)
	initial := createTask(t, backend, owner)
	ledger := backend.Reservations(reservationSettings(t, ""))
	claim := takeReservation(t, ledger, initial)
	advanced := shape(t, backend, initial)
	stopped, _, err := backend.RecordHumanDecision(owner, advanced.ID, advanced.Revision, DecisionInput{Action: Stop, Actor: "test operator"})
	require(t, err)
	_, err = backend.PauseProjectExecution(owner, 1, "test operator")
	require(t, err)
	got, err := ledger.ActiveForTask(owner, initial.ID)
	require(t, err)
	assertEqual(t, got, claim)
	released, err := ledger.Release(owner, claim.ID, claim.Revision, "test operator")
	require(t, err)
	assertEqual(t, released.TaskRevision, initial.Revision)
	unchanged, err := backend.GetTask(owner, initial.ID)
	require(t, err)
	assertEqual(t, unchanged, stopped)
	assertEqual(t, len(reservationEvents(t, db)), 2)
}

func TestReservationCapacityScanSpansActivePages(t *testing.T) {
	backend, _ := backendFixture(t)
	owner, second, third := projectID(1), projectID(2), projectID(3)
	for _, id := range []project.ID{owner, second, third} {
		enableReservations(t, backend, id)
	}
	limit := MaxPageSize + 2
	ledger := backend.Reservations(reservationSettings(t, fmt.Sprintf(`{"version":1,"project_concurrency":%d,"global_concurrency":%d}`, limit, limit+1)))
	for range limit {
		takeReservation(t, ledger, createTask(t, backend, owner))
	}
	_, err := ledger.Reserve(owner, createTask(t, backend, owner).ID, 1)
	assertError(t, err, ErrReservationCapacity)
	takeReservation(t, ledger, createTask(t, backend, second))
	_, err = ledger.Reserve(third, createTask(t, backend, third).ID, 1)
	assertError(t, err, ErrReservationCapacity)
}

func TestReservationMissingHeadAfterFinalRelease(t *testing.T) {
	backend, db := backendFixture(t)
	owner, other := projectID(1), projectID(2)
	enableReservations(t, backend, owner)
	enableReservations(t, backend, other)
	ledger := backend.Reservations(reservationSettings(t, ""))
	claim := takeReservation(t, ledger, createTask(t, backend, owner))
	_, err := ledger.Release(owner, claim.ID, claim.Revision, "operator")
	require(t, err)

	require(t, db.Write([]store.Change{{Namespace: fixtureHead, Key: "global", Delete: true}}, []store.NewEvent{{Namespace: "fixture"}}))
	task := createTask(t, backend, other)
	before := inboxEvents(t, db)
	_, err = ledger.Reserve(other, task.ID, task.Revision)
	assertError(t, err, store.ErrCorrupt)
	_, err = ledger.List(owner, PageRequest{})
	assertError(t, err, store.ErrCorrupt)
	_, err = ledger.ActiveForTask(owner, claim.TaskID)
	assertError(t, err, store.ErrCorrupt)
	_, err = ledger.Release(owner, claim.ID, 2, "operator")
	assertError(t, err, store.ErrCorrupt)
	assertEqual(t, inboxEvents(t, db), before)
}

func TestReservationInspectionAndReleaseRejectCorruptRows(t *testing.T) {
	for _, scenario := range []string{"invalid index", "time beyond head", "invalid claim", "orphaned claim", "wrong global identity owner"} {
		t.Run(scenario, func(t *testing.T) {
			backend, db := backendFixture(t)
			owner := projectID(1)
			enableReservations(t, backend, owner)
			ledger := backend.Reservations(reservationSettings(t, ""))
			claim := takeReservation(t, ledger, createTask(t, backend, owner))
			claimChange := store.Change{Namespace: fixtureClaims + string(owner), Key: string(claim.ID)}
			headChange := store.Change{Namespace: fixtureHead, Key: "global"}
			indexChange := store.Change{Namespace: fixtureActive, Key: string(owner) + "/" + string(claim.TaskID)}
			var changes []store.Change
			switch scenario {
			case "invalid index":
				indexChange.Value = []byte("malformed")
				changes = []store.Change{indexChange}
			case "time beyond head":
				headChange.Value = []byte(`{"generation":1,"active":1,"updated_at":"2026-01-02T03:04:05.000000005Z"}`)
				changes = []store.Change{headChange}
			case "invalid claim":
				claimChange.Value = []byte("malformed")
				changes = []store.Change{claimChange}
			case "wrong global identity owner":
				changes = []store.Change{{Namespace: "execution.reservations.identities", Key: string(claim.ID), Value: []byte(projectID(2))}}
			case "orphaned claim":
				headChange.Value = []byte(`{"generation":2,"active":0,"updated_at":"2026-01-02T03:04:05.000000006Z"}`)
				indexChange.Delete = true
				changes = []store.Change{headChange, indexChange}
			}
			require(t, db.Write(changes, []store.NewEvent{{Namespace: "fixture"}}))
			before := inboxEvents(t, db)
			_, err := ledger.List(owner, PageRequest{})
			assertError(t, err, store.ErrCorrupt)
			_, err = ledger.Release(owner, claim.ID, claim.Revision, "operator")
			assertError(t, err, store.ErrCorrupt)
			assertEqual(t, inboxEvents(t, db), before)
		})
	}
}

func setReservationFixtureTaskTime(t *testing.T, db *store.Store, task Task, member, stampJSON string) []byte {
	t.Helper()
	namespace, key := taskNamespace(task.ProjectID), string(task.ID)
	before, err := db.Get(namespace, key)
	require(t, err)
	var members map[string]json.RawMessage
	require(t, json.Unmarshal(before, &members))
	members[member] = json.RawMessage(stampJSON)
	after, err := json.Marshal(members)
	require(t, err)
	require(t, db.Write([]store.Change{{Namespace: namespace, Key: key, Value: after}}, []store.NewEvent{{Namespace: "fixture"}}))
	return after
}

func TestReservationRequiresLosslessTaskTimes(t *testing.T) {
	for _, member := range []string{"created_at", "updated_at"} {
		for _, tc := range []struct {
			name      string
			stampJSON string
			corrupt   bool
		}{
			{"exact", `"2026-01-02T03:04:05.000000006Z"`, false},
			{"trailing zero", `"2026-01-02T03:04:05.000000006000Z"`, false},
			{"same time with offset", `"2026-01-02T04:04:05.000000006+01:00"`, false},
			{"discarded digit", `"2026-01-02T03:04:05.0000000061Z"`, true},
			{"escaped discarded digit", `"2026-01-02T04:04:05.000000006\u0031+01:00"`, true},
		} {
			t.Run(member+"/"+tc.name, func(t *testing.T) {
				backend, db := backendFixture(t)
				owner := projectID(1)
				enableReservations(t, backend, owner)
				task := createTask(t, backend, owner)
				taskBytes := setReservationFixtureTaskTime(t, db, task, member, tc.stampJSON)
				before := inboxEvents(t, db)

				ledger := backend.Reservations(reservationSettings(t, ""))
				claim, err := ledger.Reserve(owner, task.ID, task.Revision)
				if tc.corrupt {
					assertError(t, err, store.ErrCorrupt)
					assertEqual(t, claim, Reservation{})
					assertEqual(t, inboxEvents(t, db), before)
					page, err := ledger.List(owner, PageRequest{})
					require(t, err)
					assertEqual(t, len(page.Items), 0)
				} else {
					require(t, err)
					assertEqual(t, claim.ReservedAt, fixtureTime)
					assertEqual(t, reservationEvents(t, db), []stampedReservation{{"reserved", claim}})
				}
				unchanged, err := db.Get(taskNamespace(owner), string(task.ID))
				require(t, err)
				assertEqual(t, unchanged, taskBytes)
			})
		}
	}
}

func TestReservationRejectsLossyTimeInObservedTaskReference(t *testing.T) {
	backend, db := backendFixture(t)
	first, second := projectID(1), projectID(2)
	enableReservations(t, backend, first)
	enableReservations(t, backend, second)
	task, other := createTask(t, backend, first), createTask(t, backend, second)
	ledger := backend.Reservations(reservationSettings(t, ""))
	claim := takeReservation(t, ledger, task)
	put := setReservationFixtureTaskTime(t, db, task, "created_at", `"2026-01-02T03:04:05.0000000061Z"`)
	before := inboxEvents(t, db)
	rawClaim, err := db.Get(fixtureClaims+string(first), string(claim.ID))
	require(t, err)

	_, err = ledger.ActiveForTask(first, task.ID)
	assertError(t, err, store.ErrCorrupt)
	_, err = ledger.List(first, PageRequest{})
	assertError(t, err, store.ErrCorrupt)
	_, err = ledger.Release(first, claim.ID, claim.Revision, "operator")
	assertError(t, err, store.ErrCorrupt)
	_, err = ledger.Reserve(second, other.ID, other.Revision)
	assertError(t, err, store.ErrCorrupt)
	unchanged, err := db.Get(taskNamespace(first), string(task.ID))
	require(t, err)
	assertEqual(t, unchanged, put)
	claimAfter, err := db.Get(fixtureClaims+string(first), string(claim.ID))
	require(t, err)
	assertEqual(t, claimAfter, rawClaim)
	assertEqual(t, inboxEvents(t, db), before)
}

func replaceReservationFixtureField(t *testing.T, db *store.Store, claim Reservation, field string, value any) {
	t.Helper()
	namespace, key := fixtureClaims+string(claim.ProjectID), string(claim.ID)
	raw, err := db.Get(namespace, key)
	require(t, err)
	var members map[string]json.RawMessage
	require(t, json.Unmarshal(raw, &members))
	members[field], err = json.Marshal(value)
	require(t, err)
	changed, err := json.Marshal(members)
	require(t, err)
	require(t, db.Write([]store.Change{{Namespace: namespace, Key: key, Value: changed}}, []store.NewEvent{{Namespace: "fixture"}}))
}

func TestReservationRejectsImpossibleExactTaskRevision(t *testing.T) {
	for _, change := range []string{"later edit", "running", "stopped"} {
		for _, lifecycle := range []string{"active", "released"} {
			t.Run(change+"/"+lifecycle, func(t *testing.T) {
				backend, db := backendFixture(t)
				owner, unrelated := projectID(1), projectID(2)
				enableReservations(t, backend, owner)
				enableReservations(t, backend, unrelated)
				task, other := createTask(t, backend, owner), createTask(t, backend, unrelated)
				ledger := backend.Reservations(reservationSettings(t, ""))
				claim := takeReservation(t, ledger, task)
				var err error
				if lifecycle == "released" {
					claim, err = ledger.Release(owner, claim.ID, claim.Revision, "operator")
					require(t, err)
				}

				switch change {
				case "later edit":
					later := NewLocal(db, func() time.Time { return fixtureTime.Add(time.Hour) })
					task, err = later.UpdateTask(owner, task.ID, task.Revision, TaskDraft{Title: "Updated subject"})
				case "running":
					task, err = backend.TransitionTask(owner, task.ID, task.Revision, QueueShaping, PRRevision{})
					require(t, err)
					task, err = backend.TransitionTask(owner, task.ID, task.Revision, StartShaping, PRRevision{})
				case "stopped":
					task, _, err = backend.RecordHumanDecision(owner, task.ID, task.Revision, DecisionInput{Action: Stop, Actor: "operator"})
				}
				require(t, err)
				page, err := ledger.List(owner, PageRequest{})
				require(t, err)
				assertEqual(t, page.Items, []Reservation{claim})

				replaceReservationFixtureField(t, db, claim, "task_revision", task.Revision)
				before := inboxEvents(t, db)
				t.Run("list", func(t *testing.T) {
					_, err := ledger.List(owner, PageRequest{})
					assertError(t, err, store.ErrCorrupt)
				})
				if lifecycle == "active" {
					t.Run("lookup", func(t *testing.T) {
						_, err := ledger.ActiveForTask(owner, task.ID)
						assertError(t, err, store.ErrCorrupt)
					})
					t.Run("unrelated admission", func(t *testing.T) {
						_, err := ledger.Reserve(unrelated, other.ID, other.Revision)
						assertError(t, err, store.ErrCorrupt)
					})
				}
				t.Run("release", func(t *testing.T) {
					_, err := ledger.Release(owner, claim.ID, claim.Revision, "operator")
					assertError(t, err, store.ErrCorrupt)
				})
				assertEqual(t, len(inboxEvents(t, db)), len(before))
			})
		}
	}
}

func TestReservationRejectsContradictoryObservedLifecycles(t *testing.T) {
	for _, field := range []string{"released_at", "task_revision"} {
		t.Run(field, func(t *testing.T) {
			_, db := backendFixture(t)
			at := fixtureTime
			backend := NewLocal(db, func() time.Time { return at })
			owner := projectID(1)
			enableReservations(t, backend, owner)
			task := createTask(t, backend, owner)
			settings := reservationSettings(t, "")
			ledger := backend.Reservations(settings)
			first := takeReservation(t, ledger, task)
			first, err := ledger.Release(owner, first.ID, first.Revision, "operator")
			require(t, err)
			active := takeReservation(t, ledger, task)
			assertEqual(t, active.TaskRevision, first.TaskRevision)
			assertEqual(t, active.ReservedAt, first.ReleasedAt)

			at = at.Add(2 * time.Hour)
			task, err = backend.UpdateTask(owner, task.ID, task.Revision, TaskDraft{Title: "Second revision"})
			require(t, err)
			intermediateRevision := task.Revision
			_, err = backend.UpdateTask(owner, task.ID, task.Revision, TaskDraft{Title: "Third revision"})
			require(t, err)
			takeReservation(t, ledger, createTask(t, backend, owner))

			readOnly := NewLocal(db, func() time.Time {
				t.Fatal("terminal replay or inspection consulted the clock")
				return time.Time{}
			}).Reservations(settings)
			before := inboxEvents(t, db)
			replayed, err := readOnly.Release(owner, first.ID, first.Revision, "different actor")
			require(t, err)
			assertEqual(t, replayed, first)
			page, err := readOnly.List(owner, PageRequest{})
			require(t, err)
			assertEqual(t, len(page.Items), 3)
			assertEqual(t, inboxEvents(t, db), before)

			var replacement any = active.ReservedAt.Add(time.Hour)
			if field == "task_revision" {
				replacement = intermediateRevision
			}
			replaceReservationFixtureField(t, db, first, field, replacement)
			before = inboxEvents(t, db)
			t.Run("replay", func(t *testing.T) {
				_, err := readOnly.Release(owner, first.ID, first.Revision, "different actor")
				assertError(t, err, store.ErrCorrupt)
			})
			t.Run("list", func(t *testing.T) {
				_, err := readOnly.List(owner, PageRequest{})
				assertError(t, err, store.ErrCorrupt)
			})
			_, err = readOnly.Release(owner, first.ID, 1, "stale actor")
			assertError(t, err, ErrConflict)
			got, err := readOnly.ActiveForTask(owner, task.ID)
			require(t, err)
			assertEqual(t, got, active)
			assertEqual(t, inboxEvents(t, db), before)
		})
	}
}

func setReservationFixtureHead(t *testing.T, db *store.Store, generation, active uint64) {
	t.Helper()
	payload := fmt.Appendf(nil, `{"generation":%d,"active":%d,"updated_at":%q}`, generation, active, fixtureTime.Format(time.RFC3339Nano))
	require(t, db.Write([]store.Change{{Namespace: fixtureHead, Key: "global", Value: payload}}, []store.NewEvent{{Namespace: "fixture"}}))
}

func TestReservationTerminalReplayChecksReleasedCount(t *testing.T) {
	backend, db := backendFixture(t)
	owner := projectID(1)
	enableReservations(t, backend, owner)
	task := createTask(t, backend, owner)
	settings := reservationSettings(t, "")
	ledger := backend.Reservations(settings)
	first := takeReservation(t, ledger, task)
	released, err := ledger.Release(owner, first.ID, first.Revision, "operator")
	require(t, err)
	active := takeReservation(t, ledger, task)
	assertEqual(t, active.TaskRevision, released.TaskRevision)
	assertEqual(t, active.ReservedAt, released.ReleasedAt)

	readOnly := NewLocal(db, func() time.Time {
		t.Fatal("terminal replay or inspection consulted the clock")
		return time.Time{}
	}).Reservations(settings)
	setReservationFixtureHead(t, db, ^uint64(0), 1)
	before := inboxEvents(t, db)
	replayed, err := readOnly.Release(owner, released.ID, released.Revision, "repeat")
	require(t, err)
	assertEqual(t, replayed, released)
	page, err := readOnly.List(owner, PageRequest{})
	require(t, err)
	assertEqual(t, len(page.Items), 2)
	assertEqual(t, inboxEvents(t, db), before)

	setReservationFixtureHead(t, db, 1, 1)
	before = inboxEvents(t, db)
	t.Run("replay", func(t *testing.T) {
		got, err := readOnly.Release(owner, released.ID, released.Revision, "repeat")
		assertError(t, err, store.ErrCorrupt)
		assertEqual(t, got, Reservation{})
	})
	t.Run("page", func(t *testing.T) {
		got, err := readOnly.List(owner, PageRequest{})
		assertError(t, err, store.ErrCorrupt)
		assertEqual(t, got, Page[Reservation]{})
	})
	_, err = readOnly.Release(owner, released.ID, first.Revision, "stale")
	assertError(t, err, ErrConflict)
	got, err := readOnly.ActiveForTask(owner, task.ID)
	require(t, err)
	assertEqual(t, got, active)
	assertEqual(t, inboxEvents(t, db), before)
}

func TestReservationPageChecksDistinctClaimCounts(t *testing.T) {
	for _, tc := range []struct {
		name               string
		release            bool
		generation, active uint64
	}{
		{name: "active", generation: 3, active: 1},
		{name: "released", release: true, generation: 2, active: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend, db := backendFixture(t)
			owner := projectID(1)
			enableReservations(t, backend, owner)
			ledger := backend.Reservations(reservationSettings(t, ""))
			var claims []Reservation
			for range 2 {
				claim := takeReservation(t, ledger, createTask(t, backend, owner))
				if tc.release {
					var err error
					claim, err = ledger.Release(owner, claim.ID, claim.Revision, "operator")
					require(t, err)
				}
				claims = append(claims, claim)
			}
			slices.SortFunc(claims, func(left, right Reservation) int { return strings.Compare(string(left.ID), string(right.ID)) })
			whole, err := ledger.List(owner, PageRequest{Limit: 2})
			require(t, err)
			assertEqual(t, whole, Page[Reservation]{Items: claims})

			setReservationFixtureHead(t, db, tc.generation, tc.active)
			before := inboxEvents(t, db)
			first, err := ledger.List(owner, PageRequest{Limit: 1})
			require(t, err)
			assertEqual(t, first.Items, claims[:1])
			if first.NextCursor == "" {
				t.Fatal("missing history continuation")
			}
			second, err := ledger.List(owner, PageRequest{Limit: 1, Cursor: first.NextCursor})
			require(t, err)
			assertEqual(t, second, Page[Reservation]{Items: claims[1:]})

			t.Run("two claims", func(t *testing.T) {
				got, err := ledger.List(owner, PageRequest{Limit: 2})
				assertError(t, err, store.ErrCorrupt)
				assertEqual(t, got, Page[Reservation]{})
			})
			assertEqual(t, inboxEvents(t, db), before)
		})
	}
}

func TestReservationPageCountsResolvedSuccessorsOnce(t *testing.T) {
	for _, tc := range []struct {
		name   string
		shared bool
	}{{"shared successor", true}, {"distinct successors", false}} {
		t.Run(tc.name, func(t *testing.T) {
			backend, db := backendFixture(t)
			owner := projectID(1)
			enableReservations(t, backend, owner)
			first := createTask(t, backend, owner)
			second := first
			active := uint64(1)
			if !tc.shared {
				second = createTask(t, backend, owner)
				active = 2
			}
			subjects := []Task{first, second, first}
			if !tc.shared {
				subjects = append(subjects, second)
			}

			// Ordered IDs place both released claims before their active successors.
			var claims []Reservation
			var changes []store.Change
			var events []store.NewEvent
			for i, subject := range subjects {
				claim := Reservation{ID: ClaimID(taskID(i + 1)), ProjectID: owner, TaskID: subject.ID,
					TaskRevision: subject.Revision, Revision: 1, ReservedAt: fixtureTime}
				record := stampedReservation{"reserved", claim}
				raw, err := json.Marshal(record)
				require(t, err)
				events = append(events, store.NewEvent{Namespace: fixtureAudit, Data: raw})
				if i < 2 {
					claim.Revision, claim.ReleasedAt, claim.ReleasedBy = 2, fixtureTime, "operator"
					raw, err = json.Marshal(stampedReservation{"released", claim})
					require(t, err)
					events = append(events, store.NewEvent{Namespace: fixtureAudit, Data: raw})
				} else {
					changes = append(changes, store.Change{Namespace: fixtureActive,
						Key: string(owner) + "/" + string(subject.ID), Value: []byte(claim.ID)})
				}
				claims = append(claims, claim)
				changes = append(changes,
					store.Change{Namespace: fixtureClaims + string(owner), Key: string(claim.ID), Value: raw},
					store.Change{Namespace: "execution.reservations.identities", Key: string(claim.ID), Value: []byte(owner)},
				)
			}
			changes = append(changes, store.Change{Namespace: fixtureHead, Key: "format", Value: []byte("1")})
			require(t, db.Write(changes, events))
			setReservationFixtureHead(t, db, 4+active, active)

			ledger := backend.Reservations(reservationSettings(t, ""))
			page, err := ledger.List(owner, PageRequest{Limit: 2})
			require(t, err)
			assertEqual(t, page.Items, claims[:2])
			if page.NextCursor == "" {
				t.Fatal("missing successor page")
			}
			next, err := ledger.List(owner, PageRequest{Limit: 2, Cursor: page.NextCursor})
			require(t, err)
			assertEqual(t, next, Page[Reservation]{Items: claims[2:]})
			whole, err := ledger.List(owner, PageRequest{})
			require(t, err)
			assertEqual(t, whole, Page[Reservation]{Items: claims})
			if tc.shared {
				changed := replaceReservationFixtureHeadTime(t, db, fixtureTime.Add(time.Nanosecond))
				before := inboxEvents(t, db)
				t.Run("complete page with shared successor", func(t *testing.T) {
					page, err := ledger.List(owner, PageRequest{Limit: 2})
					assertError(t, err, store.ErrCorrupt)
					assertEqual(t, page, Page[Reservation]{})
					assertReservationFixtureUnchanged(t, db, changed, before)
				})
				return
			}

			// Both released rows fit, but resolving them observes two distinct active IDs.
			setReservationFixtureHead(t, db, 5, 1)
			before := inboxEvents(t, db)
			single, err := ledger.List(owner, PageRequest{Limit: 1})
			require(t, err)
			assertEqual(t, single.Items, claims[:1])
			t.Run("two resolved successors", func(t *testing.T) {
				got, err := ledger.List(owner, PageRequest{Limit: 2})
				assertError(t, err, store.ErrCorrupt)
				assertEqual(t, got, Page[Reservation]{})
			})
			assertEqual(t, inboxEvents(t, db), before)
		})
	}
}

func TestReservationPageRejectsIncompatibleReleasedClaims(t *testing.T) {
	for _, defect := range []string{"overlapping intervals", "interior zero-duration claim", "decreasing task revision"} {
		t.Run(defect, func(t *testing.T) {
			_, db := backendFixture(t)
			at := fixtureTime
			backend := NewLocal(db, func() time.Time { return at })
			owner := projectID(1)
			enableReservations(t, backend, owner)
			subject, other := createTask(t, backend, owner), createTask(t, backend, owner)
			subject, err := backend.UpdateTask(owner, subject.ID, subject.Revision, TaskDraft{Title: "Before first reservation"})
			require(t, err)
			settings := reservationSettings(t, "")
			ledger := backend.Reservations(settings)
			release := func(claim Reservation) Reservation {
				t.Helper()
				released, err := ledger.Release(owner, claim.ID, claim.Revision, "operator")
				require(t, err)
				return released
			}
			concurrent := takeReservation(t, ledger, other)
			left := takeReservation(t, ledger, subject)
			at = at.Add(time.Hour)
			left = release(left)
			point := release(takeReservation(t, ledger, subject))
			subject, err = backend.UpdateTask(owner, subject.ID, subject.Revision, TaskDraft{Title: "Edit at shared boundary"})
			require(t, err)
			nextPoint := release(takeReservation(t, ledger, subject))
			right := takeReservation(t, ledger, subject)
			at = at.Add(time.Hour)
			right, concurrent = release(right), release(concurrent)
			active := takeReservation(t, ledger, subject)

			reader := NewLocal(db, func() time.Time {
				t.Fatal("reservation inspection consulted the clock")
				return time.Time{}
			}).Reservations(settings)
			ordered := func() []Reservation {
				claims := []Reservation{left, point, nextPoint, right, concurrent, active}
				slices.SortFunc(claims, func(a, b Reservation) int { return strings.Compare(string(a.ID), string(b.ID)) })
				return claims
			}
			before := inboxEvents(t, db)
			page, err := reader.List(owner, PageRequest{})
			require(t, err)
			assertEqual(t, page, Page[Reservation]{Items: ordered()})
			assertEqual(t, inboxEvents(t, db), before)

			switch defect {
			case "overlapping intervals":
				left.ReleasedAt = right.ReservedAt.Add(time.Minute)
				replaceReservationFixtureField(t, db, left, "released_at", left.ReleasedAt)
			case "interior zero-duration claim":
				point.ReservedAt = left.ReservedAt.Add(time.Minute)
				point.ReleasedAt = point.ReservedAt
				replaceReservationFixtureField(t, db, point, "reserved_at", point.ReservedAt)
				replaceReservationFixtureField(t, db, point, "released_at", point.ReleasedAt)
			case "decreasing task revision":
				right.TaskRevision = 1
				replaceReservationFixtureField(t, db, right, "task_revision", right.TaskRevision)
			}

			before = inboxEvents(t, db)
			var cursor string
			claims := ordered()
			for i, want := range claims {
				page, err := reader.List(owner, PageRequest{Limit: 1, Cursor: cursor})
				require(t, err)
				assertEqual(t, page.Items, []Reservation{want})
				assertEqual(t, page.NextCursor == "", i == len(claims)-1)
				cursor = page.NextCursor
			}
			got, err := reader.ActiveForTask(owner, subject.ID)
			require(t, err)
			assertEqual(t, got, active)
			t.Run("combined page", func(t *testing.T) {
				page, err := reader.List(owner, PageRequest{})
				assertError(t, err, store.ErrCorrupt)
				assertEqual(t, page, Page[Reservation]{})
			})
			got, err = reader.ActiveForTask(owner, subject.ID)
			require(t, err)
			assertEqual(t, got, active)
			assertEqual(t, inboxEvents(t, db), before)
		})
	}
}

func TestReservationAdmissionChecksFirstEnable(t *testing.T) {
	for _, scenario := range []string{"before first enable", "at first enable", "after re-enable", "older claim in another project"} {
		t.Run(scenario, func(t *testing.T) {
			_, db := backendFixture(t)
			at := fixtureTime
			clockCalls := 0
			backend := NewLocal(db, func() time.Time {
				clockCalls++
				return at
			})
			owner, other := projectID(1), projectID(2)
			createProject(t, backend, owner)
			enableReservations(t, backend, other)
			first, second, next := createTask(t, backend, owner), createTask(t, backend, owner), createTask(t, backend, owner)
			ledger := backend.Reservations(reservationSettings(t, ""))
			if scenario == "older claim in another project" {
				takeReservation(t, ledger, createTask(t, backend, other))
			}
			at = at.Add(time.Hour)
			enabled, err := backend.EnableProjectExecution(owner, 0, "operator")
			require(t, err)
			firstClaim := takeReservation(t, ledger, first)
			assertEqual(t, firstClaim.ReservedAt, enabled.UpdatedAt)
			at = at.Add(time.Hour)
			// A later active claim still establishes the head time after the edit.
			takeReservation(t, ledger, second)
			if scenario == "before first enable" {
				replaceReservationFixtureField(t, db, firstClaim, "reserved_at", enabled.UpdatedAt.Add(-time.Nanosecond))
			}
			if scenario == "after re-enable" {
				at = at.Add(time.Hour)
				paused, err := backend.PauseProjectExecution(owner, enabled.Revision, "operator")
				require(t, err)
				at = at.Add(time.Hour)
				_, err = backend.EnableProjectExecution(owner, paused.Revision, "operator")
				require(t, err)
			}

			head, err := db.Get(fixtureHead, "global")
			require(t, err)
			before := inboxEvents(t, db)
			clockCalls = 0
			got, err := ledger.Reserve(owner, next.ID, next.Revision)
			if scenario == "before first enable" {
				assertError(t, err, store.ErrCorrupt)
				assertEqual(t, got, Reservation{})
				_, err = ledger.ActiveForTask(owner, next.ID)
				assertError(t, err, ErrNotFound)
				assertEqual(t, clockCalls, 0)
				assertReservationFixtureUnchanged(t, db, head, before)
				return
			}
			require(t, err)
			assertEqual(t, got.TaskID, next.ID)
			assertEqual(t, got.ReservedAt, at)
			assertEqual(t, clockCalls, 1)
			assertEqual(t, len(inboxEvents(t, db)), len(before)+1)
		})
	}
}

func replaceReservationFixtureHeadTime(t *testing.T, db *store.Store, at time.Time) []byte {
	t.Helper()
	raw, err := db.Get(fixtureHead, "global")
	require(t, err)
	var fields map[string]json.RawMessage
	require(t, json.Unmarshal(raw, &fields))
	fields["updated_at"], err = json.Marshal(at)
	require(t, err)
	changed, err := json.Marshal(fields)
	require(t, err)
	require(t, db.Write([]store.Change{{Namespace: fixtureHead, Key: "global", Value: changed}}, []store.NewEvent{{Namespace: "fixture"}}))
	return changed
}

func assertReservationFixtureUnchanged(t *testing.T, db *store.Store, head []byte, events []store.Event) {
	t.Helper()
	raw, err := db.Get(fixtureHead, "global")
	require(t, err)
	assertEqual(t, raw, head)
	assertEqual(t, inboxEvents(t, db), events)
}

func TestReservationOperationsCheckCompleteHeadTime(t *testing.T) {
	for _, tc := range []struct {
		name     string
		terminal bool
	}{
		{name: "active lookup"}, {name: "active page"}, {name: "admission"}, {name: "release"},
		{name: "terminal page", terminal: true}, {name: "terminal replay", terminal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, db := backendFixture(t)
			at := fixtureTime
			clockCalls := 0
			backend := NewLocal(db, func() time.Time {
				clockCalls++
				return at
			})
			owner := projectID(1)
			enableReservations(t, backend, owner)
			task, next := createTask(t, backend, owner), createTask(t, backend, owner)
			ledger := backend.Reservations(reservationSettings(t, ""))
			claim := takeReservation(t, ledger, task)
			if tc.terminal {
				at = at.Add(time.Hour)
				var err error
				claim, err = ledger.Release(owner, claim.ID, claim.Revision, "operator")
				require(t, err)
			}

			at = at.Add(time.Hour)
			// A later task edit is valid and provides no reservation mutation time.
			_, err := backend.UpdateTask(owner, task.ID, task.Revision, TaskDraft{Title: "Edited after the last claim mutation"})
			require(t, err)
			page, err := ledger.List(owner, PageRequest{})
			require(t, err)
			assertEqual(t, page.Items, []Reservation{claim})

			head := replaceReservationFixtureHeadTime(t, db, at)
			before := inboxEvents(t, db)
			clockCalls = 0
			var got Reservation
			page = Page[Reservation]{}
			switch tc.name {
			case "active lookup":
				got, err = ledger.ActiveForTask(owner, task.ID)
			case "active page", "terminal page":
				page, err = ledger.List(owner, PageRequest{})
			case "admission":
				got, err = ledger.Reserve(owner, next.ID, next.Revision)
			case "release", "terminal replay":
				got, err = ledger.Release(owner, claim.ID, claim.Revision, "operator")
			}
			assertError(t, err, store.ErrCorrupt)
			assertEqual(t, got, Reservation{})
			assertEqual(t, page, Page[Reservation]{})
			assertEqual(t, clockCalls, 0)
			assertReservationFixtureUnchanged(t, db, head, before)
		})
	}
}

func TestReservationTerminalReadObservesOffPageSuccessorTime(t *testing.T) {
	for _, unseenRelease := range []bool{false, true} {
		t.Run(fmt.Sprint("unseen release ", unseenRelease), func(t *testing.T) {
			_, db := backendFixture(t)
			at := fixtureTime
			backend := NewLocal(db, func() time.Time { return at })
			owner, other := projectID(1), projectID(2)
			enableReservations(t, backend, owner)
			enableReservations(t, backend, other)
			task := createTask(t, backend, owner)
			settings := reservationSettings(t, "")
			ledger := backend.Reservations(settings)
			first := takeReservation(t, ledger, task)
			at = at.Add(time.Minute)
			released, err := ledger.Release(owner, first.ID, first.Revision, "operator")
			require(t, err)
			at = at.Add(time.Minute)
			successor := takeReservation(t, ledger, task)
			request := PageRequest{Limit: 1}
			if successor.ID < released.ID {
				firstPage, err := ledger.List(owner, request)
				require(t, err)
				assertEqual(t, firstPage.Items, []Reservation{successor})
				if firstPage.NextCursor == "" {
					t.Fatal("missing cursor to the terminal row")
				}
				request.Cursor = firstPage.NextCursor
			}
			if unseenRelease {
				at = at.Add(time.Minute)
				hidden := takeReservation(t, ledger, createTask(t, backend, other))
				at = at.Add(time.Minute)
				_, err = ledger.Release(other, hidden.ID, hidden.Revision, "operator")
				require(t, err)
			}

			reader := NewLocal(db, func() time.Time {
				t.Fatal("terminal read consulted the clock")
				return time.Time{}
			}).Reservations(settings)
			page, err := reader.List(owner, request)
			require(t, err)
			assertEqual(t, page.Items, []Reservation{released})
			replayed, err := reader.Release(owner, released.ID, released.Revision, "repeat")
			require(t, err)
			assertEqual(t, replayed, released)
			if unseenRelease {
				return
			}

			head := replaceReservationFixtureHeadTime(t, db, successor.ReservedAt.Add(time.Nanosecond))
			before := inboxEvents(t, db)
			t.Run("bounded page", func(t *testing.T) {
				page, err := reader.List(owner, request)
				assertError(t, err, store.ErrCorrupt)
				assertEqual(t, page, Page[Reservation]{})
			})
			t.Run("replay", func(t *testing.T) {
				got, err := reader.Release(owner, released.ID, released.Revision, "repeat")
				assertError(t, err, store.ErrCorrupt)
				assertEqual(t, got, Reservation{})
			})
			// Lookup only sees the active row, so it still has incomplete history.
			active, err := reader.ActiveForTask(owner, task.ID)
			require(t, err)
			assertEqual(t, active, successor)
			assertReservationFixtureUnchanged(t, db, head, before)
		})
	}
}
