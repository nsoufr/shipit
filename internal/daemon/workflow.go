package daemon

import (
	"context"
	"math"
	"slices"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const (
	externalReviewCreate = "workflow.create_external_review"
	workflowStep         = "workflow.step"
	prObserve            = "workflow.observe_pr"
	decisionRecord       = "decision.record"
	decisionGet          = "decision.get"
	decisionList         = "decision.list"
)

type taskRevisionParams struct {
	taskScope
	Revision uint64 `json:"revision"`
}

type externalReviewParams struct {
	newTaskDraft
	PR tracking.PRRevision `json:"pr"`
}

type workflowStepParams struct {
	taskRevisionParams
	Step tracking.WorkflowStep `json:"step"`
	Plan tracking.PlanVersion  `json:"plan,omitzero"`
	PR   tracking.PRRevision   `json:"pr,omitzero"`
}

type prObservationParams struct {
	taskRevisionParams
	PR tracking.PRRevision `json:"pr"`
}

type decisionParams struct {
	taskRevisionParams
	tracking.DecisionInput
}

type decisionScope struct {
	taskScope
	Version uint64 `json:"version"`
}

// DecisionReceipt contains one decision and the task state committed with it.
type DecisionReceipt struct {
	Task     tracking.Task          `json:"task"`
	Decision tracking.HumanDecision `json:"decision"`
}

func dispatchWorkflow(ctx context.Context, local *tracking.Local, req request) (any, errorCode) {
	switch req.Method {
	case externalReviewCreate:
		return track(ctx, req.Params, func(p externalReviewParams) (tracking.Task, error) {
			return local.CreateExternalReview(p.ProjectID, p.NewTask, p.PR)
		})
	case workflowStep:
		return track(ctx, req.Params, func(p workflowStepParams) (tracking.Task, error) {
			return local.TransitionTaskForPlan(p.ProjectID, p.TaskID, p.Revision, p.Step, p.Plan, p.PR)
		})
	case prObserve:
		return track(ctx, req.Params, func(p prObservationParams) (tracking.Task, error) {
			return local.UpdatePRRevision(p.ProjectID, p.TaskID, p.Revision, p.PR)
		})
	case decisionRecord:
		return track(ctx, req.Params, func(p decisionParams) (DecisionReceipt, error) {
			task, decision, err := local.RecordHumanDecision(p.ProjectID, p.TaskID, p.Revision, p.DecisionInput)
			return DecisionReceipt{Task: task, Decision: decision}, err
		})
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

// CreateExternalReview records an unverified local PR identity and head.
func (c Client) CreateExternalReview(ctx context.Context, owner project.ID, draft tracking.NewTask, pr tracking.PRRevision) (tracking.Task, error) {
	if !owner.Valid() || !pr.Valid() || pr == (tracking.PRRevision{}) {
		return tracking.Task{}, tracking.ErrInvalid
	}
	priority := draft.Priority
	if priority == 0 {
		priority = tracking.P4
	}
	valid := func(t tracking.Task) bool {
		return t.ProjectID == owner && t.Revision == 1 && t.Valid() &&
			t.ExternalReview && t.Phase == tracking.PhaseQA && t.Status == tracking.StatusQueued && t.PR == pr &&
			t.Title == draft.Title && t.Description == draft.OriginalReport && t.OriginalReport == draft.OriginalReport &&
			t.Priority == priority && slices.Equal(t.Labels, draft.Labels)
	}
	return callTracking(ctx, c, externalReviewCreate, externalReviewParams{newTaskDraft{projectScope{owner}, draft}, pr}, valid, true)
}

// TransitionTask reports a deterministic step for the specified revision and subjects.
func (c Client) TransitionTask(ctx context.Context, owner project.ID, task tracking.TaskID, revision uint64,
	step tracking.WorkflowStep, plan tracking.PlanVersion, pr tracking.PRRevision) (tracking.Task, error) {
	scope := taskScope{projectScope{owner}, task}
	phase, status, known := step.Destination()
	if !scope.valid() || revision == 0 || !known || !plan.Valid() || !pr.Valid() ||
		(step == tracking.ReportBuildReady && pr == (tracking.PRRevision{})) {
		return tracking.Task{}, tracking.ErrInvalid
	}
	valid := func(t tracking.Task) bool {
		if !scope.matches(t) || !updatedRevision(revision, t.Revision) || t.Phase != phase || t.Status != status ||
			t.Plan != plan || t.PR != pr {
			return false
		}
		switch step {
		case tracking.QueueShaping:
			return t.PR == (tracking.PRRevision{}) && t.DecisionVersion == 0
		case tracking.StartBuild:
			return t.BuildDecisionVersion != 0
		case tracking.ReportBuildReady:
			return !t.ExternalReview
		default:
			return true
		}
	}
	params := workflowStepParams{taskRevisionParams{scope, revision}, step, plan, pr}
	return callTracking(ctx, c, workflowStep, params, valid, true)
}

// UpdatePRRevision records an unverified new head for the linked PR.
func (c Client) UpdatePRRevision(ctx context.Context, owner project.ID, task tracking.TaskID, revision uint64, pr tracking.PRRevision) (tracking.Task, error) {
	scope := taskScope{projectScope{owner}, task}
	if !scope.valid() || revision == 0 || !pr.Valid() || pr == (tracking.PRRevision{}) {
		return tracking.Task{}, tracking.ErrInvalid
	}
	valid := func(t tracking.Task) bool {
		if !scope.matches(t) || t.Stopped || t.PR != pr || revision == math.MaxUint64 {
			return false
		}
		return t.Revision == revision || (updatedRevision(revision, t.Revision) && t.BuildDecisionVersion == 0 &&
			(t.Phase == tracking.PhaseShaping || t.Phase == tracking.PhaseBuild ||
				t.Phase == tracking.PhaseQA && t.Status == tracking.StatusQueued))
	}
	return callTracking(ctx, c, prObserve, prObservationParams{taskRevisionParams{scope, revision}, pr}, valid, true)
}

// RecordHumanDecision records an explicit human action. The private socket
// trusts same-user callers and the actor label is unauthenticated audit text.
func (c Client) RecordHumanDecision(ctx context.Context, owner project.ID, task tracking.TaskID, revision uint64, input tracking.DecisionInput) (DecisionReceipt, error) {
	scope := taskScope{projectScope{owner}, task}
	if !scope.valid() || revision == 0 || !input.Valid() {
		return DecisionReceipt{}, tracking.ErrInvalid
	}
	valid := func(r DecisionReceipt) bool {
		t, d := r.Task, r.Decision
		return scope.matches(t) && updatedRevision(revision, t.Revision) &&
			scope.matchesDecision(d) && d.Version == t.DecisionVersion && d.ReviewedRevision == revision &&
			d.Action == input.Action && d.Actor == input.Actor && d.Plan == input.Plan &&
			d.PR == input.PR && t.PR == d.PR && t.UpdatedAt.Equal(d.RecordedAt) && matchesDecisionState(t, d)
	}
	return callTracking(ctx, c, decisionRecord, decisionParams{taskRevisionParams{scope, revision}, input}, valid, true)
}

func matchesDecisionState(t tracking.Task, d tracking.HumanDecision) bool {
	switch d.Action {
	case tracking.Release, tracking.Repair:
		return t.Plan == d.Plan && t.Phase == tracking.PhaseBuild && t.Status == tracking.StatusQueued &&
			t.BuildDecisionVersion == d.Version
	case tracking.RetryQA:
		return t.Plan == d.Plan && t.Phase == tracking.PhaseQA && t.Status == tracking.StatusQueued
	case tracking.ReturnToShaping:
		return t.Plan == (tracking.PlanVersion{}) && t.Phase == tracking.PhaseShaping && t.Status == tracking.StatusQueued
	default: // Stop
		return t.Plan == d.Plan && t.Stopped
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
	for i, item := range items {
		if !scope.matchesDecision(item) {
			return false
		}
		// A stop or a decision that used the last task revision ends the history.
		if (item.Action == tracking.Stop || item.ReviewedRevision == math.MaxUint64-1) && (i != len(items)-1 || page.NextCursor != "") {
			return false
		}
		if i > 0 && !validDecisionSuccessor(items[i-1], item) {
			return false
		}
	}
	return true
}

func validDecisionSuccessor(previous, next tracking.HumanDecision) bool {
	if !updatedRevision(previous.Version, next.Version) || next.ReviewedRevision <= previous.ReviewedRevision ||
		next.RecordedAt.Before(previous.RecordedAt) || previous.PR.Identity != "" && next.PR.Identity != previous.PR.Identity {
		return false
	}
	if previous.Action == tracking.ReturnToShaping {
		// Shaping has no selected plan and cannot link a new PR.
		return next.PR.Identity == previous.PR.Identity &&
			(next.Action == tracking.Release || next.Action == tracking.Stop && next.Plan == (tracking.PlanVersion{}))
	}
	// Only a return to shaping can clear the selection and allow another release.
	return next.Action != tracking.Release && next.Plan == previous.Plan
}
