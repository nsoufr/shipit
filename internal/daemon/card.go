package daemon

import (
	"context"
	"os"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const (
	cardMove   = "task.move"
	cardReport = "task.report"
)

type cardParams struct {
	taskRevisionParams
	tracking.CardUpdate
}

func dispatchCard(ctx context.Context, local *tracking.Local, configFile string, req request) (any, errorCode) {
	return track(ctx, req.Params, func(p cardParams) (tracking.CardReceipt, error) {
		if req.Method == cardReport && p.RunID == "" {
			p.RunID = req.flowRun
		}
		view, err := effectiveUserFlow(ctx, local, configFile, p.ProjectID)
		if err != nil {
			return tracking.CardReceipt{}, err
		}
		return local.UpdateCard(view, p.TaskID, p.Revision, p.CardUpdate, req.Method == cardReport)
	})
}

func (c Client) MoveCard(ctx context.Context, owner project.ID, task tracking.TaskID, revision uint64, input tracking.CardUpdate) (tracking.CardReceipt, error) {
	return c.updateCard(ctx, owner, task, revision, input, cardMove)
}

func (c Client) ReportCard(ctx context.Context, owner project.ID, task tracking.TaskID, revision uint64, input tracking.CardUpdate) (tracking.CardReceipt, error) {
	return c.updateCard(ctx, owner, task, revision, input, cardReport)
}

func (c Client) updateCard(ctx context.Context, owner project.ID, task tracking.TaskID, revision uint64, input tracking.CardUpdate, method string) (tracking.CardReceipt, error) {
	scope := taskScope{projectScope{owner}, task}
	if !scope.valid() || revision == 0 || !input.Valid(method == cardReport) {
		return tracking.CardReceipt{}, tracking.ErrInvalid
	}
	var reportedStatus tracking.Status
	kind := tracking.CardMoved
	if method == cardReport {
		kind = tracking.CardReported
		reportedStatus = input.Status
	}
	valid := func(r tracking.CardReceipt) bool {
		t, a := r.Task, r.Audit
		phase := input.Phase
		if phase == "" {
			phase = a.PreviousPhase
		}
		return scope.matches(t) && updatedRevision(revision, t.Revision) && t.Phase == phase && t.Status == input.TargetStatus() &&
			a.Kind == kind && a.ProjectID == owner && a.TaskID == task && a.Actor == input.Actor &&
			a.Summary == input.Summary && a.ReportedStatus == reportedStatus && (a.RunID == input.RunID || method == cardReport && input.RunID == "" && os.Getenv(FlowLeaseEnv) != "" && a.RunID.Valid()) && a.Revision == t.Revision &&
			a.At.Equal(t.UpdatedAt) && a.Phase == t.Phase && a.Status == t.Status && a.PreviousPhase != "" && a.PreviousStatus != ""
	}
	return callTracking(ctx, c, method, cardParams{taskRevisionParams{scope, revision}, input}, valid, true)
}
