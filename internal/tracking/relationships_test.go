package tracking

import (
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
)

func TestTaskRelationshipsSurviveRestartAndPreserveHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relationships.db")
	db := openFixture(t, path)
	clock := func() time.Time { return fixtureTime.In(time.FixedZone("fixture", -3*60*60)) }
	var backend RelationshipBackend = NewLocal(db, clock)
	local := backend.(*Local)
	owner := projectID(1)
	createProject(t, local, owner)
	root := createTask(t, local, owner).ID
	next := createTask(t, local, owner).ID
	sibling := createTask(t, local, owner).ID
	prerequisite := createTask(t, local, owner).ID
	child := createTask(t, local, owner)
	comment, err := local.AddComment(owner, child.ID, CommentDraft{Body: "Preserve existing history"})
	require(t, err)
	edited, err := local.UpdateTask(owner, child.ID, child.Revision, TaskDraft{
		Title: "Existing edit", Description: "Current report", Priority: P2, Labels: []string{"existing"},
	})
	require(t, err)

	read := func(id TaskID) TaskRelationships {
		t.Helper()
		relations, err := backend.GetTaskRelationships(owner, id)
		require(t, err)
		return relations
	}
	assertEqual(t, read(child.ID), TaskRelationships{})
	require(t, backend.DetachTask(owner, child.ID, root))
	require(t, backend.RemoveDependency(owner, child.ID, root))
	require(t, backend.AttachTask(owner, child.ID, root))
	require(t, backend.AttachTask(owner, child.ID, root))
	require(t, backend.AttachTask(owner, sibling, root))
	children := []TaskID{child.ID, sibling}
	slices.Sort(children)
	assertEqual(t, read(root), TaskRelationships{ChildIDs: children})
	require(t, backend.ReparentTask(owner, child.ID, root, next))
	require(t, backend.ReparentTask(owner, child.ID, root, next))
	assertEqual(t, read(root), TaskRelationships{ChildIDs: []TaskID{sibling}})
	require(t, backend.DetachTask(owner, child.ID, next))
	require(t, backend.DetachTask(owner, child.ID, next))
	require(t, backend.AttachTask(owner, child.ID, next))

	dependencies := []TaskID{root, prerequisite}
	slices.Sort(dependencies)
	for i := len(dependencies) - 1; i >= 0; i-- {
		require(t, backend.AddDependency(owner, child.ID, dependencies[i]))
	}
	require(t, backend.AddDependency(owner, child.ID, root))
	require(t, backend.AddDependency(owner, sibling, prerequisite))
	require(t, backend.AddDependency(owner, next, prerequisite))
	require(t, backend.RemoveDependency(owner, next, prerequisite))
	require(t, backend.RemoveDependency(owner, next, prerequisite))
	require(t, backend.RemoveDependency(owner, child.ID, prerequisite))
	require(t, backend.AddDependency(owner, child.ID, prerequisite))
	dependents := []TaskID{child.ID, sibling}
	slices.Sort(dependents)
	childRelations := TaskRelationships{ParentID: next, DependencyIDs: dependencies}
	assertEqual(t, read(child.ID), childRelations)
	assertEqual(t, read(prerequisite), TaskRelationships{DependentIDs: dependents})

	read(prerequisite).DependentIDs[0] = taskID(999)
	assertEqual(t, read(prerequisite), TaskRelationships{DependentIDs: dependents})
	require(t, db.Close())
	db = openFixture(t, path)
	local = NewLocal(db, clock)
	backend = local

	assertEqual(t, read(child.ID), childRelations)
	assertEqual(t, read(next), TaskRelationships{ChildIDs: []TaskID{child.ID}})
	assertEqual(t, read(root), TaskRelationships{ChildIDs: []TaskID{sibling}, DependentIDs: []TaskID{child.ID}})
	assertEqual(t, read(prerequisite), TaskRelationships{DependentIDs: dependents})
	got, err := local.GetTask(owner, child.ID)
	require(t, err)
	assertEqual(t, got, edited)
	assertEqual(t, got.OriginalReport, child.OriginalReport)
	gotComment, err := local.GetComment(owner, child.ID, comment.ID)
	require(t, err)
	assertEqual(t, gotComment, comment)

	events, err := db.Events(8, 20)
	require(t, err)
	expected := []AuditEvent{
		{Kind: "task.parent_changed", TaskID: child.ID, ParentID: root},
		{Kind: "task.parent_changed", TaskID: sibling, ParentID: root},
		{Kind: "task.parent_changed", TaskID: child.ID, PreviousParentID: root, ParentID: next},
		{Kind: "task.parent_changed", TaskID: child.ID, PreviousParentID: next},
		{Kind: "task.parent_changed", TaskID: child.ID, ParentID: next},
		{Kind: "task.dependency_added", TaskID: child.ID, DependencyID: dependencies[1]},
		{Kind: "task.dependency_added", TaskID: child.ID, DependencyID: dependencies[0]},
		{Kind: "task.dependency_added", TaskID: sibling, DependencyID: prerequisite},
		{Kind: "task.dependency_added", TaskID: next, DependencyID: prerequisite},
		{Kind: "task.dependency_removed", TaskID: next, DependencyID: prerequisite},
		{Kind: "task.dependency_removed", TaskID: child.ID, DependencyID: prerequisite},
		{Kind: "task.dependency_added", TaskID: child.ID, DependencyID: prerequisite},
	}
	assertEqual(t, len(events), len(expected))
	for i, want := range expected {
		want.ProjectID = owner
		want.At = fixtureTime
		assertEqual(t, events[i].ID, uint64(i+9))
		assertEqual(t, events[i].Namespace, "tracking")
		var got AuditEvent
		require(t, json.Unmarshal(events[i].Data, &got))
		assertEqual(t, got, want)
	}
}

func TestTaskRelationshipsRejectInvalidReferencesAndCycles(t *testing.T) {
	local, db := backendFixture(t)
	owner, other := projectID(1), projectID(2)
	createProject(t, local, owner)
	createProject(t, local, other)
	a := createTask(t, local, owner).ID
	b := createTask(t, local, owner).ID
	c := createTask(t, local, owner).ID
	d := createTask(t, local, owner).ID
	foreign := createTask(t, local, other).ID
	missing := taskID(999)
	require(t, local.AttachTask(owner, b, a))
	require(t, local.AttachTask(owner, c, b))
	require(t, local.AddDependency(owner, c, d))
	events, err := db.Events(0, 100)
	require(t, err)
	for _, tc := range []struct {
		name string
		do   func() error
		want error
	}{
		{"bad project", func() error { return local.AttachTask("bad", b, a) }, ErrInvalid},
		{"bad task", func() error { return local.AttachTask(owner, "bad", a) }, ErrInvalid},
		{"empty attach parent", func() error { return local.AttachTask(owner, b, "") }, ErrInvalid},
		{"bad parent", func() error { return local.AttachTask(owner, b, "bad") }, ErrInvalid},
		{"bad detach parent", func() error { return local.DetachTask(owner, b, "") }, ErrInvalid},
		{"empty previous parent", func() error { return local.ReparentTask(owner, c, "", a) }, ErrInvalid},
		{"empty replacement parent", func() error { return local.ReparentTask(owner, c, b, "") }, ErrInvalid},
		{"bad dependency", func() error { return local.AddDependency(owner, a, "bad") }, ErrInvalid},
		{"bad removal", func() error { return local.RemoveDependency(owner, a, "") }, ErrInvalid},
		{"missing task", func() error { return local.AddDependency(owner, missing, a) }, ErrNotFound},
		{"missing parent", func() error { return local.AttachTask(owner, a, missing) }, ErrNotFound},
		{"missing previous parent", func() error { return local.ReparentTask(owner, b, missing, a) }, ErrNotFound},
		{"missing dependency removal", func() error { return local.RemoveDependency(owner, a, missing) }, ErrNotFound},
		{"foreign task", func() error { return local.AttachTask(owner, foreign, b) }, ErrNotFound},
		{"foreign parent", func() error { return local.AttachTask(owner, b, foreign) }, ErrNotFound},
		{"foreign replacement parent", func() error { return local.ReparentTask(owner, c, b, foreign) }, ErrNotFound},
		{"foreign dependency", func() error { return local.AddDependency(owner, c, foreign) }, ErrNotFound},
		{"self parent", func() error { return local.AttachTask(owner, a, a) }, ErrInvalid},
		{"self dependency", func() error { return local.AddDependency(owner, a, a) }, ErrInvalid},
		{"self dependency removal", func() error { return local.RemoveDependency(owner, a, a) }, ErrInvalid},
		{"second parent", func() error { return local.AttachTask(owner, b, d) }, ErrConflict},
		{"stale detach", func() error { return local.DetachTask(owner, b, d) }, ErrConflict},
		{"stale reparent", func() error { return local.ReparentTask(owner, c, d, a) }, ErrConflict},
		{"unattached reparent", func() error { return local.ReparentTask(owner, a, d, c) }, ErrConflict},
		{"deep hierarchy cycle", func() error { return local.AttachTask(owner, a, c) }, ErrCycle},
		{"cyclic reparent", func() error { return local.ReparentTask(owner, b, a, c) }, ErrCycle},
		{"opposing dependency", func() error { return local.AddDependency(owner, d, c) }, ErrCycle},
		{"dependency on ancestor", func() error { return local.AddDependency(owner, c, a) }, ErrCycle},
		{"alternating completion cycle", func() error { return local.AddDependency(owner, d, a) }, ErrCycle},
		{"hierarchy closes completion cycle", func() error { return local.AttachTask(owner, a, d) }, ErrCycle},
	} {
		t.Run(tc.name, func(t *testing.T) { assertError(t, tc.do(), tc.want) })
	}
	_, err = local.GetTaskRelationships(owner, foreign)
	assertError(t, err, ErrNotFound)
	_, err = local.GetTaskRelationships(other, a)
	assertError(t, err, ErrNotFound)
	_, err = local.GetTaskRelationships(projectID(3), a)
	assertError(t, err, ErrNotFound)
	_, err = local.GetTaskRelationships(owner, "bad")
	assertError(t, err, ErrInvalid)
	got, err := db.Events(0, 100)
	require(t, err)
	assertEqual(t, got, events)
	relations, err := local.GetTaskRelationships(owner, c)
	require(t, err)
	assertEqual(t, relations, TaskRelationships{ParentID: b, DependencyIDs: []TaskID{d}})

	// A reparent may move a child to its former grandparent, and a dependency
	// in the same direction as completion waiting is valid.
	require(t, local.ReparentTask(owner, c, b, a))
	require(t, local.AddDependency(owner, a, b))
	require(t, local.RemoveDependency(owner, a, b))
	relations, err = local.GetTaskRelationships(owner, a)
	require(t, err)
	children := []TaskID{b, c}
	slices.Sort(children)
	assertEqual(t, relations, TaskRelationships{ChildIDs: children})
}

func TestConcurrentTaskRelationshipChanges(t *testing.T) {
	type operation func(RelationshipBackend, TaskID, TaskID) error
	for _, tc := range []struct {
		name    string
		first   operation
		second  operation
		failure error
		events  int
	}{
		{
			name: "opposing dependencies",
			first: func(l RelationshipBackend, a, b TaskID) error {
				return l.AddDependency(projectID(1), a, b)
			},
			second: func(l RelationshipBackend, a, b TaskID) error {
				return l.AddDependency(projectID(1), b, a)
			},
			failure: ErrCycle, events: 1,
		},
		{
			name: "opposing hierarchy edges",
			first: func(l RelationshipBackend, a, b TaskID) error {
				return l.AttachTask(projectID(1), a, b)
			},
			second: func(l RelationshipBackend, a, b TaskID) error {
				return l.AttachTask(projectID(1), b, a)
			},
			failure: ErrCycle, events: 1,
		},
		{
			name: "combined completion cycle",
			first: func(l RelationshipBackend, a, b TaskID) error {
				return l.AttachTask(projectID(1), a, b)
			},
			second: func(l RelationshipBackend, a, b TaskID) error {
				return l.AddDependency(projectID(1), a, b)
			},
			failure: ErrCycle, events: 1,
		},
		{
			name: "both valid edges retained",
			first: func(l RelationshipBackend, a, b TaskID) error {
				return l.AttachTask(projectID(1), a, b)
			},
			second: func(l RelationshipBackend, a, b TaskID) error {
				return l.AddDependency(projectID(1), b, a)
			},
			events: 2,
		},
		{
			name: "identical changes are one mutation",
			first: func(l RelationshipBackend, a, b TaskID) error {
				return l.AddDependency(projectID(1), a, b)
			},
			second: func(l RelationshipBackend, a, b TaskID) error {
				return l.AddDependency(projectID(1), a, b)
			},
			events: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "relationships.db")
			db := openFixture(t, path)
			local := NewLocal(db, func() time.Time { return fixtureTime })
			owner := projectID(1)
			createProject(t, local, owner)
			a := createTask(t, local, owner).ID
			b := createTask(t, local, owner).ID
			ready := make(chan struct{}, 2)
			release := make(chan struct{})
			results := make(chan error, 2)
			var wait sync.WaitGroup
			for _, change := range []operation{tc.first, tc.second} {
				wait.Go(func() {
					var once sync.Once
					concurrent := NewLocal(db, func() time.Time {
						once.Do(func() {
							ready <- struct{}{}
							<-release
						})
						return fixtureTime
					})
					results <- change(concurrent, a, b)
				})
			}
			timer := time.NewTimer(5 * time.Second)
			defer timer.Stop()
			for range 2 {
				select {
				case <-ready:
				case <-timer.C:
					close(release)
					wait.Wait()
					t.Fatal("both edits must validate the same snapshot before either writes")
				}
			}
			close(release)
			wait.Wait()
			close(results)
			failures := 0
			for err := range results {
				if err != nil {
					assertError(t, err, tc.failure)
					failures++
				}
			}
			if tc.failure == nil {
				assertEqual(t, failures, 0)
			} else {
				assertEqual(t, failures, 1)
			}

			require(t, db.Close())
			db = openFixture(t, path)
			local = NewLocal(db, nil)
			events, err := db.Events(3, 10)
			require(t, err)
			assertEqual(t, len(events), tc.events)
			left, err := local.GetTaskRelationships(owner, a)
			require(t, err)
			right, err := local.GetTaskRelationships(owner, b)
			require(t, err)
			parentCount := len(left.ChildIDs) + len(right.ChildIDs)
			dependencyCount := len(left.DependencyIDs) + len(right.DependencyIDs)
			assertEqual(t, parentCount+dependencyCount, tc.events)
			if tc.events == 2 {
				assertEqual(t, left, TaskRelationships{ParentID: b, DependentIDs: []TaskID{b}})
				assertEqual(t, right, TaskRelationships{ChildIDs: []TaskID{a}, DependencyIDs: []TaskID{a}})
			}
		})
	}
}

func TestFailedTaskRelationshipWriteLeavesPriorGraphAndAudit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relationships.db")
	db := openFixture(t, path)
	local := NewLocal(db, func() time.Time { return fixtureTime })
	owner := projectID(1)
	createProject(t, local, owner)
	parent := createTask(t, local, owner).ID
	child := createTask(t, local, owner).ID
	next := createTask(t, local, owner).ID
	require(t, local.AttachTask(owner, child, parent))

	invalidClock := NewLocal(db, func() time.Time { return time.Time{} })
	assertError(t, invalidClock.ReparentTask(owner, child, parent, next), ErrInvalid)
	closedAtCommit := NewLocal(db, func() time.Time {
		require(t, db.Close())
		return fixtureTime
	})
	assertError(t, closedAtCommit.ReparentTask(owner, child, parent, next), store.ErrClosed)
	_, err := local.GetTaskRelationships(owner, child)
	assertError(t, err, store.ErrClosed)
	_, _, err = local.readTaskGraph(owner)
	assertError(t, err, store.ErrClosed)

	db = openFixture(t, path)
	local = NewLocal(db, func() time.Time { return fixtureTime })
	relationships, err := local.GetTaskRelationships(owner, child)
	require(t, err)
	assertEqual(t, relationships, TaskRelationships{ParentID: parent})
	events, err := db.Events(4, 20)
	require(t, err)
	assertEqual(t, len(events), 1)
	require(t, local.ReparentTask(owner, child, parent, next))
	events, err = db.Events(4, 20)
	require(t, err)
	assertEqual(t, len(events), 2)
	assertEqual(t, events[1].ID, uint64(6))
}

func TestCorruptTaskRelationshipGraphIsRejected(t *testing.T) {
	local, db := backendFixture(t)
	owner, other := projectID(1), projectID(2)
	createProject(t, local, owner)
	createProject(t, local, other)
	a := createTask(t, local, owner).ID
	b := createTask(t, local, owner).ID
	c := createTask(t, local, owner).ID
	foreign := createTask(t, local, other).ID
	for _, tc := range []struct {
		name, parents, dependencies string
	}{
		{"null parents", "null", "{}"},
		{"invalid ID", fmt.Sprintf("{%q:%q}", a, "bad"), "{}"},
		{"hierarchy self link", fmt.Sprintf("{%q:%q}", a, a), "{}"},
		{"hierarchy cycle", fmt.Sprintf("{%q:%q,%q:%q}", a, b, b, a), "{}"},
		{"empty dependency list", "{}", fmt.Sprintf("{%q:[]}", a)},
		{"duplicate dependency", "{}", fmt.Sprintf("{%q:[%q,%q]}", a, b, b)},
		{"dependency self link", "{}", fmt.Sprintf("{%q:[%q]}", a, a)},
		{"combined cycle", fmt.Sprintf("{%q:%q}", a, b), fmt.Sprintf("{%q:[%q]}", a, b)},
		{"dangling parent", fmt.Sprintf("{%q:%q}", a, taskID(999)), "{}"},
		{"foreign prerequisite", "{}", fmt.Sprintf("{%q:[%q]}", a, foreign)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := fmt.Sprintf(`{"project_id":%q,"parents":%s,"dependencies":%s}`, owner, tc.parents, tc.dependencies)
			require(t, db.Write([]store.Change{{Namespace: "tracking.relationships", Key: string(owner), Value: []byte(record)}},
				[]store.NewEvent{{Namespace: "fixture"}}))
			before, err := db.Events(0, 100)
			require(t, err)

			_, err = local.GetTaskRelationships(owner, a)
			assertError(t, err, store.ErrCorrupt)
			assertError(t, local.AddDependency(owner, b, c), store.ErrCorrupt)

			after, err := db.Events(0, 100)
			require(t, err)
			assertEqual(t, after, before)
			persisted, err := db.Get("tracking.relationships", string(owner))
			require(t, err)
			assertEqual(t, string(persisted), record)
		})
	}
}

func TestRelationshipReadRejectsCorruptReferencedTask(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	parent := createTask(t, local, owner).ID
	child := createTask(t, local, owner).ID
	require(t, local.AttachTask(owner, child, parent))
	require(t, db.Write([]store.Change{{Namespace: taskNamespace(owner), Key: string(child), Value: []byte("{}")}},
		[]store.NewEvent{{Namespace: "fixture"}}))
	_, err := local.GetTaskRelationships(owner, parent)
	assertError(t, err, store.ErrCorrupt)
}

func TestRelationshipReviewTracksMembershipAndFencesGeneration(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	parent := createTask(t, local, owner).ID
	child := createTask(t, local, owner).ID
	prerequisite := createTask(t, local, owner).ID

	before, generation, err := local.GetReviewedTaskRelationships(owner, parent)
	require(t, err)
	assertEqual(t, generation, uint64(0))
	beforeRevision := before.ReviewRevision(owner, parent, generation)
	require(t, local.AttachTask(owner, child, parent))
	require(t, local.AddDependency(owner, parent, prerequisite))
	current, generation, err := local.GetReviewedTaskRelationships(owner, parent)
	require(t, err)
	assertEqual(t, current.ChildIDs, []TaskID{child})
	assertEqual(t, current.DependencyIDs, []TaskID{prerequisite})
	assertEqual(t, generation, uint64(2))
	if current.ReviewRevision(owner, parent, generation) == beforeRevision {
		t.Fatal("membership changes left the review revision reusable")
	}

	graph, _, err := local.readTaskGraph(owner)
	require(t, err)
	for _, test := range []struct {
		generation uint64
		want       error
	}{{0, store.ErrCorrupt}, {math.MaxUint64, ErrConflict}} {
		graph.Generations[parent] = test.generation
		raw, err := json.Marshal(graph)
		require(t, err)
		replaceEligibilityRow(t, db, relationshipNamespace, string(owner), raw)
		before := inboxEvents(t, db)
		assertError(t, local.RemoveDependency(owner, parent, prerequisite), test.want)
		assertEqual(t, inboxEvents(t, db), before)
		persisted, err := db.Get(relationshipNamespace, string(owner))
		require(t, err)
		assertEqual(t, persisted, raw)
	}
}
