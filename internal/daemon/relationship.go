package daemon

import (
	"context"
	"slices"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const (
	relationshipAttach   = "relationship.attach"
	relationshipDetach   = "relationship.detach"
	relationshipReparent = "relationship.reparent"
	dependencyAdd        = "relationship.add_dependency"
	dependencyRemove     = "relationship.remove_dependency"
	relationshipGet      = "relationship.get"
)

// RelationshipChange acknowledges one requested graph operation, including
// successful no-ops. Read GetTaskRelationships for a graph snapshot.
type RelationshipChange struct {
	ProjectID        project.ID      `json:"project_id"`
	TaskID           tracking.TaskID `json:"task_id"`
	Action           string          `json:"action"`
	ExpectedParentID tracking.TaskID `json:"expected_parent_id,omitempty"`
	ParentID         tracking.TaskID `json:"parent_id,omitempty"`
	PrerequisiteID   tracking.TaskID `json:"prerequisite_id,omitempty"`
}

// RelationshipSnapshot holds the scoped direct relationships from one graph read.
type RelationshipSnapshot struct {
	ProjectID project.ID      `json:"project_id"`
	TaskID    tracking.TaskID `json:"task_id"`
	tracking.TaskRelationships
	GraphGeneration uint64 `json:"graph_generation,omitempty"`
	GraphRevision   string `json:"graph_revision"`
}

type attachParams struct {
	taskScope
	ParentID tracking.TaskID `json:"parent_id"`
}

type detachParams struct {
	taskScope
	ExpectedParentID tracking.TaskID `json:"expected_parent_id"`
}

type reparentParams struct {
	detachParams
	ParentID tracking.TaskID `json:"parent_id"`
}

type dependencyParams struct {
	taskScope
	PrerequisiteID tracking.TaskID `json:"prerequisite_id"`
}

func dispatchRelationship(ctx context.Context, local *tracking.Local, req request) (any, errorCode) {
	switch req.Method {
	case relationshipAttach:
		return track(ctx, req.Params, func(p attachParams) (RelationshipChange, error) {
			err := local.AttachTask(p.ProjectID, p.TaskID, p.ParentID)
			return p.ack(req.Method, "", p.ParentID, ""), err
		})
	case relationshipDetach:
		return track(ctx, req.Params, func(p detachParams) (RelationshipChange, error) {
			err := local.DetachTask(p.ProjectID, p.TaskID, p.ExpectedParentID)
			return p.ack(req.Method, p.ExpectedParentID, "", ""), err
		})
	case relationshipReparent:
		return track(ctx, req.Params, func(p reparentParams) (RelationshipChange, error) {
			err := local.ReparentTask(p.ProjectID, p.TaskID, p.ExpectedParentID, p.ParentID)
			return p.ack(req.Method, p.ExpectedParentID, p.ParentID, ""), err
		})
	case dependencyAdd, dependencyRemove:
		edit := local.AddDependency
		if req.Method == dependencyRemove {
			edit = local.RemoveDependency
		}
		return track(ctx, req.Params, func(p dependencyParams) (RelationshipChange, error) {
			err := edit(p.ProjectID, p.TaskID, p.PrerequisiteID)
			return p.ack(req.Method, "", "", p.PrerequisiteID), err
		})
	default: // relationshipGet
		return track(ctx, req.Params, func(p taskScope) (RelationshipSnapshot, error) {
			graph, generation, err := local.GetReviewedTaskRelationships(p.ProjectID, p.TaskID)
			return RelationshipSnapshot{ProjectID: p.ProjectID, TaskID: p.TaskID, TaskRelationships: tracking.TaskRelationships{
				ParentID: graph.ParentID, ChildIDs: nonNilIDs(graph.ChildIDs),
				DependencyIDs: nonNilIDs(graph.DependencyIDs), DependentIDs: nonNilIDs(graph.DependentIDs),
			}, GraphGeneration: generation, GraphRevision: graph.ReviewRevision(p.ProjectID, p.TaskID, generation)}, err
		})
	}
}

func nonNilIDs(ids []tracking.TaskID) []tracking.TaskID {
	if ids == nil {
		return []tracking.TaskID{}
	}
	return ids
}

func (c Client) AttachTask(ctx context.Context, owner project.ID, child, parent tracking.TaskID) (RelationshipChange, error) {
	scope := taskScope{projectScope{owner}, child}
	return editRelationship(ctx, c, relationshipAttach, attachParams{scope, parent}, scope.ack(relationshipAttach, "", parent, ""), parent)
}

func (c Client) DetachTask(ctx context.Context, owner project.ID, child, expectedParent tracking.TaskID) (RelationshipChange, error) {
	scope := taskScope{projectScope{owner}, child}
	return editRelationship(ctx, c, relationshipDetach, detachParams{scope, expectedParent}, scope.ack(relationshipDetach, expectedParent, "", ""), expectedParent)
}

func (c Client) ReparentTask(ctx context.Context, owner project.ID, child, expectedParent, parent tracking.TaskID) (RelationshipChange, error) {
	scope := taskScope{projectScope{owner}, child}
	params := reparentParams{detachParams{scope, expectedParent}, parent}
	ack := scope.ack(relationshipReparent, expectedParent, parent, "")
	return editRelationship(ctx, c, relationshipReparent, params, ack, expectedParent, parent)
}

func (c Client) AddDependency(ctx context.Context, owner project.ID, task, prerequisite tracking.TaskID) (RelationshipChange, error) {
	scope := taskScope{projectScope{owner}, task}
	return editRelationship(ctx, c, dependencyAdd, dependencyParams{scope, prerequisite}, scope.ack(dependencyAdd, "", "", prerequisite), prerequisite)
}

func (c Client) RemoveDependency(ctx context.Context, owner project.ID, task, prerequisite tracking.TaskID) (RelationshipChange, error) {
	scope := taskScope{projectScope{owner}, task}
	return editRelationship(ctx, c, dependencyRemove, dependencyParams{scope, prerequisite}, scope.ack(dependencyRemove, "", "", prerequisite), prerequisite)
}

func (p taskScope) ack(method string, expected, parent, prerequisite tracking.TaskID) RelationshipChange {
	return RelationshipChange{p.ProjectID, p.TaskID, method, expected, parent, prerequisite}
}

func editRelationship[P any](ctx context.Context, c Client, method string, params P, want RelationshipChange, ids ...tracking.TaskID) (RelationshipChange, error) {
	if !want.ProjectID.Valid() || !want.TaskID.Valid() {
		return RelationshipChange{}, tracking.ErrInvalid
	}
	for _, id := range ids {
		if !id.Valid() || id == want.TaskID {
			return RelationshipChange{}, tracking.ErrInvalid
		}
	}
	return callTracking(ctx, c, method, params, func(got RelationshipChange) bool { return got == want }, true)
}

func (c Client) GetTaskRelationships(ctx context.Context, owner project.ID, task tracking.TaskID) (RelationshipSnapshot, error) {
	scope := taskScope{projectScope{owner}, task}
	if !scope.valid() {
		return RelationshipSnapshot{}, tracking.ErrInvalid
	}
	return callTracking(ctx, c, relationshipGet, scope, func(g RelationshipSnapshot) bool {
		return g.ProjectID == owner && g.TaskID == task && validRelationships(task, g.TaskRelationships) &&
			g.GraphRevision == g.TaskRelationships.ReviewRevision(owner, task, g.GraphGeneration)
	}, false)
}

func validRelationships(task tracking.TaskID, graph tracking.TaskRelationships) bool {
	if graph.ParentID != "" && (!graph.ParentID.Valid() || graph.ParentID == task) {
		return false
	}
	for _, ids := range [][]tracking.TaskID{graph.ChildIDs, graph.DependencyIDs, graph.DependentIDs} {
		if ids == nil {
			return false
		}
		var previous tracking.TaskID
		for _, id := range ids {
			if !id.Valid() || id == task || id <= previous {
				return false
			}
			previous = id
		}
	}
	// A parent and a dependent wait on this task. Children and
	// prerequisites wait at the opposite end of this task's edges.
	for _, id := range graph.ChildIDs {
		_, dependent := slices.BinarySearch(graph.DependentIDs, id)
		if id == graph.ParentID || dependent {
			return false
		}
	}
	for _, id := range graph.DependencyIDs {
		_, dependent := slices.BinarySearch(graph.DependentIDs, id)
		if id == graph.ParentID || dependent {
			return false
		}
	}
	return true
}
