package daemon

import (
	"context"
	"math"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const (
	decisionGet  = "decision.get"
	decisionList = "decision.list"
)

type taskRevisionParams struct {
	taskScope
	Revision uint64 `json:"revision"`
}

type decisionScope struct {
	taskScope
	Version uint64 `json:"version"`
}

func dispatchDecisionHistory(ctx context.Context, local *tracking.Local, req request) (any, errorCode) {
	switch req.Method {
	case decisionGet:
		return track(ctx, req.Params, func(p decisionScope) (tracking.HumanDecision, error) {
			return local.GetTaskDecision(p.ProjectID, p.TaskID, p.Version)
		})
	default: // decisionList
		return track(ctx, req.Params, func(p evidencePage) (tracking.Page[tracking.HumanDecision], error) {
			return local.ListTaskDecisions(p.ProjectID, p.TaskID, p.PageRequest)
		})
	}
}

// GetTaskDecision returns one immutable decision version scoped to a task.
func (c Client) GetTaskDecision(ctx context.Context, owner project.ID, task tracking.TaskID, version uint64) (tracking.HumanDecision, error) {
	scope := taskScope{projectScope{owner}, task}
	if !scope.valid() || version == 0 {
		return tracking.HumanDecision{}, tracking.ErrInvalid
	}
	return callTracking(ctx, c, decisionGet, decisionScope{scope, version}, func(d tracking.HumanDecision) bool {
		return scope.matchesDecision(d) && d.Version == version
	}, false)
}

// ListTaskDecisions pages through the task's immutable decision history.
func (c Client) ListTaskDecisions(ctx context.Context, owner project.ID, task tracking.TaskID, page tracking.PageRequest) (tracking.Page[tracking.HumanDecision], error) {
	scope := taskScope{projectScope{owner}, task}
	limit, err := page.EffectiveLimit()
	if err != nil || !scope.valid() {
		return tracking.Page[tracking.HumanDecision]{}, tracking.ErrInvalid
	}
	return callTracking(ctx, c, decisionList, evidencePage{scope, page}, func(got tracking.Page[tracking.HumanDecision]) bool {
		return validDecisionPage(scope, limit, page.Cursor, got)
	}, false)
}

func (s taskScope) matches(t tracking.Task) bool {
	return t.ProjectID == s.ProjectID && t.ID == s.TaskID && t.Valid()
}

func (s taskScope) matchesDecision(d tracking.HumanDecision) bool {
	return d.ProjectID == s.ProjectID && d.TaskID == s.TaskID && d.Valid()
}

func validDecisionPage(scope taskScope, limit int, cursor string, page tracking.Page[tracking.HumanDecision]) bool {
	items := page.Items
	if len(items) > limit || page.NextCursor != "" && (len(items) != limit || page.NextCursor == cursor) {
		return false
	}
	if len(items) != 0 && (items[0].Version == 1) != (cursor == "") {
		return false
	}
	observedVersions := make(map[tracking.ArtifactID]uint64, len(items))
	for i, item := range items {
		if !scope.matchesDecision(item) {
			return false
		}
		// A decision that used the last task revision ends the history.
		if item.ReviewedRevision == math.MaxUint64-1 && (i != len(items)-1 || page.NextCursor != "") {
			return false
		}
		if i > 0 && !validDecisionSuccessor(items[i-1], item) {
			return false
		}
		if plan := item.Plan; plan.Version != 0 {
			observed := observedVersions[plan.ArtifactID]
			if item.Action == tracking.Release && plan.Version < observed {
				return false
			}
			observedVersions[plan.ArtifactID] = max(observed, plan.Version)
		}
	}
	return true
}

func validDecisionSuccessor(previous, next tracking.HumanDecision) bool {
	return updatedRevision(previous.Version, next.Version) &&
		!next.RecordedAt.Before(previous.RecordedAt) && next.ReachableAfter(previous)
}
