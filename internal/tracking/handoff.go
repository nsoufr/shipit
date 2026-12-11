package tracking

import (
	"slices"

	"github.com/contribyard/shipit/internal/project"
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
