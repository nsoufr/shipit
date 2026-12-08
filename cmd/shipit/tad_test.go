package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestTADCLI(t *testing.T) {
	f := newCLIFixture(t)
	got := f.call(t, "tad", "--help")
	if got.code != 0 || !strings.Contains(got.out, "run") || !strings.Contains(got.out, "skip") ||
		!strings.Contains(got.out, "reschedule") {
		t.Fatalf("monitoring commands missing from the public CLI: %+v", got)
	}
}

func TestTADSchedulingCLISmoke(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	identity, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	commit := buildFixtureGit(t, repo, "rev-parse", "HEAD")
	for _, dir := range []string{f.data, f.config} {
		sessionOK(t, os.Mkdir(dir, 0700))
	}
	settingsText := fmt.Sprintf(`{"version":1,"projects":{%q:{"tad_offsets_seconds":[0,10,20]}}}`, identity.ID)
	settingsPath := filepath.Join(f.config, "config.json")
	sessionOK(t, os.WriteFile(settingsPath, []byte(settingsText), 0600))
	settings, err := config.Load(settingsPath)
	sessionOK(t, err)
	db, err := store.Open(filepath.Join(f.data, "shipit.db"))
	sessionOK(t, err)
	clock := time.Date(2026, 1, 20, 15, 0, 0, 0, time.UTC)
	local := tracking.NewLocal(db, func() time.Time { return clock })
	owner := identity.ID
	_, err = local.CreateProject(owner, tracking.ProjectDraft{Name: "Monitoring fixture"})
	sessionOK(t, err)
	repository, err := local.EnsureProjectRepository(identity)
	sessionOK(t, err)
	_, err = local.EnableProjectExecution(owner, 0, "Fixture")
	sessionOK(t, err)
	task, err := local.CreateTask(owner, tracking.NewTask{Title: "Released update", OriginalReport: "Keep the prior endpoint working."})
	sessionOK(t, err)
	transition := func(step tracking.WorkflowStep, pr tracking.PRRevision) {
		t.Helper()
		task, err = local.TransitionTask(owner, task.ID, task.Revision, step, pr)
		sessionOK(t, err)
	}
	transition(tracking.QueueShaping, tracking.PRRevision{})
	transition(tracking.StartShaping, tracking.PRRevision{})
	transition(tracking.AwaitShapingDecision, tracking.PRRevision{})
	artifacts, err := tracking.OpenArtifacts(local, f.data)
	sessionOK(t, err)
	artifact, err := artifacts.CreateArtifact(owner, task.ID, tracking.ArtifactDraft{Title: "Reviewed plan"},
		strings.NewReader("After rollout, inspect the endpoint health on the read-only dashboard."))
	sessionOK(t, err)
	relationships, generation, err := local.GetReviewedTaskRelationships(owner, task.ID)
	sessionOK(t, err)
	decisionInput := tracking.DecisionInput{Action: tracking.Release, Actor: "Shaping reviewer",
		Plan: tracking.PlanVersion{ArtifactID: artifact.ID, Version: artifact.Version}, Review: tracking.ReleaseReview{
			SourceCommit: commit, GraphRevision: relationships.ReviewRevision(owner, task.ID, generation),
		}}
	released, release, err := local.RecordHumanDecisionWithSource(owner, task.ID, task.Revision, decisionInput, repository)
	sessionOK(t, err)
	task = released
	pull := scm.PullRequest{Repository: scm.Repository{Owner: "fixture", Name: "monitoring", ID: 24}, Number: 15}
	pr := (tracking.BuildPull{Number: pull.Number, Head: commit}).Revision(pull.Repository)
	transition(tracking.StartBuild, tracking.PRRevision{})
	transition(tracking.ReportBuildReady, pr)
	sessionOK(t, local.RecordPRObservation(t.Context(), task, tracking.PRObservation{}, tracking.PRObservation{
		Pull: pull, PullID: 101, State: tracking.PRMerged, Head: commit, Base: commit,
		Merge: tracking.PRMergeReceipt{Revision: commit},
	}, nil))
	reservations := local.Reservations(settings)
	probe, created, err := reservations.BeginProbe(owner, config.Route{Harness: config.Codex}, commit)
	sessionOK(t, err)
	if !created {
		t.Fatal("fixture probe was not newly prepared")
	}
	const caveat = "Fixture runtime credentials are untested."
	candidate := &tracking.ProbeCandidate{
		Script: "#!/bin/sh\n# synthetic observation fixture\n", Sources: []tracking.ProbeSource{{Path: "README.md", Blob: commit}},
		Services: []string{"api"}, Environments: []string{"production"}, Observations: []string{"Fixture rollout authority"},
		Gaps: []string{caveat}, GapRequirements: []tracking.ProbeGapRequirement{{Index: 1, Gap: caveat, Kind: tracking.ProbeGapRuntimeUntested}},
		Syntax: "passed", Protocol: tracking.ProbeProtocol,
	}
	_, err = local.UpdateProbe(owner, probe.ID, tracking.ProbePrepared, tracking.ProbeLaunching, "", nil, "")
	sessionOK(t, err)
	_, err = local.UpdateProbe(owner, probe.ID, tracking.ProbeLaunching, tracking.ProbeReady, "", candidate, "child-reaped-group-absent")
	sessionOK(t, err)
	shown, err := local.ShowProbe(owner, probe.ID)
	sessionOK(t, err)
	_, err = local.AcceptProbe(owner, probe.ID, shown.Token)
	sessionOK(t, err)
	launch, err := reservations.BeginDelivery(owner, task.ID, pull)
	sessionOK(t, err)
	sessionOK(t, local.StartDelivery(launch.Attempt))
	result := tracking.DeliveryResult{State: tracking.DeliveryDeployed, Revision: commit, DeploymentID: "fixture-rollout", ActualAt: clock,
		Evidence: []string{"exact fixture rollout"}}
	sessionOK(t, local.FinishDelivery(launch.Attempt, true, "", &result))
	sessionOK(t, db.Close())

	scope := []string{"--project-id", string(owner), "--task-id", string(task.ID)}
	call := func(action string, flags ...string) cliResult {
		t.Helper()
		return f.call(t, append(append([]string{"tad", action}, scope...), flags...)...)
	}
	show := func(flags ...string) tracking.TADView {
		t.Helper()
		return successJSON[tracking.TADView](t, f, append(append([]string{"tad", "list"}, scope...), flags...)...)
	}
	stop := startCLIDaemon(t, f.command(t, "daemon"), f.run)
	initial := show()
	gap := call("list")
	if gap.code != 0 || !strings.Contains(gap.out, "Monitoring setup is incomplete.") ||
		!strings.Contains(gap.out, "Reviewed monitoring instructions are missing.") {
		t.Fatalf("expected actionable monitoring gaps: %+v", gap)
	}
	if s := initial.Schedule; s == nil || s.PlanVersion != 0 || s.Jobs[0].State != tracking.TADSetupGap || len(s.Jobs) != 3 ||
		s.Attempt != launch.Attempt.ID || initial.Source.ReleaseDecision != release.Version {
		t.Fatalf("genuine receipt did not create visible setup windows: %+v", initial)
	}
	planFlags := []string{"--revision", strconv.FormatUint(initial.TaskRevision, 10), "--plan-version", "0", "--actor", "Reviewed",
		"--instructions", "Inspect the health dashboard.", "--environment", "production", "--capability", "Read-only dashboard",
		"--offsets", "0,10,20", "--release-artifact", string(artifact.ID), "--release-version", "1", "--release-decision", strconv.FormatUint(release.Version, 10)}
	p := call("plan", planFlags...)
	if p.code != 0 || !strings.Contains(p.out, "Monitoring plan 1") {
		t.Fatalf("could not publish reviewed source: %+v", p)
	}
	next := show()
	s := next.Schedule
	if s == nil || s.PlanVersion != 1 || s.Jobs[0].State != tracking.TADMissed || s.Jobs[1].State != tracking.TADMissed ||
		s.Jobs[2].State != tracking.TADMissed || !s.Anchor.Equal(clock) {
		t.Fatalf("late plan synthesized a current observation: %+v", next)
	}
	old := show("--schedule-id", initial.Schedule.ID)
	if old.Schedule.Jobs[0].State != tracking.TADSuperseded || old.Schedule.Jobs[0].Due != s.Jobs[0].Due {
		t.Fatalf("version-zero windows were overwritten: %+v", old)
	}
	shownHuman := call("list")
	if shownHuman.code != 0 || !strings.Contains(shownHuman.out, "actual_deployment") || !strings.Contains(shownHuman.out, "Window 1 missed") {
		t.Fatalf("human inspection hides due windows: %+v", shownHuman)
	}
	window := func(n int) []string {
		return []string{"--schedule-id", s.ID, "--window", strconv.Itoa(n)}
	}
	decide := func(action string, n int, additional ...string) {
		t.Helper()
		flags := append(window(n), "--revision", strconv.FormatUint(s.Jobs[n-1].Revision, 10), "--actor", "Reviewer")
		r := call(action, append(flags, additional...)...)
		if r.code != 0 || !strings.Contains(r.out, "Recorded "+action) {
			t.Fatalf("decision request %s did not succeed: %+v", action, r)
		}
	}
	decide("run", 1)
	decide("skip", 2)
	later := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	decide("reschedule", 3, "--at", later.Format(time.RFC3339))
	current := show().Schedule
	if current.Jobs[0].State != tracking.TADRequested || current.Jobs[1].State != tracking.TADSkipped ||
		current.Jobs[2].Intent != later || current.Jobs[2].Due != s.Jobs[2].Due {
		t.Fatalf("monitoring decisions lost original times: %+v", current)
	}
	history := call("history", append(window(1), "--limit", "1")...)
	if history.code != 0 || !strings.Contains(history.out, "Recorded run decision 1") {
		t.Fatalf("missing human decision history: %+v", history)
	}
	stop(syscall.SIGTERM)
	restarted := startCLIDaemon(t, f.command(t, "daemon"), f.run)
	defer restarted(syscall.SIGTERM)
	after := show().Schedule
	if after.Jobs[0].State != tracking.TADMissed || after.Jobs[0].Decision != 1 ||
		after.Jobs[1].State != tracking.TADSkipped || after.Jobs[2].State != tracking.TADScheduled {
		t.Fatalf("startup did not recover only genuinely missed unsent intent: %+v", after)
	}
	record := successJSON[tracking.Task](t, f, append([]string{"task", "get"}, scope...)...)
	if record.Phase != tracking.PhaseQA || record.Delivery.State != tracking.DeliveryDeployed {
		t.Fatalf("monitoring changed delivery or QA history: %+v", record)
	}
	t.Log("real daemon and bbolt restart preserved released source, delivery, original due times, and unsent monitoring intent")
}

func TestTADCLIArgumentRejection(t *testing.T) {
	owner := strings.Repeat("1", 64)
	task := strings.Repeat("2", 32)
	schedule := strings.Repeat("3", 32)
	scope := []string{"--project-id", owner, "--task-id", task}
	window := append(append([]string{}, scope...), "--schedule-id", schedule, "--window", "1")
	fixture := newCLIFixture(t)
	for _, tc := range []struct {
		name  string
		flags []string
	}{
		{"unknown command", []string{"alien"}},
		{"invalid task", []string{"list", "--task-id", "bad"}},
		{"two scopes", append([]string{"list", "--repo", "."}, scope...)},
		{"unexpected positional", append(append([]string{"list"}, scope...), "positional")},
		{"bad schedule ID", append(append([]string{"list"}, scope...), "--schedule-id", "invalid")},
		{"invalid project", []string{"list", "--project-id", "bad", "--task-id", task}},
		{"invalid offset", append(append([]string{"plan"}, scope...), "--offsets", "invalid")},
		{"duplicate field", append(append([]string{"plan"}, scope...), "--actor", "First", "--actor", "Second")},
		{"missing expected plan version", append(append([]string{"plan"}, scope...), "--revision", "1", "--actor", "Invoker")},
		{"invalid decision window", append(append([]string{"skip"}, scope...), "--schedule-id", schedule, "--window", "9")},
		{"missing decision actor", append(append([]string{"run"}, window...), "--revision", "2")},
		{"invalid date", append(append([]string{"reschedule"}, window...), "--revision", "2", "--actor", "Reviewer", "--at", "tomorrow")},
		{"invalid time precision", append(append([]string{"reschedule"}, window...), "--revision", "2", "--actor", "Reviewer", "--at", "2026-02-03T00:00:00.1234567891Z")},
		{"invalid history page", append(append([]string{"history"}, window...), "--limit", "101")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := fixture.call(t, append([]string{"tad"}, tc.flags...)...)
			want := 2
			if tc.name == "invalid project" || tc.name == "invalid history page" {
				want = 4
			}
			if result.code != want || result.out != "" {
				t.Fatalf("invalid input reached the daemon: %+v", result)
			}
		})
	}
	for _, action := range []string{"list", "plan", "history", "run", "skip", "reschedule"} {
		help := fixture.call(t, "tad", action, "--help")
		if help.code != 0 || !strings.Contains(help.out, "tad "+action) {
			t.Fatalf("help for %s = %+v", action, help)
		}
	}
	sessionOK(t, os.Mkdir(fixture.config, 0700))
	sessionOK(t, os.WriteFile(filepath.Join(fixture.config, "config.json"), []byte("{"), 0600))
	result := fixture.call(t, append([]string{"tad", "list"}, scope...)...)
	if result.code == 0 || result.out != "" || !strings.Contains(strings.ToLower(result.errOut), "configuration") {
		t.Fatalf("invalid settings produced a successful view: %+v", result)
	}
}
