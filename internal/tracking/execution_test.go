package tracking

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
	bolt "go.etcd.io/bbolt"
)

func executionEvents(t *testing.T, db *store.Store) []ExecutionControl {
	t.Helper()
	var result []ExecutionControl
	for _, event := range inboxEvents(t, db) {
		if event.Namespace == executionNamespace {
			var control ExecutionControl
			require(t, json.Unmarshal(event.Data, &control))
			result = append(result, control)
		}
	}
	return result
}

func TestProjectExecutionPreservesAuditAndTaskAuthority(t *testing.T) {
	path := filepath.Join(t.TempDir(), "execution.db")
	db := openFixture(t, path)
	now := fixtureTime.In(time.FixedZone("fixture", -3*60*60))
	clockCalls := 0
	local := NewLocal(db, func() time.Time {
		clockCalls++
		return now
	})
	owner, other := projectID(1), projectID(2)
	registered := createProject(t, local, owner)
	createProject(t, local, other)
	task := shape(t, local, createTask(t, local, owner))
	calls, events := clockCalls, len(inboxEvents(t, db))
	def := ExecutionControl{ProjectID: owner, State: ExecutionPaused}
	got, err := local.GetProjectExecution(owner)
	require(t, err)
	assertEqual(t, got, def)
	got, err = local.PauseProjectExecution(owner, 0, "explicit actor")
	require(t, err)
	assertEqual(t, got, def)
	_, err = local.PauseProjectExecution(owner, 1, "explicit actor")
	assertError(t, err, ErrConflict)
	raw, err := db.Get(executionNamespace, string(owner))
	require(t, err)
	assertEqual(t, raw, []byte(nil))
	assertEqual(t, clockCalls, calls)
	assertEqual(t, len(inboxEvents(t, db)), events)

	enabled := ExecutionControl{ProjectID: owner, State: ExecutionEnabled, Revision: 1, Actor: "operator", UpdatedAt: fixtureTime}
	got, err = local.EnableProjectExecution(owner, 0, enabled.Actor)
	require(t, err)
	assertEqual(t, got, enabled)
	got, err = local.EnableProjectExecution(owner, 1, "different actor")
	require(t, err)
	assertEqual(t, got, enabled)
	_, err = local.EnableProjectExecution(owner, 0, enabled.Actor)
	assertError(t, err, ErrConflict)
	got, err = local.GetProjectExecution(other)
	require(t, err)
	assertEqual(t, got, ExecutionControl{ProjectID: other, State: ExecutionPaused})
	assertEqual(t, clockCalls, calls+1)

	now = now.Add(-time.Hour)
	paused := ExecutionControl{ProjectID: owner, State: ExecutionPaused, Revision: 2, Actor: "supervisor", UpdatedAt: enabled.UpdatedAt}
	got, err = local.PauseProjectExecution(owner, 1, paused.Actor)
	require(t, err)
	assertEqual(t, got, paused)
	assertEqual(t, len(inboxEvents(t, db)), events+2)
	assertEqual(t, executionEvents(t, db), []ExecutionControl{enabled, paused})
	require(t, db.Close())

	db = openFixture(t, path)
	local = NewLocal(db, func() time.Time {
		t.Fatal("reading or replaying execution control must not call the clock")
		return time.Time{}
	})
	got, err = local.GetProjectExecution(owner)
	require(t, err)
	assertEqual(t, got, paused)
	got, err = local.PauseProjectExecution(owner, 2, "replayed by someone else")
	require(t, err)
	assertEqual(t, got, paused)
	p, err := local.GetProject(owner)
	require(t, err)
	assertEqual(t, p, registered)
	taskAfter, err := local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, taskAfter, task)
	decisions, err := local.ListTaskDecisions(owner, task.ID, PageRequest{})
	require(t, err)
	assertEqual(t, len(decisions.Items), 0)
	assertEqual(t, executionEvents(t, db), []ExecutionControl{enabled, paused})
}

func TestProjectExecutionCASCompetesInStorage(t *testing.T) {
	original, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, original, owner)
	arrived := make(chan struct{}, 2)
	proceed := make(chan struct{})
	local := NewLocal(db, func() time.Time {
		arrived <- struct{}{}
		<-proceed
		return fixtureTime
	})
	defer closeIfOpen(proceed)
	type outcome struct {
		control ExecutionControl
		err     error
	}
	done := make(chan outcome, 2)
	for _, actor := range []string{"first", "second"} {
		go func() {
			control, err := local.EnableProjectExecution(owner, 0, actor)
			done <- outcome{control, err}
		}()
	}
	for range 2 {
		select {
		case <-arrived:
		case got := <-done:
			t.Fatalf("mutation returned before storage contention: %+v", got)
		case <-time.After(3 * time.Second):
			t.Fatal("mutations did not reach the clock")
		}
	}
	close(proceed)
	first, second := <-done, <-done
	if first.err != nil {
		first, second = second, first
	}
	require(t, first.err)
	assertError(t, second.err, ErrConflict)
	assertEqual(t, second.control, ExecutionControl{})
	current, err := original.GetProjectExecution(owner)
	require(t, err)
	assertEqual(t, current, first.control)
	assertEqual(t, current.Revision, uint64(1))
	assertEqual(t, executionEvents(t, db), []ExecutionControl{current})
}

func closeIfOpen(ch chan struct{}) {
	select {
	case <-ch:
	default:
		close(ch)
	}
}

func TestProjectExecutionAuditFailureRollsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "execution.db")
	db := openFixture(t, path)
	local := NewLocal(db, func() time.Time { return fixtureTime })
	owner := projectID(1)
	createProject(t, local, owner)
	enabled, err := local.EnableProjectExecution(owner, 0, "fixture")
	require(t, err)
	require(t, db.Close())
	raw, err := bolt.Open(path, 0600, nil)
	require(t, err)
	require(t, raw.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("events")).SetSequence(^uint64(0))
	}))
	require(t, raw.Close())
	db = openFixture(t, path)
	local = NewLocal(db, func() time.Time { return fixtureTime })
	failed, err := local.PauseProjectExecution(owner, 1, "fixture")
	assertError(t, err, store.ErrInvalid)
	assertEqual(t, failed, ExecutionControl{})
	got, err := local.GetProjectExecution(owner)
	require(t, err)
	assertEqual(t, got, enabled)
	assertEqual(t, executionEvents(t, db), []ExecutionControl{enabled})
}

func TestProjectExecutionRejectsInvalidInputReferencesAndClock(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	_, err := local.GetProjectExecution("invalid")
	assertError(t, err, ErrInvalid)
	_, err = local.GetProjectExecution(projectID(2))
	assertError(t, err, ErrNotFound)
	_, err = local.EnableProjectExecution(projectID(2), 0, "fixture")
	assertError(t, err, ErrNotFound)
	for _, actor := range []string{"", " \t", strings.Repeat("é", 129), "\xff"} {
		_, err := local.EnableProjectExecution(owner, 0, actor)
		assertError(t, err, ErrInvalid)
	}
	for _, now := range []time.Time{
		{}, time.Date(0, 12, 31, 0, 0, 0, 0, time.UTC), time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC),
	} {
		local := NewLocal(db, func() time.Time { return now })
		_, err = local.EnableProjectExecution(owner, 0, "fixture")
		assertError(t, err, ErrInvalid)
	}
	assertEqual(t, executionEvents(t, db), []ExecutionControl(nil))
	enabled, err := local.EnableProjectExecution(owner, 0, strings.Repeat("é", 128))
	require(t, err)
	local = NewLocal(db, func() time.Time { return time.Time{} })
	_, err = local.PauseProjectExecution(owner, 1, "fixture")
	assertError(t, err, ErrInvalid)
	assertEqual(t, executionEvents(t, db), []ExecutionControl{enabled})
	previous, err := db.Get(executionNamespace, string(owner))
	require(t, err)
	require(t, db.Write([]store.Change{{Namespace: projectNamespace, Key: string(owner), Value: []byte(`{"id":"foreign"}`)}},
		[]store.NewEvent{{Namespace: "fixture"}}))
	_, err = local.GetProjectExecution(owner)
	assertError(t, err, store.ErrCorrupt)
	_, err = local.PauseProjectExecution(owner, 1, "fixture")
	assertError(t, err, store.ErrCorrupt)
	after, err := db.Get(executionNamespace, string(owner))
	require(t, err)
	assertEqual(t, after, previous)
	assertEqual(t, executionEvents(t, db), []ExecutionControl{enabled})
}

func TestProjectExecutionRejectsUnreadableStoredRecords(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	base := fmt.Sprintf(`{"project_id":%q,"state":"enabled","revision":1,"actor":"operator","updated_at":"2026-01-02T03:04:05.000000006Z"}`, owner)
	for _, tc := range []struct{ name, old, replacement string }{
		{"wrong project", string(owner), string(projectID(2))},
		{"missing project", fmt.Sprintf(`"project_id":%q,`, owner), ""},
		{"null state", `"enabled"`, "null"},
		{"missing state", `"state":"enabled",`, ""},
		{"unexpected state", `"enabled"`, `"running"`},
		{"unreachable state", `"enabled"`, `"paused"`},
		{"missing revision", `"revision":1,`, ""},
		{"duplicate revision", `"revision":1`, `"revision":1,"revi\u0073ion":1`},
		{"invalid revision type", `"revision":1`, `"revision":"1"`},
		{"null revision", `"revision":1`, `"revision":null`},
		{"overflowed revision", `"revision":1`, `"revision":18446744073709551616`},
		{"missing actor", `"actor":"operator",`, ""},
		{"null actor", `"operator"`, "null"},
		{"invalid actor type", `"operator"`, "false"},
		{"invalid UTF-8 actor", "operator", "\xff"},
		{"invalid Unicode actor", "operator", `\ud800`},
		{"unknown member", `"actor":`, `"foreign":true,"actor":`},
		{"invalid member case", `"actor":`, `"Actor":`},
		{"missing time", `,"updated_at":"2026-01-02T03:04:05.000000006Z"`, ""},
		{"null time", `"2026-01-02T03:04:05.000000006Z"`, "null"},
		{"zero time", "2026-01-02T03:04:05.000000006Z", "0001-01-01T00:00:00Z"},
		{"year zero", "2026", "0000"},
		{"lossy time", ".000000006Z", ".0000000061Z"},
		{"escaped lossy time", ".000000006Z", ".000000006\u0031Z"},
		{"invalid fractional separator", ".000000006Z", ",0000000061Z"},
		{"nonzero UTC offset", "Z", "+01:00"},
		{"zero offset", "Z", "+00:00"},
		{"invalid time", "03:04:05", "25:00:00"},
		{"non-object record", base, "null"},
		{"multiple objects", base, base + base},
		{"explicit default row", base, fmt.Sprintf(`{"project_id":%q,"state":"paused","revision":0}`, owner)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value := []byte(strings.Replace(base, tc.old, tc.replacement, 1))
			require(t, db.Write([]store.Change{{Namespace: executionNamespace, Key: string(owner), Value: value}},
				[]store.NewEvent{{Namespace: "fixture"}}))
			count := len(inboxEvents(t, db))
			_, err := local.GetProjectExecution(owner)
			assertError(t, err, store.ErrCorrupt)
			_, err = local.PauseProjectExecution(owner, 1, "fixture")
			assertError(t, err, store.ErrCorrupt)
			got, err := db.Get(executionNamespace, string(owner))
			require(t, err)
			assertEqual(t, got, value)
			assertEqual(t, len(inboxEvents(t, db)), count)
		})
	}
	maxRevision := ^uint64(0)
	value := []byte(strings.Replace(strings.Replace(base, `"revision":1`, fmt.Sprintf(`"revision":%d`, maxRevision), 1), ".000000006Z", ".000000006000Z", 1))
	require(t, db.Write([]store.Change{{Namespace: executionNamespace, Key: string(owner), Value: value}},
		[]store.NewEvent{{Namespace: "fixture"}}))
	got, err := local.EnableProjectExecution(owner, maxRevision, "replay")
	require(t, err)
	assertEqual(t, got, ExecutionControl{owner, ExecutionEnabled, maxRevision, "operator", fixtureTime})
	_, err = local.PauseProjectExecution(owner, maxRevision, "fixture")
	assertError(t, err, ErrConflict)
	unchanged, err := db.Get(executionNamespace, string(owner))
	require(t, err)
	assertEqual(t, unchanged, value)
}

func TestProjectExecutionReadStorageError(t *testing.T) {
	local, db := backendFixture(t)
	createProject(t, local, projectID(1))
	require(t, db.Close())
	_, err := local.GetProjectExecution(projectID(1))
	assertError(t, err, store.ErrClosed)
}

func TestProjectExecutionRegistryCASProtectsReference(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	current := NewLocal(db, func() time.Time {
		_, err := local.UpdateProject(owner, 1, ProjectDraft{Name: "same identity, newly edited row"})
		require(t, err)
		return fixtureTime
	})
	_, err := current.EnableProjectExecution(owner, 0, "fixture")
	assertError(t, err, ErrConflict)
	assertEqual(t, executionEvents(t, db), []ExecutionControl(nil))
}
