package tracking

import (
	"crypto/sha256"
	"encoding/hex"
	jsonv2 "encoding/json/v2"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const relationshipNamespace = "tracking.relationships"

// Keep each project graph in one compare-and-swap record. Every edit validates
// the graph it commits, so concurrent writers cannot introduce a cycle together.
type taskGraph struct {
	ProjectID    project.ID          `json:"project_id"`
	Parents      map[TaskID]TaskID   `json:"parents"`
	Dependencies map[TaskID][]TaskID `json:"dependencies"`
	Generations  map[TaskID]uint64   `json:"review_generations,omitempty"`

	// Derived from validated split publications on the current parent edges.
	splitParents map[TaskID]bool
}

func (l *Local) AttachTask(owner project.ID, child, parent TaskID) error {
	if parent == "" {
		return ErrInvalid
	}
	return l.setTaskParent(owner, child, "", parent)
}

func (l *Local) DetachTask(owner project.ID, child, expectedParent TaskID) error {
	if expectedParent == "" {
		return ErrInvalid
	}
	return l.setTaskParent(owner, child, expectedParent, "")
}

func (l *Local) ReparentTask(owner project.ID, child, expectedParent, newParent TaskID) error {
	if expectedParent == "" || newParent == "" {
		return ErrInvalid
	}
	return l.setTaskParent(owner, child, expectedParent, newParent)
}

func (l *Local) setTaskParent(owner project.ID, child, expected, parent TaskID) error {
	if child == expected || child == parent {
		return ErrInvalid
	}
	if _, err := l.GetTask(owner, child); err != nil {
		return err
	}
	for _, id := range []TaskID{expected, parent} {
		if id != "" {
			if _, err := l.GetTask(owner, id); err != nil {
				return err
			}
		}
	}
	event := AuditEvent{
		Kind: "task.parent_changed", ProjectID: owner, TaskID: child, PreviousParentID: expected, ParentID: parent,
	}
	return l.editTaskGraph(event, func(graph taskGraph) (bool, error) {
		current := graph.Parents[child]
		if current == parent {
			return false, nil
		}
		if current != expected {
			return false, ErrConflict
		}
		if parent == "" {
			delete(graph.Parents, child)
		} else {
			graph.Parents[child] = parent
		}
		return true, nil
	})
}

func (l *Local) AddDependency(owner project.ID, task, prerequisite TaskID) error {
	return l.editDependency(owner, task, prerequisite, true)
}

func (l *Local) RemoveDependency(owner project.ID, task, prerequisite TaskID) error {
	return l.editDependency(owner, task, prerequisite, false)
}

func (l *Local) editDependency(owner project.ID, task, prerequisite TaskID, add bool) error {
	if task == prerequisite {
		return ErrInvalid
	}
	for _, id := range []TaskID{task, prerequisite} {
		if _, err := l.GetTask(owner, id); err != nil {
			return err
		}
	}
	kind := "task.dependency_removed"
	if add {
		kind = "task.dependency_added"
	}
	event := AuditEvent{Kind: kind, ProjectID: owner, TaskID: task, DependencyID: prerequisite}
	return l.editTaskGraph(event, func(graph taskGraph) (bool, error) {
		dependencies := graph.Dependencies[task]
		index, exists := slices.BinarySearch(dependencies, prerequisite)
		if add == exists {
			return false, nil
		}
		switch {
		case add:
			graph.Dependencies[task] = slices.Insert(dependencies, index, prerequisite)
		case len(dependencies) == 1:
			delete(graph.Dependencies, task)
		default:
			graph.Dependencies[task] = slices.Delete(dependencies, index, index+1)
		}
		return true, nil
	})
}

func (l *Local) GetTaskRelationships(owner project.ID, task TaskID) (TaskRelationships, error) {
	graph, _, err := l.GetReviewedTaskRelationships(owner, task)
	return graph, err
}

// GetReviewedTaskRelationships returns current relationships and the task's
// generation in the same graph read. Incoming dependencies are informational.
func (l *Local) GetReviewedTaskRelationships(owner project.ID, task TaskID) (TaskRelationships, uint64, error) {
	if _, err := l.GetTask(owner, task); err != nil {
		return TaskRelationships{}, 0, err
	}
	graph, _, err := l.readTaskGraph(owner)
	if err != nil {
		return TaskRelationships{}, 0, err
	}
	return graph.relationships(task), graph.Generations[task], nil
}

func (graph taskGraph) relationships(task TaskID) TaskRelationships {
	result := TaskRelationships{ParentID: graph.Parents[task], DependencyIDs: graph.Dependencies[task]}
	for child, parent := range graph.Parents {
		if parent == task {
			result.ChildIDs = append(result.ChildIDs, child)
		}
	}
	for dependent, dependencies := range graph.Dependencies {
		if _, exists := slices.BinarySearch(dependencies, task); exists {
			result.DependentIDs = append(result.DependentIDs, dependent)
		}
	}
	slices.Sort(result.ChildIDs)
	slices.Sort(result.DependentIDs)
	return result
}

// ReviewRevision identifies only this task's reviewed graph membership. A
// reverted membership edit still changes the generation and review subject.
func (relations TaskRelationships) ReviewRevision(owner project.ID, task TaskID, generation uint64) string {
	fields := []string{string(owner), string(task), strconv.FormatUint(generation, 10), string(relations.ParentID)}
	for _, group := range [][]TaskID{relations.ChildIDs, relations.DependencyIDs} {
		fields = append(fields, strconv.Itoa(len(group)))
		for _, id := range group {
			fields = append(fields, string(id))
		}
	}
	digest := sha256.Sum256([]byte(strings.Join(fields, "\n")))
	return hex.EncodeToString(digest[:])
}

func (graph *taskGraph) advanceReview(ids ...TaskID) error {
	if graph.Generations == nil {
		graph.Generations = make(map[TaskID]uint64)
	}
	for _, id := range ids {
		if id == "" {
			continue
		}
		if graph.Generations[id] == math.MaxUint64 {
			return ErrConflict
		}
		graph.Generations[id]++
	}
	return nil
}

func (l *Local) editTaskGraph(event AuditEvent, apply func(taskGraph) (bool, error)) error {
	for {
		graph, before, err := l.readTaskGraph(event.ProjectID)
		if err != nil {
			return err
		}
		changed, err := apply(graph)
		if err != nil || !changed {
			return err
		}
		if hasCompletionCycle(graph.completionEdges()) {
			return ErrCycle
		}
		if err := graph.advanceReview(event.TaskID, event.PreviousParentID, event.ParentID); err != nil {
			return err
		}
		event.At = l.now().UTC()
		_, err = commit(l.db, relationshipNamespace, string(event.ProjectID), before, graph, event)
		if !errors.Is(err, ErrConflict) {
			return err
		}
	}
}

func (l *Local) readTaskGraph(owner project.ID) (taskGraph, []byte, error) {
	return readTaskGraph(l.db, owner)
}

func readTaskGraph(db recordGetter, owner project.ID) (taskGraph, []byte, error) {
	return readTaskGraphScoped(db, owner, true)
}

// Autopilot validates the graph structure and reads endpoints for the card
// under consideration. An unrelated damaged endpoint cannot fence the project.
func readTaskGraphScoped(db recordGetter, owner project.ID, allEndpoints bool) (taskGraph, []byte, error) {
	value, err := db.Get(relationshipNamespace, string(owner))
	if err != nil {
		return taskGraph{}, nil, err
	}
	if value == nil {
		return taskGraph{ProjectID: owner, Parents: map[TaskID]TaskID{}, Dependencies: map[TaskID][]TaskID{}}, nil, nil
	}
	var graph taskGraph
	if jsonv2.Unmarshal(value, &graph, jsonv2.RejectUnknownMembers(true)) != nil ||
		graph.ProjectID != owner || graph.Parents == nil || graph.Dependencies == nil {
		return taskGraph{}, nil, store.ErrCorrupt
	}
	for _, dependencies := range graph.Dependencies {
		if len(dependencies) == 0 {
			return taskGraph{}, nil, store.ErrCorrupt
		}
		var previous TaskID
		for _, prerequisite := range dependencies {
			if prerequisite <= previous {
				return taskGraph{}, nil, store.ErrCorrupt
			}
			previous = prerequisite
		}
	}
	edges := graph.completionEdges()
	if hasCompletionCycle(edges) {
		return taskGraph{}, nil, store.ErrCorrupt
	}
	for id, generation := range graph.Generations {
		if generation == 0 {
			return taskGraph{}, nil, store.ErrCorrupt
		}
		if _, exists := edges[id]; !exists {
			edges[id] = nil
		}
	}
	if !allEndpoints {
		return graph, value, nil
	}
	// Task identities and ownership are immutable. Check that every persisted
	// endpoint still resolves, including endpoints unrelated to this request.
	for task := range edges {
		node, _, err := readTask(db, owner, task)
		if err != nil {
			if errors.Is(err, ErrNotFound) || errors.Is(err, ErrInvalid) {
				err = store.ErrCorrupt
			}
			return taskGraph{}, nil, err
		}
		if parent := graph.Parents[task]; parent != "" && node.Split != (SplitOrigin{}) {
			if graph.splitParents == nil {
				graph.splitParents = make(map[TaskID]bool)
			}
			graph.splitParents[parent] = true
		}
	}
	return graph, value, nil
}

// Both a parent and a dependent task wait for the task at the other end of an
// edge. Include every endpoint so cycle detection can visit sink tasks too.
func (g taskGraph) completionEdges() map[TaskID][]TaskID {
	edges := make(map[TaskID][]TaskID)
	for task, dependencies := range g.Dependencies {
		edges[task] = slices.Clone(dependencies)
		for _, prerequisite := range dependencies {
			if _, exists := edges[prerequisite]; !exists {
				edges[prerequisite] = nil
			}
		}
	}
	for child, parent := range g.Parents {
		edges[parent] = append(edges[parent], child)
		if _, exists := edges[child]; !exists {
			edges[child] = nil
		}
	}
	return edges
}

func hasCompletionCycle(edges map[TaskID][]TaskID) bool {
	incoming := make(map[TaskID]int, len(edges))
	for _, targets := range edges {
		for _, task := range targets {
			incoming[task]++
		}
	}
	var ready []TaskID
	for task := range edges {
		if incoming[task] == 0 {
			ready = append(ready, task)
		}
	}
	for i := 0; i < len(ready); i++ {
		for _, task := range edges[ready[i]] {
			incoming[task]--
			if incoming[task] == 0 {
				ready = append(ready, task)
			}
		}
	}
	return len(ready) != len(edges)
}
