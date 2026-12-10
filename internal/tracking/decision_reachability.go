package tracking

import "cmp"

func (d HumanDecision) investigationRetry() RunID {
	return cmp.Or(d.InvestigationFailure, d.PriorInvestigationRetry)
}

func (d HumanDecision) input() DecisionInput {
	return DecisionInput{Action: d.Action, Actor: d.Actor, Plan: d.Plan, PR: d.PR}
}

// matchesSource reports whether a return to shaping records exactly what
// its source requires: a failed investigation to retry, or a reopening of a
// stopped or completed task.
func (d HumanDecision) matchesSource(source workflowState) bool {
	return d.Action != ReturnToShaping ||
		source.retriesInvestigation() == (d.InvestigationFailure != "") && source.halted() == d.Reopened
}

func (d HumanDecision) reachableFromCreation(origin workflowOrigin, needsEdit bool, accepts func(workflowState) bool) bool {
	return d.reachableFromCreationWithReservation(origin, needsEdit, Reservation{}, accepts)
}

func (d HumanDecision) reachableFromCreationWithReservation(origin workflowOrigin, needsEdit bool, claim Reservation, accepts func(workflowState) bool) bool {
	reservedRevision := claim.TaskRevision
	canDecide := func(source workflowState) bool {
		if source.linked != (d.PR != (PRRevision{})) ||
			reservedRevision == d.ReviewedRevision && !eligibilityStatus(source.task(), claim.qaRunningStage()) {
			return false
		}
		if !d.matchesSource(source) {
			return false
		}
		result, ok := source.decide(d.Action, d.Plan != (PlanVersion{}))
		return ok && (accepts == nil || accepts(result))
	}
	// A first decision fixes the whole preceding interval as decision-free.
	// Earlier positions remain unknown when other decisions preceded this one.
	if d.Version == 1 && reservedRevision != 0 && reservedRevision < d.ReviewedRevision {
		start := origin.task(d.PR)
		return workflowReachesThroughReservation(start, d.PR, reservedRevision-1, d.ReviewedRevision-reservedRevision, needsEdit, claim.qaRunningStage(), func(source Task) bool {
			return canDecide(stateOf(source))
		})
	}
	return graphForInvestigationRetry(d.PriorInvestigationRetry).reaches(origin, d.ReviewedRevision, d.Version-1, needsEdit, canDecide)
}

// ReachesFirstResult checks the origin and resulting position of a validated
// first decision with a returned task.
func (d HumanDecision) ReachesFirstResult(task Task) bool {
	return d.Version == 1 && d.ReachesResult(task)
}

// ReachesResult checks the origin and resulting position of a validated
// decision receipt whose task and decision subjects already agree.
func (d HumanDecision) ReachesResult(task Task) bool {
	if d.investigationRetry() != task.LastInvestigationRetry || d.SplitChild != (task.origin() == splitOrigin) {
		return false
	}
	return d.reachableFromCreation(task.origin(), task.needsWorkflowEdit(), func(result workflowState) bool {
		return result.phase == task.Phase && result.status == task.Status
	})
}

// reachesCurrentTask validates the latest decision against its materialized
// task. Both rows and the reviewed revision have already been validated.
func (d HumanDecision) reachesCurrentTask(task Task) bool {
	return d.reachesCurrentTaskWithReservation(task, Reservation{})
}

func (d HumanDecision) reachesCurrentTaskWithReservation(task Task, claim Reservation) bool {
	resultRevision := d.ReviewedRevision + 1
	remaining := task.Revision - resultRevision
	// The decision is a lower time bound for reservations on its result or
	// later revisions. Task writes do not consult reservation timestamps.
	if d.RecordedAt.Before(task.CreatedAt) || d.RecordedAt.After(task.UpdatedAt) ||
		remaining == 0 && !d.RecordedAt.Equal(task.UpdatedAt) ||
		claim.TaskRevision >= resultRevision && claim.ReservedAt.Before(d.RecordedAt) {
		return false
	}
	matches := func(reached Task) bool {
		return reached.Phase == task.Phase && reached.Status == task.Status &&
			reached.BuildDecisionVersion == task.BuildDecisionVersion
	}
	canReach := func(editBefore, editAfter bool) bool {
		return d.reachableFromCreationWithReservation(task.origin(), editBefore, claim, func(result workflowState) bool {
			start := result.task()
			start.PR, start.Stopped = d.PR, d.Action == Stop
			if result.planned {
				start.Plan = d.Plan
			}
			if result.authorized {
				start.BuildDecisionVersion = d.Version
			}
			if start.Plan != task.Plan {
				return false
			}
			if claim.TaskRevision >= resultRevision {
				return workflowReachesThroughReservation(start, task.PR, claim.TaskRevision-resultRevision, task.Revision-claim.TaskRevision, editAfter, claim.qaRunningStage(), matches)
			}
			budget := remaining
			if editAfter {
				budget--
			}
			return workflowReachesWithoutDecision(start, task.PR, budget, matches)
		})
	}

	// A known content change requires one edit somewhere in the history.
	// It can account for an extra revision on either side of the decision.
	needsEdit := task.needsWorkflowEdit()
	return canReach(needsEdit, false) || needsEdit && remaining > 0 && canReach(false, true)
}

// ReachableAfter reports whether the reviewed revision of a validated decision
// allows a path from the result of the validated, consecutive predecessor.
func (d HumanDecision) ReachableAfter(previous HumanDecision) bool {
	if d.ReviewedRevision <= previous.ReviewedRevision || d.PriorInvestigationRetry != previous.investigationRetry() ||
		d.SplitChild != previous.SplitChild || !d.maintainsHandoff(previous) {
		return false
	}
	// A reopening predecessor started from a halted task.
	start := decisionResult(Task{
		Plan: previous.Plan, PR: previous.PR, Stopped: previous.Reopened,
		ExternalReview: previous.Action == RetryQA && previous.Plan == (PlanVersion{}),
	}, previous.input())
	// The predecessor itself consumed one revision. Task edits can account for
	// any additional revisions beyond those required by the workflow.
	return workflowReachesWithoutDecision(start, d.PR, d.ReviewedRevision-previous.ReviewedRevision-1, func(task Task) bool {
		if !d.matchesSource(stateOf(task)) {
			return false
		}
		return checkDecision(task, d.input()) == nil
	})
}

func workflowReachesWithoutDecision(start Task, targetPR PRRevision, budget uint64, accepts func(Task) bool) bool {
	return visitWorkflowWithoutDecisions(start, targetPR, budget, func(task Task, _ uint64) bool {
		return task.PR == targetPR && accepts(task)
	})
}

// The claim must name an admissible state compatible with both ends of the path.
// Edits can fill unused revisions without affecting the workflow position.
func workflowReachesThroughReservation(start Task, targetPR PRRevision, before, after uint64, needsEdit, correctness bool, accepts func(Task) bool) bool {
	return visitWorkflowWithoutDecisions(start, targetPR, before, func(task Task, steps uint64) bool {
		if task.halted() || !eligibilityStatus(task, correctness) {
			return false
		}
		var editCost uint64
		if needsEdit && steps == before {
			editCost = 1
		}
		return editCost <= after && workflowReachesWithoutDecision(task, targetPR, after-editCost, accepts)
	})
}

func visitWorkflowWithoutDecisions(start Task, targetPR PRRevision, budget uint64, visit func(Task, uint64) bool) bool {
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
		if visit(task, current.steps) {
			return true
		}
		if task.halted() || current.steps == budget {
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
