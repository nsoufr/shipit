package tracking

import (
	"errors"
	"slices"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

// ReleaseReview names the graph revision and any Git commit presented to the user.
type ReleaseReview struct {
	SourceCommit  string `json:"source_commit"`
	GraphRevision string `json:"graph_revision"`
}

// Valid reports whether the review identifies both a source commit and a graph revision.
func (r ReleaseReview) Valid() bool {
	return ValidResourceCommit(r.SourceCommit) && project.ID(r.GraphRevision).Valid()
}

// ImplementationHandoff records the bound source and exact graph membership
// of an approved implementation unit. The decision and task carry the plan,
// PR, original scope, and any immutable parent plan reference separately.
type ImplementationHandoff struct {
	ReleaseReview
	Repository      ProjectRepository `json:"repository"`
	GraphGeneration uint64            `json:"graph_generation"`
	ParentID        TaskID            `json:"parent_id,omitempty"`
	PrerequisiteIDs []TaskID          `json:"prerequisite_ids"`
}

func (h ImplementationHandoff) valid(owner project.ID, task TaskID) bool {
	if !h.ReleaseReview.Valid() || h.Repository.ProjectID != owner || !h.Repository.Valid() ||
		h.ParentID != "" && (!h.ParentID.Valid() || h.ParentID == task) || h.PrerequisiteIDs == nil {
		return false
	}
	previous := TaskID("")
	for _, id := range h.PrerequisiteIDs {
		if !id.Valid() || id == task || id == h.ParentID || id <= previous {
			return false
		}
		previous = id
	}
	graph := TaskRelationships{ParentID: h.ParentID, DependencyIDs: h.PrerequisiteIDs}
	return h.GraphRevision == graph.ReviewRevision(owner, task, h.GraphGeneration)
}

func (d HumanDecision) maintainsHandoff(previous HumanDecision) bool {
	if d.Action == Release || d.Action == ReturnToShaping || d.Action == Stop {
		return true
	}
	if d.Handoff == nil || previous.Handoff == nil {
		return d.Handoff == nil && previous.Handoff == nil
	}
	a, b := d.Handoff, previous.Handoff
	return a.ReleaseReview == b.ReleaseReview && a.Repository == b.Repository && a.GraphGeneration == b.GraphGeneration &&
		a.ParentID == b.ParentID && slices.Equal(a.PrerequisiteIDs, b.PrerequisiteIDs)
}

func (l *Local) releaseHandoff(task Task, review ReleaseReview, verified ProjectRepository) (*ImplementationHandoff, []store.Condition, error) {
	key := string(task.ProjectID)
	repository, rawRepo, err := read(l.db, projectRepositoryNamespace, key, decodeProjectRepository)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, nil, err
	}
	conditions := []store.Condition{{Namespace: projectRepositoryNamespace, Key: key, Expected: rawRepo}}
	legacy := repository == (ProjectRepository{}) && review.SourceCommit == "" && task.Split == (SplitOrigin{})
	if !legacy && (review.SourceCommit == "" || repository == (ProjectRepository{}) || verified != repository) {
		return nil, nil, ErrInvalid
	}
	graph, rawGraph, err := l.readTaskGraph(task.ProjectID)
	if err != nil {
		return nil, nil, err
	}
	conditions = append(conditions, store.Condition{Namespace: relationshipNamespace, Key: key, Expected: rawGraph})
	relations := graph.relationships(task.ID)
	generation := graph.Generations[task.ID]
	if review.GraphRevision != "" && relations.ReviewRevision(task.ProjectID, task.ID, generation) != review.GraphRevision {
		return nil, nil, ErrConflict
	}
	if legacy {
		if graph.splitParents[task.ID] {
			return nil, nil, ErrTransition
		}
		return nil, conditions, nil
	}
	if len(relations.ChildIDs) != 0 {
		return nil, nil, ErrTransition
	}
	if task.Split != (SplitOrigin{}) {
		parent := Task{ProjectID: task.ProjectID, ID: task.Split.ParentID}
		if _, _, err := readCommittedPlanHead(l.db, parent, task.Split.SharedPlan); err != nil {
			return nil, nil, err
		}
		_, row, err := readArtifactVersion(l.db, parent.ProjectID, parent.ID, task.Split.SharedPlan.ArtifactID, task.Split.SharedPlan.Version)
		if err != nil {
			return nil, nil, err
		}
		conditions = append(conditions, store.Condition{Namespace: artifactVersionNamespace(parent.ProjectID, parent.ID, task.Split.SharedPlan.ArtifactID),
			Key: versionKey(task.Split.SharedPlan.Version), Expected: row})
	}
	return &ImplementationHandoff{ReleaseReview: review, Repository: repository, GraphGeneration: generation,
		ParentID: relations.ParentID, PrerequisiteIDs: append([]TaskID{}, relations.DependencyIDs...)}, conditions, nil
}

func (h ImplementationHandoff) matchesGraph(task Task, graph taskGraph) bool {
	return graph.relationships(task.ID).ReviewRevision(task.ProjectID, task.ID, graph.Generations[task.ID]) == h.GraphRevision
}

func (l *Local) currentHandoffGraph(task Task, handoff *ImplementationHandoff) ([]store.Condition, error) {
	graph, raw, err := l.readTaskGraph(task.ProjectID)
	if err != nil {
		return nil, err
	}
	if handoff == nil && graph.splitParents[task.ID] {
		return nil, ErrTransition
	}
	if handoff != nil && !handoff.matchesGraph(task, graph) {
		return nil, ErrConflict
	}
	return []store.Condition{{Namespace: relationshipNamespace, Key: string(task.ProjectID), Expected: raw}}, nil
}
