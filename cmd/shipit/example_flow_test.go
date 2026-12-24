package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestExampleFlowReplacesFixedCommandsCLI(t *testing.T) {
	f := newCLIFixture(t)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	owner := strings.Repeat("a", 64)
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", owner, "--name", "Example flow")
	card := successJSON[tracking.Task](t, f, "task", "create", "--project-id", owner, "--title", "Example card")
	for _, command := range [][]string{
		{"merge"}, {"pr-review"}, {"task", "decision", "stop"}, {"tad", "plan"}, {"project", "probe"}, {"task", "decision", "release"}, {"task", "workflow"},
	} {
		args := append([]string{"--json"}, command...)
		jsonError(t, f.call(t, append(args, "--help")...), 2, "invalid_arguments")
	}
	got := successJSON[tracking.CardReceipt](t, f, "task", "move", "--project-id", owner, "--task-id", string(card.ID),
		"--revision", "1", "--actor", "operator", "--phase", "ship", "--status", "complete")
	if got.Task.Phase != tracking.PhaseShip || got.Task.Status != tracking.StatusComplete || got.Audit.PreviousPhase != tracking.PhaseBacklog {
		t.Fatalf("unexpected move: %+v", got)
	}
}

func TestExampleFlowLinkedCardCLI(t *testing.T) {
	f := newCLIFixture(t)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	owner := strings.Repeat("d", 64)
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", owner, "--name", "Linked card")
	scope := []string{"--project-id", owner}
	create := func(args ...string) []string {
		return append(append([]string{"task", "create", "--title", "Review change"}, scope...), args...)
	}
	pr := "https://github.com/example/widgets/pull/42"
	card := successJSON[tracking.Task](t, f, create("--phase", "qa", "--pr-url", pr)...)
	if card.Phase != tracking.PhaseQA || card.Status != tracking.StatusQueued || card.PRURL != pr ||
		card.ExternalReview || card.PR != (tracking.PRRevision{}) || card.Plan != (tracking.PlanVersion{}) {
		t.Fatalf("expected a generic card with an HTTPS link: %+v", card)
	}
	for _, args := range [][]string{
		{"--phase", "unknown"}, {"--pr-url", "http://github.com/example/widgets/pull/42"},
		{"--pr-url", "https://token@github.com/example/widgets/pull/42"},
		{"--pr-url", "https://github.com/example/widgets/pull/42?token=fixture"},
		{"--pr-url", "https://github.com"},
		{"--pr-url", "https://github.com/example/with backslash\\x"},
	} {
		jsonError(t, f.call(t, append([]string{"--json"}, create(args...)...)...), 4, "invalid_input")
	}
	jsonError(t, f.call(t, append([]string{"--json"}, create("--phase", "")...)...), 2, "invalid_arguments")
	update := append([]string{"task", "update", "--task-id", string(card.ID), "--revision", "1"}, scope...)
	replacement := "https://github.com/example/widgets/pull/43"
	got := successJSON[tracking.Task](t, f, append(update, "--pr-url", replacement)...)
	if got.PRURL != replacement || got.Phase != card.Phase || got.Revision != card.Revision+1 {
		t.Fatalf("unexpected link update: %+v", got)
	}
	read := append([]string{"task", "get", "--task-id", string(card.ID)}, scope...)
	if human := f.call(t, read...); human.code != 0 || !strings.Contains(human.out, replacement) {
		t.Fatalf("expected the linked PR in human output: %+v", human)
	}
	unlink := append([]string{"task", "update", "--task-id", string(card.ID), "--revision", "2", "--pr-url="}, scope...)
	cleared := successJSON[tracking.Task](t, f, unlink...)
	if stored := successJSON[tracking.Task](t, f, read...); cleared.PRURL != "" || cleared.Revision != 3 || !reflect.DeepEqual(stored, cleared) {
		t.Fatalf("unexpected cleared link: %+v, stored %+v", cleared, stored)
	}
	if human := f.call(t, read...); human.code != 0 || strings.Contains(human.out, "Pull request") {
		t.Fatalf("expected no linked PR in human output: %+v", human)
	}
	jsonError(t, f.call(t, append([]string{"--json"}, append(update, "--pr-url", pr)...)...), 6, "conflict")
}

func TestExampleFlowReadsLegacyRecordsCLI(t *testing.T) {
	f := newCLIFixture(t)
	owner := project.ID(strings.Repeat("c", 64))
	// Prepare a historical database while the daemon is stopped.
	sessionOK(t, os.Mkdir(f.data, 0700))
	db, err := store.Open(filepath.Join(f.data, "shipit.db"))
	sessionOK(t, err)
	local := tracking.NewLocal(db, func() time.Time {
		return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	})
	_, err = local.CreateProject(owner, tracking.ProjectDraft{Name: "Historical fixture"})
	sessionOK(t, err)
	task, err := local.CreateTask(owner, tracking.NewTask{Title: "Previously stopped"})
	sessionOK(t, err)
	decision := tracking.HumanDecision{ProjectID: owner, TaskID: task.ID, Version: 1, ReviewedRevision: task.Revision,
		Action: tracking.Stop, Actor: "Previous operator", RecordedAt: task.UpdatedAt}
	stopped := task
	stopped.Revision, stopped.DecisionVersion, stopped.Status, stopped.Stopped = 2, 1, tracking.StatusBlocked, true
	taskRow, err := json.Marshal(stopped)
	sessionOK(t, err)
	decisionRow, err := json.Marshal(decision)
	sessionOK(t, err)
	sessionOK(t, db.Write([]store.Change{
		{Namespace: "tracking.tasks." + string(owner), Key: string(task.ID), Value: taskRow},
		{Namespace: "tracking.decisions." + string(owner) + "." + string(task.ID), Key: "0000000000000001", Value: decisionRow},
	}, []store.NewEvent{{Namespace: "historical-fixture"}}))
	sessionOK(t, db.Close())

	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	scope := []string{"--project-id", string(owner), "--task-id", string(task.ID)}
	checkDecision := func() {
		t.Helper()
		got := successJSON[tracking.HumanDecision](t, f, append(append([]string{"task", "decision", "get"}, scope...), "--version", "1")...)
		if !reflect.DeepEqual(got, decision) {
			t.Fatalf("stored decision changed: %+v, want %+v", got, decision)
		}
		page := successJSON[tracking.Page[tracking.HumanDecision]](t, f, append([]string{"task", "decision", "list"}, scope...)...)
		if len(page.Items) != 1 || !reflect.DeepEqual(page.Items[0], decision) {
			t.Fatalf("decision history changed: %+v", page)
		}
	}
	human := f.call(t, append([]string{"task", "decision", "list"}, scope...)...)
	if human.code != 0 || !strings.Contains(human.out, "Action: stop") || !strings.Contains(human.out, "Previous operator") {
		t.Fatalf("human history hid the stored decision: %+v", human)
	}
	before := successJSON[tracking.Task](t, f, append([]string{"task", "get"}, scope...)...)
	if before.Revision != stopped.Revision || before.Status != tracking.StatusBlocked || !before.Stopped {
		t.Fatalf("startup changed the historical card: %+v", before)
	}
	checkDecision()
	got := successJSON[tracking.CardReceipt](t, f, append(append([]string{"task", "move"}, scope...),
		"--revision", "2", "--actor", "operator", "--phase", "qa", "--status", "queued")...)
	if got.Task.Phase != tracking.PhaseQA || got.Task.DecisionVersion != decision.Version || got.Task.Stopped {
		t.Fatalf("move of historical card: %+v", got)
	}
	checkDecision()
}

func TestExampleFlowFormatsHistoricalEvidence(t *testing.T) {
	delivered := tracking.Task{Delivery: tracking.DeliveryOutcome{
		State: tracking.DeliveryDeployed, Aggregate: true,
		DeploymentID: "retained rollout", Revision: "archive-revision", TimeSource: "actual_deployment",
		Evidence: "archived observation", Reason: "archived delivery summary",
	}}
	for _, want := range []string{"All implementation children delivered", "retained rollout", "archive-revision", "archived observation", "archived delivery summary"} {
		if text := humanResult(delivered); !strings.Contains(text, want) {
			t.Fatalf("archived task lost %q: %s", want, text)
		}
	}
	release := tracking.HumanDecision{
		Action: tracking.Release, Plan: tracking.PlanVersion{ArtifactID: "archive-plan", Version: 2},
		Handoff: &tracking.ImplementationHandoff{ReleaseReview: tracking.ReleaseReview{SourceCommit: "archive-commit", GraphRevision: "archive-graph"}},
	}
	retry := tracking.HumanDecision{
		Action: tracking.RetryQA, PR: tracking.PRRevision{Identity: "some/project#7", Revision: "archive-head"},
		PRSource: "archived-intake", QABaseRecovery: &tracking.QABaseRecovery{
			Baseline: tracking.QAStageRef{Run: "archive-baseline"},
		},
	}
	for i, decision := range []tracking.HumanDecision{release, retry} {
		text := humanResult(decision)
		for _, want := range [][]string{{"archive-plan", "archive-commit", "archive-graph"},
			{"some/project#7", "archive-head", "archived-intake", "archive-baseline", "was queued"}}[i] {
			if !strings.Contains(text, want) {
				t.Fatalf("archived decision lost %q: %s", want, text)
			}
		}
	}
}
