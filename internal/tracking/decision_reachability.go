package tracking

func (d HumanDecision) input() DecisionInput {
	return DecisionInput{Action: d.Action, Actor: d.Actor, Plan: d.Plan, PR: d.PR}
}

func (d HumanDecision) reachableFromCreation(external bool, task *Task) bool {
	needsEdit := task != nil && task.Description != task.OriginalReport
	return history.reaches(external, d.ReviewedRevision, d.Version-1, needsEdit, func(source workflowState) bool {
		if source.linked != (d.PR != (PRRevision{})) {
			return false
		}
		result, ok := source.decide(d.Action, d.Plan != (PlanVersion{}))
		return ok && (task == nil || result.phase == task.Phase && result.status == task.Status)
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
	return d.reachableFromCreation(task.ExternalReview, &task)
}

// ReachableAfter reports whether the reviewed revision of a validated decision
// allows a path from the result of the validated, consecutive predecessor.
func (d HumanDecision) ReachableAfter(previous HumanDecision) bool {
	if d.ReviewedRevision <= previous.ReviewedRevision || previous.Action == Stop ||
		previous.PR.Identity != "" && previous.PR.Identity != d.PR.Identity {
		return false
	}
	start := decisionResult(Task{
		Plan: previous.Plan, PR: previous.PR,
		ExternalReview: previous.Plan == (PlanVersion{}),
	}, previous.input())
	// The predecessor itself consumed one revision. Task edits can account for
	// any additional revisions beyond those required by the workflow.
	return decisionReachable(start, d.input(), d.ReviewedRevision-previous.ReviewedRevision-1)
}

func decisionReachable(start Task, input DecisionInput, budget uint64) bool {
	// The selected plan and external-review flag cannot change between
	// decisions. Visit only workflow positions, heads and Build authority.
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
		if task.PR == input.PR && checkDecision(task, input) == nil {
			return true
		}
		if current.steps == budget {
			continue
		}
		// A shortest path needs only the original and target heads. An
		// intermediate head would add revisions, and requeueing QA at the
		// target head directly leaves the same decision options.
		if task.PR != (PRRevision{}) && task.PR != input.PR {
			enqueue(prRevisionResult(task, input.PR), current.steps+1)
		}
		position := workflowPosition{task.Phase, task.Status}
		for step, rule := range workflowSteps {
			if rule.from != position || task.Phase == PhaseBuild && task.BuildDecisionVersion == 0 {
				continue
			}
			pr := task.PR
			if step.reportsBuildResult() {
				// The reported result can itself link the PR or change its head.
				pr = input.PR
				if step == ReportBuildReady && pr == (PRRevision{}) {
					continue
				}
			}
			enqueue(workflowStepResult(task, step, rule.to, pr), current.steps+1)
		}
	}
	return false
}
