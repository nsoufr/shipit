package trackingsmoke

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestExecutionEligibilitySmoke(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eligibility.db")
	clock := func() time.Time { return time.Date(2026, 7, 4, 12, 34, 56, 987, time.UTC) }
	db, err := store.Open(path)
	check(t, err)
	t.Cleanup(func() { check(t, db.Close()) })
	local := tracking.NewLocal(db, clock)
	owner := project.ID(strings.Repeat("b", 64))
	_, err = local.CreateProject(owner, tracking.ProjectDraft{Name: "Synthetic repository"})
	check(t, err)
	subject, err := local.CreateTask(owner, tracking.NewTask{Title: "Investigate a queued task"})
	check(t, err)
	prerequisite, err := local.CreateTask(owner, tracking.NewTask{Title: "Deliver the prerequisite"})
	check(t, err)
	check(t, local.AddDependency(owner, subject.ID, prerequisite.ID))
	assert := func(inspector *tracking.ExecutionEligibility, want tracking.EligibilityReason) {
		t.Helper()
		got, err := inspector.InspectTask(owner, subject.ID)
		check(t, err)
		if got.Reason != want || got.Eligible() != (want == tracking.EligibilityReady) ||
			got.Task.ID != subject.ID || got.Task.Revision != subject.Revision {
			t.Fatalf("eligibility = %+v, want %s for %s", got, want, subject.ID)
		}
	}
	assert(local.Eligibility(nil), tracking.EligibilityProjectPaused)
	_, err = local.EnableProjectExecution(owner, 0, "operator")
	check(t, err)
	const namespace = "synthetic.receipts"
	key := string(owner) + "/" + string(prerequisite.ID)
	check(t, db.Write([]store.Change{{Namespace: namespace, Key: key, Value: []byte("fixture receipt")}},
		[]store.NewEvent{{Namespace: "fixture"}}))
	check(t, db.Close())
	db, err = store.Open(path)
	check(t, err)
	noClock := tracking.NewLocal(db, func() time.Time {
		t.Error("eligibility read the clock")
		return time.Time{}
	})
	before, err := db.Events(0, 20)
	check(t, err)
	assert(noClock.Eligibility(nil), tracking.EligibilityDependencyUnknown)
	proofReader := func(owner project.ID, prerequisite tracking.TaskID, get func(string, string) ([]byte, error)) (tracking.DependencyProof, error) {
		data, err := get(namespace, string(owner)+"/"+string(prerequisite))
		if err != nil || !bytes.Equal(data, []byte("fixture receipt")) {
			return tracking.DependencyProof{}, err
		}
		return tracking.DependencyProof{ProjectID: owner, PrerequisiteID: prerequisite}, nil
	}
	assert(noClock.Eligibility(proofReader), tracking.EligibilityReady)
	after, err := db.Events(0, 20)
	check(t, err)
	if len(before) != 6 || len(after) != len(before) || after[len(after)-1].ID != before[len(before)-1].ID {
		t.Fatalf("inspection changed the persistent event log: before=%d after=%d", len(before), len(after))
	}
	t.Log("reopened project, task, graph and synthetic receipt in bbolt and inspected eligibility without changing events")
}
