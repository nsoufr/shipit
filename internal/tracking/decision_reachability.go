package tracking

func (d HumanDecision) input() DecisionInput {
	return DecisionInput{Action: d.Action, Actor: d.Actor, Plan: d.Plan, PR: d.PR}
}

func (d HumanDecision) reachableFromCreation(external, needsEdit bool, accepts func(workflowState) bool) bool {
	return history.reaches(external, d.ReviewedRevision, d.Version-1, needsEdit, func(source workflowState) bool {
		if source.linked != (d.PR != (PRRevision{})) {
			return false
		}
		result, ok := source.decide(d.Action, d.Plan != (PlanVersion{}))
		return ok && (accepts == nil || accepts(result))
	})
}

// ReachesFirstResult checks the origin and resulting position of a validated
// first decision with a returned task.
func (d HumanDecision) ReachesFirstResult(task Task) bool {
	return d.Version == 1 && d.ReachesResult(task)
}

// ReachesResult checks the origin and resulting position of a validated
// decision receipt whose task and decision subjects already agree.
func (d HumanDecision) ReachesResult(task Task) bool {
	return d.reachableFromCreation(task.ExternalReview, task.Description != task.OriginalReport, func(result workflowState) bool {
		return result.phase == task.Phase && result.status == task.Status
	})
}

// reachesCurrentTask validates the latest decision against its materialized
// task. Both rows and the reviewed revision have already been validated.
func (d HumanDecision) reachesCurrentTask(task Task) bool {
	remaining := task.Revision - d.ReviewedRevision - 1
	if d.RecordedAt.Before(task.CreatedAt) || d.RecordedAt.After(task.UpdatedAt) ||
		remaining == 0 && !d.RecordedAt.Equal(task.UpdatedAt) {
		return false
	}

	canReach := func(editBefore bool, budget uint64) bool {
		return d.reachableFromCreation(task.ExternalReview, editBefore, func(result workflowState) bool {
			start := result.task()
			start.PR, start.Stopped = d.PR, d.Action == Stop
			if result.planned {
				start.Plan = d.Plan
			}
			if result.authorized {
				start.BuildDecisionVersion = d.Version
			}
			return start.Plan == task.Plan && workflowReachesWithoutDecision(start, task.PR, budget, func(reached Task) bool {
				return reached.Phase == task.Phase && reached.Status == task.Status &&
					reached.BuildDecisionVersion == task.BuildDecisionVersion
			})
		})
	}

	// A changed description requires an edit somewhere in the history.
	// It can account for an extra revision on either side of the decision.
	needsEdit := task.Description != task.OriginalReport
	return canReach(needsEdit, remaining) || needsEdit && remaining > 0 && canReach(false, remaining-1)
}

// ReachableAfter reports whether the reviewed revision of a validated decision
// allows a path from the result of the validated, consecutive predecessor.
func (d HumanDecision) ReachableAfter(previous HumanDecision) bool {
	if d.ReviewedRevision <= previous.ReviewedRevision || previous.Action == Stop {
		return false
	}
	start := decisionResult(Task{
		Plan: previous.Plan, PR: previous.PR,
		ExternalReview: previous.Plan == (PlanVersion{}),
	}, previous.input())
	// The predecessor itself consumed one revision. Task edits can account for
	// any additional revisions beyond those required by the workflow.
	return workflowReachesWithoutDecision(start, d.PR, d.ReviewedRevision-previous.ReviewedRevision-1, func(task Task) bool {
		return checkDecision(task, d.input()) == nil
	})
}

func workflowReachesWithoutDecision(start Task, targetPR PRRevision, budget uint64, accepts func(Task) bool) bool {
	if start.PR.Identity != "" && start.PR.Identity != targetPR.Identity {
		return false
	}
	// A plan and external-review flag cannot change without a decision.
	// Visit only workflow positions, heads and Build authority. One other
	// head is enough to model a change away from and back to the target.
	otherPR := PRRevision{Identity: targetPR.Identity, Revision: targetPR.Revision + "/"}
	type state struct {
		position     workflowPosition
		pr           PRRevision
		buildAllowed bool
	}
	type candidate struct {
		task  Task
		steps uint64
	}
	var queue []candidate
	seen := make(map[state]bool)
	enqueue := func(task Task, steps uint64) {
		key := state{workflowPosition{task.Phase, task.Status}, task.PR, task.BuildDecisionVersion != 0}
		if !seen[key] {
			seen[key] = true
			queue = append(queue, candidate{task, steps})
		}
	}
	enqueue(start, 0)
	for i := 0; i < len(queue); i++ {
		current := queue[i]
		task := current.task
		if task.PR == targetPR && accepts(task) {
			return true
		}
		if task.Stopped || current.steps == budget {
			continue
		}
		if task.PR != (PRRevision{}) {
			nextPR := targetPR
			if task.PR == targetPR {
				nextPR = otherPR
			}
			enqueue(prRevisionResult(task, nextPR), current.steps+1)
		}
		position := workflowPosition{task.Phase, task.Status}
		for step, rule := range workflowSteps {
			if rule.from != position || task.Phase == PhaseBuild && task.BuildDecisionVersion == 0 {
				continue
			}
			pr := task.PR
			if step.reportsBuildResult() {
				// The reported result can itself link the PR or change its head.
				pr = targetPR
				if step == ReportBuildReady && pr == (PRRevision{}) {
					continue
				}
			}
			enqueue(workflowStepResult(task, step, rule.to, pr), current.steps+1)
		}
	}
	return false
}
