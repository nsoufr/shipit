package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/contribyard/shipit/internal/tracking"
)

// decisionRefusals name why the daemon refused a decision or claim release.
// Conflicts exit 6 and transitions exit 4, like the generic codes they
// refine. decisionProblem replaces the message with the task's current
// subjects when it can read them.
var decisionRefusals = []struct {
	err error
	problem
}{
	{tracking.ErrDecisionRevision, problem{"decision_revision", "The task is at a different revision. Read it again and review its current state.", 6}},
	{tracking.ErrDecisionStopped, problem{"decision_stopped", "The task is stopped. Allowed: return-to-shaping, or complete when the work was done outside Shipit.", 4}},
	{tracking.ErrDecisionState, problem{"decision_state", "The task's phase and status do not allow that decision. Read the task for the decisions it allows.", 4}},
	{tracking.ErrDecisionPlan, problem{"decision_plan", "The plan subject is not the task's selected plan. Pass the task's plan exactly, or omit it when none is selected.", 6}},
	{tracking.ErrDecisionPlanHead, problem{"decision_plan_stale", "The plan version is not the artifact's current version. Review the current version and pass it.", 6}},
	{tracking.ErrDecisionPR, problem{"decision_pr", "The PR subject is not the task's linked PR. Pass the task's PR exactly with --pr-id and --pr-head, or omit both when none is linked.", 6}},
	{tracking.ErrDecisionClaim, problem{"decision_claim_held", "A run holds the task's execution claim. Wait for it to finish, record stop, or release the claim of an interrupted investigation with release-claim.", 6}},
	{tracking.ErrDecisionDelivered, problem{"decision_delivered", "The task already has a confirmed delivery, so it is complete.", 4}},
	{tracking.ErrDecisionChildren, problem{"decision_children", "The task has children that are neither delivered nor completed outside Shipit. Deliver or complete each child first.", 4}},
	{tracking.ErrClaimNotHeld, problem{"claim_not_held", "No interrupted investigation holds the task's claim, so there is nothing to release. Read the task.", 4}},
	{tracking.ErrClaimReleaseRecorded, problem{"claim_release_recorded", "A claim release was already recorded for the run with another revision, actor or note. Read it with the same input or the task.", 6}},
}

func decisionRefusal(err error) problem {
	for _, refusal := range decisionRefusals {
		if errors.Is(err, refusal.err) {
			return refusal.problem
		}
	}
	return problem{}
}

// decisionName is the CLI spelling of a decision.
func decisionName(action tracking.DecisionAction) string {
	return strings.ReplaceAll(string(action), "_", "-")
}

func allowedNames(task tracking.Task) string {
	var names []string
	for _, action := range tracking.AllowedDecisions(task) {
		names = append(names, decisionName(action))
	}
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// decisionProblem names the task's current subjects in a specific refusal.
func decisionProblem(read func() (tracking.Task, error), revision uint64, input tracking.DecisionInput, err error) error {
	refused := decisionRefusal(err)
	if err == nil || refused == (problem{}) {
		return err
	}
	task, readErr := read()
	if readErr != nil {
		return refused
	}
	refused.Message = decisionMessage(refused, task, revision, input)
	return refused
}

func decisionMessage(refused problem, task tracking.Task, revision uint64, input tracking.DecisionInput) string {
	name := decisionName(input.Action)
	position := fmt.Sprintf("%s/%s", task.Phase, task.Status)
	if task.CompletedOutside() {
		position += " (completed outside Shipit)"
	}
	switch refused.Code {
	case "decision_revision":
		return fmt.Sprintf("Task %s is at revision %d, not %d. Read it again and review its current state.", task.ID, task.Revision, revision)
	case "decision_stopped":
		return fmt.Sprintf("Task %s is already stopped by decision %d. Allowed: %s.", task.ID, task.DecisionVersion, allowedNames(task))
	case "decision_state":
		return fmt.Sprintf("%s is not allowed from %s. Allowed: %s.", name, position, allowedNames(task))
	case "decision_plan":
		if task.Plan == (tracking.PlanVersion{}) {
			return fmt.Sprintf("Task %s has no plan selected; omit --plan-artifact-id and --plan-version.", task.ID)
		}
		return fmt.Sprintf("Task %s has plan %s version %d selected; pass --plan-artifact-id %s --plan-version %d.",
			task.ID, task.Plan.ArtifactID, task.Plan.Version, task.Plan.ArtifactID, task.Plan.Version)
	case "decision_plan_stale":
		return fmt.Sprintf("Plan %s version %d is not that artifact's current version. Review its current version and pass it with --plan-version.",
			input.Plan.ArtifactID, input.Plan.Version)
	case "decision_pr":
		if task.PR == (tracking.PRRevision{}) {
			return fmt.Sprintf("Task %s has no linked PR; omit --pr-id and --pr-head.", task.ID)
		}
		return fmt.Sprintf("Task %s has PR %s at head %s; pass --pr-id %s --pr-head %s.", task.ID, task.PR.Identity, task.PR.Revision, task.PR.Identity, task.PR.Revision)
	case "decision_claim_held":
		return fmt.Sprintf("A run holds task %s's execution claim in %s, so %s cannot be recorded. Wait for the run, record stop, or use release-claim for an interrupted investigation.", task.ID, position, name)
	case "decision_delivered":
		return fmt.Sprintf("Task %s already has a confirmed delivery (deployment %s), so it is complete.", task.ID, task.Delivery.DeploymentID)
	case "decision_children":
		return fmt.Sprintf("Task %s has children that are neither delivered nor completed outside Shipit. Deliver or complete each child first; shipit task relationship get lists them.", task.ID)
	default:
		return refused.Message
	}
}
