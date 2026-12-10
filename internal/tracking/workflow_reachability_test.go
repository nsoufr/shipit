package tracking_test

import (
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	tr "github.com/contribyard/shipit/internal/tracking"
)

type modelPosition struct {
	phase  tr.Phase
	status tr.Status
}

var (
	backlog       = modelPosition{tr.PhaseBacklog, tr.StatusQueued}
	shapingQueued = modelPosition{tr.PhaseShaping, tr.StatusQueued}
	shapingRun    = modelPosition{tr.PhaseShaping, tr.StatusRunning}
	shapingWait   = modelPosition{tr.PhaseShaping, tr.StatusWaitingForUser}
	buildQueued   = modelPosition{tr.PhaseBuild, tr.StatusQueued}
	buildRun      = modelPosition{tr.PhaseBuild, tr.StatusRunning}
	buildFailed   = modelPosition{tr.PhaseBuild, tr.StatusFailed}
	qaQueued      = modelPosition{tr.PhaseQA, tr.StatusQueued}
	qaRun         = modelPosition{tr.PhaseQA, tr.StatusRunning}
	qaFailed      = modelPosition{tr.PhaseQA, tr.StatusFailed}
	shipWait      = modelPosition{tr.PhaseShip, tr.StatusWaitingForUser}
	// Only a Complete decision reaches Ship/complete.
	shipComplete = modelPosition{tr.PhaseShip, tr.StatusComplete}
)

type modelTask struct {
	modelPosition
	count              uint64
	external, approved bool
	head               int
	// keptPlan is whether a completed task kept a selected plan.
	keptPlan bool
}

func (m modelTask) hasPlan() bool {
	if m.modelPosition == shipComplete {
		return m.keptPlan
	}
	return !m.external && (m.phase == tr.PhaseBuild || m.phase == tr.PhaseQA || m.phase == tr.PhaseShip)
}

// stopped tasks are blocked. Stopped and completed tasks take no steps.
func (m modelTask) stopped() bool { return m.status == tr.StatusBlocked }
func (m modelTask) halted() bool  { return m.stopped() || m.modelPosition == shipComplete }

var modelHeads = []tr.PRRevision{{}, {Identity: "test/repo#8", Revision: "a"}, {Identity: "test/repo#8", Revision: "b"}}
var modelPlan = tr.PlanVersion{ArtifactID: tr.ArtifactID(strings.Repeat("f", 32)), Version: 5}

func (m modelTask) task(revision uint64) tr.Task {
	task := tr.Task{Phase: m.phase, Status: m.status, Revision: revision, ExternalReview: m.external,
		DecisionVersion: m.count, PR: modelHeads[m.head]}
	if m.hasPlan() {
		task.Plan = modelPlan
	}
	if m.approved {
		task.BuildDecisionVersion = m.count
	}
	task.Stopped = m.stopped()
	return task
}

type modelMutation struct {
	result modelTask
	step   tr.WorkflowStep
	// A blank step denotes observing a PR rather than reporting a step.
	changed bool
}

type modelDecision struct {
	action   tr.DecisionAction
	count    uint64
	plan     bool
	head     int
	reopened bool
}

type modelDecisionReceipt struct {
	modelDecision
	result modelTask
}

// Enumerate revision by revision with two real PR heads. All transitions are
// written explicitly from the documented matrix, independent of the graph
// used by the validator. The test budget is small so it can keep every count.
func modelAtRevision(current map[modelTask]bool) (map[modelTask]bool, map[modelMutation]bool, map[modelDecisionReceipt]bool) {
	next := make(map[modelTask]bool)
	mutations := make(map[modelMutation]bool)
	decisions := make(map[modelDecisionReceipt]bool)
	for task := range current {
		next[task] = true // An ordinary edit advances the revision.
		step := func(action tr.WorkflowStep, position modelPosition, head int, approved bool) {
			result := modelTask{position, task.count, task.external, approved, head, false}
			mutations[modelMutation{result, action, true}] = true
			next[result] = true
		}
		decision := func(action tr.DecisionAction, position modelPosition, approved bool) {
			result := modelTask{position, task.count + 1, task.external, approved, task.head, position == shipComplete && task.hasPlan()}
			row := modelDecision{action, result.count, task.hasPlan() || action == tr.Release, task.head,
				action == tr.ReturnToShaping && task.halted()}
			decisions[modelDecisionReceipt{row, result}] = true
			next[result] = true
		}
		if task.halted() {
			// Only reopening or completing moves a stopped task. A
			// completed one can only reopen. External reviews never
			// return to shaping.
			if !task.external {
				decision(tr.ReturnToShaping, shapingWait, false)
			}
			if task.stopped() {
				decision(tr.Complete, shipComplete, false)
			}
			continue
		}
		if task.status == tr.StatusQueued || task.status == tr.StatusWaitingForUser || task.status == tr.StatusFailed {
			decision(tr.Complete, shipComplete, false)
		}
		if task.head != 0 {
			mutations[modelMutation{result: task}] = true
			result := task
			result.head, result.approved = 3-task.head, false
			if task.phase == tr.PhaseQA || task.phase == tr.PhaseShip {
				result.modelPosition = qaQueued
			}
			mutations[modelMutation{result: result, changed: true}] = true
			next[result] = true
		}
		decision(tr.Stop, modelPosition{task.phase, tr.StatusBlocked}, false)
		if task.hasPlan() {
			decision(tr.ReturnToShaping, shapingQueued, false)
		}
		switch task.modelPosition {
		case backlog:
			step(tr.QueueShaping, shapingQueued, 0, false)
		case shapingQueued:
			step(tr.StartShaping, shapingRun, task.head, false)
		case shapingRun:
			step(tr.AwaitShapingDecision, shapingWait, task.head, false)
		case shapingWait:
			decision(tr.Release, buildQueued, true)
		case buildQueued:
			if task.approved {
				step(tr.StartBuild, buildRun, task.head, true)
			}
		case buildRun:
			if task.approved {
				if task.head == 0 {
					step(tr.ReportBuildFailure, buildFailed, 0, false)
				}
				for _, head := range []int{1, 2} {
					step(tr.ReportBuildFailure, buildFailed, head, false)
					step(tr.ReportBuildReady, qaQueued, head, false)
				}
			}
		case buildFailed:
			decision(tr.Repair, buildQueued, true)
		case qaQueued:
			step(tr.StartQA, qaRun, task.head, false)
		case qaRun:
			step(tr.ReportQAFindings, qaFailed, task.head, false)
			step(tr.ReportQAIncomplete, qaFailed, task.head, false)
			step(tr.ReportQAPass, shipWait, task.head, false)
		case qaFailed:
			decision(tr.RetryQA, qaQueued, false)
			if !task.external {
				decision(tr.Repair, buildQueued, true)
			}
		}
	}
	return next, mutations, decisions
}

func TestWorkflowCausalityAgainstRevisionModel(t *testing.T) {
	const revisions = 23
	var operations [revisions]map[modelMutation]bool
	var receipts [revisions]map[modelDecisionReceipt]bool
	var records [revisions]map[modelDecision]bool
	current := map[modelTask]bool{
		{modelPosition: backlog}:                           true,
		{modelPosition: qaQueued, external: true, head: 1}: true,
		{modelPosition: qaQueued, external: true, head: 2}: true,
	}
	for i := range operations {
		current, operations[i], receipts[i] = modelAtRevision(current)
		records[i] = make(map[modelDecision]bool)
		for receipt := range receipts[i] {
			records[i][receipt.modelDecision] = true
		}
	}
	checks := 0
	for i := range operations {
		revision := uint64(i + 1)
		// The final model revision supplies the comparison set. Every earlier
		// legal path also fits at that revision by padding with ordinary edits.
		for mutation := range operations[revisions-1] {
			var actual bool
			result := mutation.result.task(revision)
			if mutation.changed {
				result.Revision++
			}
			if mutation.step == "" {
				actual = result.ReachesPRObservationResult(revision)
			} else {
				actual = result.ReachesStepResult(revision, mutation.step)
			}
			if want := operations[i][mutation]; actual != want {
				t.Fatalf("reviewed revision %d, mutation %+v: got %t, want %t", revision, mutation, actual, want)
			}
			checks++
		}
		for receipt := range receipts[revisions-1] {
			row := receipt.modelDecision
			d := tr.HumanDecision{
				Action: row.action, Version: row.count, ReviewedRevision: revision, PR: modelHeads[row.head],
				ProjectID: project.ID(strings.Repeat("8", 64)), TaskID: tr.TaskID(strings.Repeat("8", 32)),
				Actor: "Reviewer", RecordedAt: time.Unix(1, 0).UTC(), Reopened: row.reopened,
			}
			if row.action == tr.Complete {
				d.Note = "Delivered outside Shipit."
			}
			if row.plan {
				d.Plan = modelPlan
			}
			if want := records[i][row]; d.Valid() != want {
				t.Fatalf("decision %+v: want valid=%t", d, want)
			}
			result := receipt.result.task(revision + 1)
			if want := receipts[i][receipt]; d.ReachesResult(result) != want || d.ReachesFirstResult(result) != (d.Version == 1 && want) {
				t.Fatalf("decision %+v, result %+v: want reachable=%t", d, result, want)
			}
			checks += 2
		}
	}
	t.Logf("%d comparisons through reviewed revision %d with two concrete heads and both creation origins", checks, revisions)
}
