package tracking

import (
	"math"
	"math/bits"
)

// The caller binds the exact plan and PR in a workflow receipt to the request.
// For the unseen prefix only their presence matters. Every linked state in a
// candidate history can use the reported PR identity, and every effective
// authorization uses the head and plan selected by its last decision. A head
// change clears that authorization even when it restores an earlier head.
// Task validation already binds a nonzero authorization to the exact latest
// decision ordinal. The graph establishes whether that decision could grant it.
type workflowState struct {
	workflowPosition
	external, planned, linked, authorized bool
	// stopped marks the result of a Stop decision, which takes no steps
	// until a decision reopens or completes the task.
	stopped              bool
	investigationRetried bool
}

func stateOf(task Task) workflowState {
	return workflowState{
		workflowPosition: workflowPosition{task.Phase, task.Status},
		external:         task.ExternalReview,
		planned:          task.Plan != (PlanVersion{}),
		linked:           task.PR != (PRRevision{}),
		authorized:       task.BuildDecisionVersion != 0,
		stopped:          task.Stopped,
	}
}

// halted reports whether only a decision can move the state.
func (state workflowState) halted() bool { return state.task().halted() }

// retriesInvestigation reports whether a return to shaping from the state
// retries a failed investigation.
func (state workflowState) retriesInvestigation() bool {
	return state.workflowPosition == workflowPosition{PhaseShaping, StatusFailed}
}

// Placeholder subjects let the graph use the same decision and result rules
// as Local. Each unseen release can select the plan needed by the visible row.
var historyPlan = PlanVersion{ArtifactID: "00000000000000000000000000000001", Version: 1}
var historyPR = PRRevision{Identity: "pr", Revision: "head"}

func (state workflowState) task() Task {
	task := Task{Phase: state.phase, Status: state.status, ExternalReview: state.external}
	if state.planned {
		task.Plan = historyPlan
	}
	if state.linked {
		task.PR = historyPR
	}
	if state.authorized {
		task.BuildDecisionVersion = 1
	}
	task.Stopped = state.stopped
	return task
}

func (state workflowState) step(step WorkflowStep, linked bool) (workflowState, bool) {
	rule := workflowSteps[step]
	if state.halted() || state.workflowPosition != rule.from || state.phase == PhaseBuild && !state.authorized ||
		linked != state.linked && (!step.reportsBuildResult() || !linked) ||
		step == ReportBuildReady && !linked {
		return workflowState{}, false
	}
	var pr PRRevision
	if linked {
		pr = historyPR
	}
	return stateOf(workflowStepResult(state.task(), step, rule.to, pr)), true
}

func (state workflowState) changeHead() workflowState {
	// The old head can always be chosen distinct from the new head.
	return stateOf(prRevisionResult(state.task(), historyPR))
}

func (state workflowState) decide(action DecisionAction, planned bool) (workflowState, bool) {
	input := DecisionInput{Action: action}
	if planned {
		input.Plan = historyPlan
	}
	task := state.task()
	if checkDecision(task, input) != nil {
		return workflowState{}, false
	}
	return stateOf(decisionResult(task, input)), true
}

// ReachesStepResult checks the source of a step for a task receipt whose
// scope, exact subjects and revision increment have already been checked.
func (task Task) ReachesStepResult(revision uint64, step WorkflowStep) bool {
	outcome := stateOf(task)
	return graphForInvestigationRetry(task.LastInvestigationRetry).reaches(task.origin(), revision, task.DecisionVersion, task.needsWorkflowEdit(), func(source workflowState) bool {
		got, ok := source.step(step, outcome.linked)
		return ok && got == outcome
	})
}

// ReachesPRObservationResult checks a linked receipt with the requested PR.
func (task Task) ReachesPRObservationResult(revision uint64) bool {
	if task.halted() || revision == math.MaxUint64 || (task.Revision != revision && task.Revision != revision+1) {
		return false
	}
	outcome := stateOf(task)
	return graphForInvestigationRetry(task.LastInvestigationRetry).reaches(task.origin(), revision, task.DecisionVersion, task.needsWorkflowEdit(), func(source workflowState) bool {
		if !source.linked || source.halted() {
			return false
		}
		if task.Revision == revision {
			return source == outcome
		}
		return source.changeHead() == outcome
	})
}

// ReachesSplitResult checks the workflow revision budget of a validated
// split receipt. The live parent can change without changing that budget.
func (task Task) ReachesSplitResult() bool {
	graph := graphForInvestigationRetry(task.LastInvestigationRetry)
	retry := task.LastInvestigationRetry != ""
	target := stateOf(task)
	return graph.reachesWithRetry(splitOrigin, task.Revision, task.DecisionVersion, task.needsWorkflowEdit(), retry, func(reached workflowState) bool {
		return reached == target
	})
}

func (task Task) needsWorkflowEdit() bool {
	return task.Description != task.OriginalReport || task.Split.Title != "" && task.Title != task.Split.Title
}

// A shortest path between decisions traverses only finitely many states.
// Bookkeeping edits can fill any unused task revisions without changing a
// state. No-op observations and artifact writes need no edge in this graph.
func workflowDistances(start workflowState) map[workflowState]uint64 {
	costs := map[workflowState]uint64{start: 0}
	queue := []workflowState{start}
	for i := 0; i < len(queue); i++ {
		current := queue[i]
		visit := func(next workflowState) {
			next.investigationRetried = start.investigationRetried
			if _, seen := costs[next]; !seen {
				costs[next] = costs[current] + 1
				queue = append(queue, next)
			}
		}
		if current.linked && !current.halted() {
			visit(current.changeHead())
		}
		for step := range workflowSteps {
			for _, linked := range []bool{false, true} {
				if next, ok := current.step(step, linked); ok {
					visit(next)
				}
			}
		}
	}
	return costs
}

type workflowHistory struct {
	withoutDecisions []map[workflowState]uint64
	decisions        [64][][]uint64 // entry i represents exactly 2^i decisions
}

type workflowOrigin int

const (
	internalOrigin workflowOrigin = iota
	externalOrigin
	splitOrigin
)

func (task Task) origin() workflowOrigin {
	if task.ExternalReview {
		return externalOrigin
	}
	if task.Split != (SplitOrigin{}) {
		return splitOrigin
	}
	return internalOrigin
}

// An external review can start on the observed head because its original
// head is unconstrained by either the task or the active reservation.
func (o workflowOrigin) task(pr PRRevision) Task {
	switch o {
	case externalOrigin:
		return Task{Phase: PhaseQA, Status: StatusQueued, ExternalReview: true, PR: pr}
	case splitOrigin:
		return Task{Phase: PhaseShaping, Status: StatusWaitingForUser}
	default:
		return Task{Phase: PhaseBacklog, Status: StatusQueued}
	}
}

var history = newWorkflowHistory(false)
var investigationHistory = newWorkflowHistory(true)

func graphForInvestigationRetry(retry RunID) *workflowHistory {
	if retry != "" {
		return &investigationHistory
	}
	return &history
}

func newWorkflowHistory(investigationRetries bool) workflowHistory {
	anchored := []workflowState{
		internalOrigin: stateOf(internalOrigin.task(PRRevision{})),
		externalOrigin: stateOf(externalOrigin.task(historyPR)),
		splitOrigin:    stateOf(splitOrigin.task(PRRevision{})),
	}
	indices := map[workflowState]int{anchored[internalOrigin]: int(internalOrigin), anchored[externalOrigin]: int(externalOrigin), anchored[splitOrigin]: int(splitOrigin)}
	var result workflowHistory
	var transitions []map[int]uint64
	for i := 0; i < len(anchored); i++ {
		distances := workflowDistances(anchored[i])
		result.withoutDecisions = append(result.withoutDecisions, distances)
		next := make(map[int]uint64)
		for source, cost := range distances {
			// Stop and Complete halt the task until a decision reopens it.
			for _, action := range decisionOrder {
				retried := action == ReturnToShaping && source.retriesInvestigation()
				if retried && !investigationRetries {
					continue
				}
				target, ok := source.decide(action, source.planned || action == Release)
				if !ok {
					continue
				}
				target.investigationRetried = source.investigationRetried || retried
				j, known := indices[target]
				if !known {
					j = len(anchored)
					indices[target] = j
					anchored = append(anchored, target)
				}
				if old, ok := next[j]; !ok || cost+1 < old {
					next[j] = cost + 1
				}
			}
		}
		transitions = append(transitions, next)
	}
	result.decisions[0] = make([][]uint64, len(anchored))
	for i, row := range transitions {
		costs := unreachableCosts(len(anchored))
		for j, cost := range row {
			costs[j] = cost
		}
		result.decisions[0][i] = costs
	}
	for i := 1; i < len(result.decisions); i++ {
		previous := result.decisions[i-1]
		result.decisions[i] = make([][]uint64, len(anchored))
		for j, row := range previous {
			result.decisions[i][j] = workflowCostsAfter(row, previous)
		}
	}
	return result
}

func unreachableCosts(size int) []uint64 {
	costs := make([]uint64, size)
	for i := range costs {
		costs[i] = math.MaxUint64
	}
	return costs
}

// Use minimum summed revision costs to compose two path segments. A cost
// of MaxUint64 or more cannot fit in any task's reviewed revision budget.
func workflowCostsAfter(from []uint64, edges [][]uint64) []uint64 {
	costs := unreachableCosts(len(from))
	for i, first := range from {
		for j, second := range edges[i] {
			if cost, carry := bits.Add64(first, second, 0); carry == 0 {
				costs[j] = min(costs[j], cost)
			}
		}
	}
	return costs
}

// reachesFromOriginWithoutDecisions checks a validated current task against
// the shortest paths that never require a human decision.
func (graph *workflowHistory) reachesFromOriginWithoutDecisions(task Task, claim Reservation) bool {
	target := stateOf(task)
	needsEdit := task.needsWorkflowEdit()
	if reservedRevision := claim.TaskRevision; reservedRevision != 0 {
		start := task.origin().task(task.PR)
		return workflowReachesThroughReservation(start, task.PR, reservedRevision-1, task.Revision-reservedRevision, needsEdit, claim.qaRunningStage(), func(reached Task) bool {
			return stateOf(reached) == target
		})
	}
	steps, reachable := graph.withoutDecisions[task.origin()][target]
	// Creation starts at revision one. A known content change needs an edit.
	minimumRevision := steps + 1
	if needsEdit {
		minimumRevision++
	}
	return reachable && task.Revision >= minimumRevision
}

func (graph *workflowHistory) reaches(origin workflowOrigin, revision, count uint64, needsEdit bool, accepts func(workflowState) bool) bool {
	return graph.reachesWithRetry(origin, revision, count, needsEdit, false, accepts)
}

func (graph *workflowHistory) reachesWithRetry(origin workflowOrigin, revision, count uint64, needsEdit, retryRequired bool, accepts func(workflowState) bool) bool {
	if count >= revision {
		return false
	}
	costs := unreachableCosts(len(graph.withoutDecisions))
	costs[origin] = 0
	// A task update can change both fields before any workflow operation
	// without changing the workflow state. Reserve that revision if required.
	if needsEdit {
		costs[origin] = 1
	}
	for i := 0; count != 0; i, count = i+1, count>>1 {
		if count&1 != 0 {
			costs = workflowCostsAfter(costs, graph.decisions[i])
		}
	}
	budget := revision - 1
	for i, cost := range costs {
		if cost > budget {
			continue
		}
		for state, tail := range graph.withoutDecisions[i] {
			if retryRequired && !state.investigationRetried {
				continue
			}
			state.investigationRetried = false
			if tail <= budget-cost && accepts(state) {
				return true
			}
		}
	}
	return false
}
