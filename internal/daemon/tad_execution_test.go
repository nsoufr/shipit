package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func setupTADDaemon(t *testing.T, route string) (qaDaemonFixture, tracking.Task, string) {
	t.Helper()
	f := prepareQADaemonFixture(t, "", true)
	// The deployed object is reachable from the trusted remote but is neither
	// the current default branch nor the original contributor head.
	deployer := filepath.Join(t.TempDir(), "deployment-source")
	fixtureGit(t, f.repo, "clone", "--branch=main", f.remote, deployer)
	fixtureGit(t, deployer, "commit", "--allow-empty", "-m", "exact deployment")
	deployed := fixtureGit(t, deployer, "rev-parse", "HEAD")
	fixtureGit(t, deployer, "push", f.remote, deployed+":refs/heads/verified-rollout")
	f.publication.observePull = func(out http.ResponseWriter, _ *http.Request) bool {
		fmt.Fprintf(out, `{"id":42,"number":1,"state":"closed","merged":true,"merge_commit_sha":%q,
			"head":{"ref":"contributor","sha":%q,"repo":null},
			"base":{"ref":"main","sha":%q,"repo":{"id":24,"full_name":"fixture/qa"}}}`, deployed, f.head, f.commit)
		return true
	}
	settingsData, err := os.ReadFile(f.cfg.ConfigFile)
	check(t, err)
	settingsData = bytes.Replace(settingsData, []byte(`"qa":{"harness":"codex","model":"qa-model"}`),
		[]byte(`"tad":`+route), 1)
	check(t, os.WriteFile(f.cfg.ConfigFile, settingsData, 0600))
	settings, err := config.Load(f.cfg.ConfigFile)
	check(t, err)
	task := seedReleasedTADTask(t, f, settings, deployed)
	return f, task, deployed
}

func TestTADExecutionSmoke(t *testing.T) {
	f, task, deployed := setupTADDaemon(t, `{"harness":"codex","model":"fixture-tad-exact"}`)
	statusPath := filepath.Join(t.TempDir(), "api-output")
	secondPath := filepath.Join(t.TempDir(), "edge-output")
	checks := []tracking.TADCheck{
		{ID: "api", Service: "fixture", Command: "/bin/cat " + qaShellQuote(statusPath), Expected: "healthy", Defect: "regressed"},
		{ID: "edge", Service: "fixture", Command: "/bin/cat " + qaShellQuote(secondPath), Expected: "healthy", Defect: "regressed"},
	}
	healthy := tracking.TADReading{Deployment: "verified-fixture", Revision: deployed, Environment: "production", Service: "fixture", Value: "healthy"}
	defect := healthy
	defect.Value = "regressed"
	check(t, os.WriteFile(statusPath, []byte(qaJSON(t, healthy)), 0600))
	check(t, os.WriteFile(secondPath, []byte(qaJSON(t, healthy)), 0600))
	f.cfg.nativeCodexPath = probeFixtureExecutable(t, tadFixtureNative(t, deployed, checks, healthy, defect))

	cancel, done := start(t, f.cfg)
	defer func() {
		if cancel != nil {
			cancel()
			stopped(t, done)
		}
	}()
	client := Client{RuntimeDir: f.cfg.RuntimeDir}
	initial := waitTADView(t, client, f, task.ID, func(view tracking.TADView) bool { return view.Schedule != nil })
	if initial.Schedule.Subject.MergedRevision != deployed {
		t.Fatalf("delivery probe did not observe the exact deployed revision: %+v", initial.Schedule)
	}
	plan, err := client.PublishTADPlan(t.Context(), f.owner, task.ID, initial.TaskRevision, 0, tracking.TADPlanInput{
		Actor: "Fixture reviewer", Source: initial.Source, Instructions: "Read the two approved synthetic production queries.",
		Environment: "production", Capability: tracking.TADShellCapability, Checks: checks, Offsets: []int64{0, 1, 2}})
	check(t, err)
	var defectTask tracking.TaskID
	for window := 1; window <= 3; window++ {
		if window == 2 {
			check(t, os.WriteFile(statusPath, []byte(qaJSON(t, defect)), 0600))
			// The second check exits nonzero. Its outcome cannot invalidate
			// the independently verified defect or certify edge health.
			check(t, os.Remove(secondPath))
		}
		view, err := client.InspectTAD(t.Context(), f.owner, task.ID, "")
		check(t, err)
		schedule := view.Schedule
		job := schedule.Jobs[window-1]
		if job.State != tracking.TADMissed || schedule.PlanVersion != plan.Version {
			t.Fatalf("late plan cannot backdate observations: %+v", view)
		}
		decision, err := client.DecideTAD(t.Context(), f.owner, task.ID, schedule.ID, window,
			tracking.TADDecisionInput{Action: tracking.TADRun, Actor: "Fixture operator", Revision: job.Revision})
		check(t, err)
		view = waitTADView(t, client, f, task.ID, func(view tracking.TADView) bool {
			return len(view.Attempts) == window && view.Attempts[window-1].Outcome != ""
		})
		attempt := view.Attempts[window-1]
		if attempt.Evidence == nil || !attempt.IntentAt.Equal(decision.IntentAt) || !attempt.DueAt.Equal(job.Due) ||
			attempt.ObservedAt.Before(attempt.IntentAt) || attempt.DueAt.Equal(attempt.ObservedAt) || attempt.LaunchAt.IsZero() ||
			attempt.Route.Model != "fixture-tad-exact" || len(attempt.Readings) != 2 {
			t.Fatalf("missing actual, requested or scheduled evidence: %+v", attempt)
		}
		var native bytes.Buffer
		_, err = client.ExportArtifact(t.Context(), f.owner, task.ID, attempt.Evidence.ID, attempt.Evidence.Version, &native)
		check(t, err)
		if !strings.Contains(native.String(), "command_execution") || !strings.Contains(native.String(), deployed) {
			t.Fatalf("missing immutable native evidence for %s", attempt.RunID)
		}
		if window == 1 {
			if attempt.Outcome != tracking.TADPassed || attempt.Readings[0].Outcome != tracking.TADPassed ||
				attempt.Readings[1].Outcome != tracking.TADPassed {
				t.Fatalf("genuine passing checks were not recognized: %+v", attempt)
			}
			continue
		}
		if attempt.Outcome != tracking.TADPartial || attempt.Readings[0].Outcome != tracking.TADDefect ||
			attempt.Readings[1].Outcome != tracking.TADInconclusive || !attempt.Readings[0].DefectTask.Valid() {
			t.Fatalf("incomplete checks did not preserve independent results: %+v", attempt)
		}
		if window == 2 {
			defectTask = attempt.Readings[0].DefectTask
		} else if defectTask != attempt.Readings[0].DefectTask {
			t.Fatal("a repeated observation created another Backlog task")
		}
	}
	cancel()
	stopped(t, done)
	cancel, done = start(t, f.cfg)
	view, err := client.InspectTAD(t.Context(), f.owner, task.ID, "")
	check(t, err)
	if len(view.Attempts) != 3 || view.Attempts[1].Readings[0].DefectTask != defectTask ||
		view.Attempts[2].Readings[0].DefectTask != defectTask || view.Attempts[2].RunID == view.Attempts[1].RunID {
		t.Fatalf("restart lost distinct evidence or deduplication: %+v", view)
	}
	report, err := client.GetTask(t.Context(), f.owner, defectTask)
	check(t, err)
	if report.Phase != tracking.PhaseBacklog || !strings.Contains(report.OriginalReport, string(task.ID)) {
		t.Fatalf("expected a causal Backlog link: %+v", report)
	}
	page, err := client.ListInboxEntries(t.Context(), f.owner, tracking.InboxFilter{}, tracking.PageRequest{})
	check(t, err)
	page.Items = slices.DeleteFunc(page.Items, func(entry tracking.InboxEntry) bool { return entry.Kind != tracking.InboxDefect })
	if len(page.Items) != 1 || page.Items[0].TaskID != defectTask || page.Items[0].ActionHint == "" {
		t.Fatalf("expected one actionable defect notice: %+v", page)
	}
	original, err := client.GetTask(t.Context(), f.owner, task.ID)
	check(t, err)
	if original.Delivery.State != tracking.DeliveryDeployed || original.Delivery.Revision != deployed || original.Phase != tracking.PhaseQA {
		t.Fatalf("monitoring rewrote delivery or workflow: %+v", original)
	}
	t.Log("verified native receipts, mixed outcomes and one linked defect across real daemon restart")
}

func seedReleasedTADTask(t *testing.T, f qaDaemonFixture, settings config.Config, deployed string) tracking.Task {
	t.Helper()
	db, err := store.Open(filepath.Join(f.cfg.DataDir, dbName))
	check(t, err)
	defer func() { check(t, db.Close()) }()
	local := tracking.NewLocal(db, nil)
	_, err = local.EnableProjectExecution(f.owner, 0, "Fixture")
	check(t, err)
	repo, err := local.GetProjectRepository(f.owner)
	check(t, err)
	task, err := local.CreateTask(f.owner, tracking.NewTask{Title: "Verified monitoring fixture"})
	check(t, err)
	advance := func(step tracking.WorkflowStep, pr tracking.PRRevision) {
		t.Helper()
		task, err = local.TransitionTask(f.owner, task.ID, task.Revision, step, pr)
		check(t, err)
	}
	advance(tracking.QueueShaping, tracking.PRRevision{})
	advance(tracking.StartShaping, tracking.PRRevision{})
	advance(tracking.AwaitShapingDecision, tracking.PRRevision{})
	arts, err := tracking.OpenArtifacts(local, f.cfg.DataDir)
	check(t, err)
	artifact, err := arts.CreateArtifact(f.owner, task.ID, tracking.ArtifactDraft{Title: "Released monitoring context"}, strings.NewReader("Verify only the fixture rollout."))
	check(t, err)
	relationships, generation, err := local.GetReviewedTaskRelationships(f.owner, task.ID)
	check(t, err)
	task, _, err = local.RecordHumanDecisionWithSource(f.owner, task.ID, task.Revision, tracking.DecisionInput{
		Action: tracking.Release, Actor: "Fixture reviewer", Plan: tracking.PlanVersion{ArtifactID: artifact.ID, Version: artifact.Version},
		Review: tracking.ReleaseReview{SourceCommit: f.commit, GraphRevision: relationships.ReviewRevision(f.owner, task.ID, generation)},
	}, repo)
	check(t, err)
	advance(tracking.StartBuild, tracking.PRRevision{})
	binding, _ := settings.BuildBinding(f.owner)
	pull := scm.PullRequest{Repository: binding.Repository, Number: 1}
	advance(tracking.ReportBuildReady, (tracking.BuildPull{Number: 1, Head: f.head}).Revision(pull.Repository))
	probe, _, err := local.Reservations(settings).BeginProbe(f.owner, config.Route{Harness: config.Codex}, f.commit)
	check(t, err)
	probeAnswer := probeInput(f.commit)
	result := tracking.DeliveryResult{State: tracking.DeliveryDeployed, DeploymentID: "verified-fixture", Revision: deployed,
		ActualAt: time.Now().UTC().Add(-time.Hour).Truncate(time.Second), Evidence: []string{"synthetic observed rollout"}}
	// The delivery worker runs these accepted bytes through the same process
	// supervisor used for real probes. Nothing is written to the provider.
	script := "#!/bin/sh\nprintf '%s\\n' " + codexShellLiteral(qaJSON(t, result)) + "\n"
	candidate := &tracking.ProbeCandidate{Script: script, Services: probeAnswer.Services, Environments: probeAnswer.Environments,
		Sources: []tracking.ProbeSource{{Path: "payload", Blob: f.commit}}, Observations: probeAnswer.Observations, Gaps: probeAnswer.Gaps,
		GapRequirements: []tracking.ProbeGapRequirement{{Index: 1, Gap: probeAnswer.Gaps[0], Kind: tracking.ProbeGapRuntimeUntested}},
		Syntax:          "passed", Protocol: tracking.ProbeProtocol}
	_, err = local.UpdateProbe(f.owner, probe.ID, tracking.ProbePrepared, tracking.ProbeLaunching, "", nil, "")
	check(t, err)
	_, err = local.UpdateProbe(f.owner, probe.ID, tracking.ProbeLaunching, tracking.ProbeReady, "", candidate, "child-reaped-group-absent")
	check(t, err)
	shown, err := local.ShowProbe(f.owner, probe.ID)
	check(t, err)
	_, err = local.AcceptProbe(f.owner, probe.ID, shown.Token)
	check(t, err)
	return task
}

func waitTADView(t *testing.T, client Client, f qaDaemonFixture, task tracking.TaskID, ready func(tracking.TADView) bool) tracking.TADView {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		view, err := client.InspectTAD(t.Context(), f.owner, task, "")
		check(t, err)
		if ready(view) {
			return view
		}
		if time.Now().After(deadline) {
			t.Fatalf("TAD state did not reach the expected outcome: %+v", view)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func tadFixtureReceipt(exit int, stdout, stderr string) string {
	payload := fmt.Sprintf("%s%d\n%s%s", tadStdoutMarker, len(stdout), stdout, stderr)
	return fmt.Sprintf("%s%d %d\n%s%s", qaReceiptStart, exit, len(payload), payload, qaReceiptEnd)
}

func tadFixtureNative(t *testing.T, revision string, checks []tracking.TADCheck, healthy, defect tracking.TADReading) string {
	t.Helper()
	const cwd = "SHIPIT_FIXTURE_WORKSPACE"
	var script strings.Builder
	script.WriteString(`case "$*" in *--model=fixture-tad-exact*) ;; *) exit 19;; esac
input=$(/bin/cat)
test "$(git rev-parse HEAD)" = ` + codexShellLiteral(revision) + "\n")
	script.WriteString("printf '%s' " + codexShellLiteral(codexFixtureStart) + "\n")
	var indices []tadToolIndex
	for i, check := range checks {
		id := fmt.Sprintf("check-%d", i)
		indices = append(indices, tadToolIndex{ID: check.ID, ToolID: id})
		wrapper := tadWrappedCommand(check.Command, cwd, revision)
		frame := func(output string) string {
			return qaJSON(t, map[string]any{"type": "item.completed", "item": map[string]any{
				"type": "command_execution", "id": id, "command": wrapper, "aggregated_output": output, "exit_code": 0, "status": "completed",
			}})
		}
		wrappedHealthy := tadFixtureReceipt(0, qaJSON(t, healthy), "")
		wrappedDefect := tadFixtureReceipt(0, qaJSON(t, defect), "")
		fmt.Fprintf(&script, "wrapper=$(printf '%%s' %s | sed \"s|%s|$PWD|g\")\n", codexShellLiteral(wrapper), cwd)
		script.WriteString("printf '%s\\n' \"$input\" | grep -Fx -- \"$wrapper\" >/dev/null\nactual=$(sh -c \"$wrapper\"; printf x)\n")
		fmt.Fprintf(&script, "case \"$actual\" in\n%s) frame=%s ;;\n%s) frame=%s ;;\n*) frame=%s ;;\nesac\n",
			codexShellLiteral(wrappedHealthy+"x"), codexShellLiteral(frame(wrappedHealthy)),
			codexShellLiteral(wrappedDefect+"x"), codexShellLiteral(frame(wrappedDefect)),
			codexShellLiteral(frame(tadFixtureReceipt(1, "", ""))))
		fmt.Fprintf(&script, "printf '%%s\\n' \"$frame\" | sed \"s|%s|$PWD|g\"\n", cwd)
	}
	answer := qaJSON(t, map[string]any{"type": "item.completed", "item": map[string]any{
		"type": "agent_message", "id": "answer", "text": qaJSON(t, map[string]any{"checks": indices}),
	}})
	script.WriteString("printf '%s\\n' " + codexShellLiteral(answer) + "\n")
	script.WriteString("printf '%s' " + codexShellLiteral(codexFixtureComplete) + "\n")
	return script.String()
}

func TestTADClaudeExecutionAndPermissionDenial(t *testing.T) {
	f, task, deployed := setupTADDaemon(t, `{"harness":"claude-code","model":"`+claudeFixtureModel+`"}`)
	flag := filepath.Join(t.TempDir(), "deny-tool")
	payload := qaJSON(t, tracking.TADReading{Deployment: "verified-fixture", Revision: deployed,
		Environment: "production", Service: "fixture", Value: "healthy"})
	command := "printf '%s' " + qaShellQuote(payload)
	const cwd = "SHIPIT_FIXTURE_WORKSPACE"
	wrapper := tadWrappedCommand(command, cwd, deployed)
	receipt := tadFixtureReceipt(0, payload, "")
	report := qaJSON(t, map[string]any{"checks": []tadToolIndex{{ID: "api", ToolID: "toolu_check"}}})
	prefix := claudeInit(t, 1, cwd, claudeFixtureModel, "acceptEdits") +
		claudeFrame(t, 2, "assistant", map[string]any{"parent_tool_use_id": nil, "message": map[string]any{
			"id": "msg_tad", "type": "message", "role": "assistant", "model": claudeFixtureModel,
			"content": []any{map[string]any{"type": "tool_use", "id": "toolu_check", "name": "Bash", "input": map[string]any{"command": wrapper}}}}})
	good := prefix + claudeFrame(t, 3, "user", map[string]any{
		"parent_tool_use_id": nil, "tool_use_result": map[string]any{"stdout": receipt},
		"message": map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "toolu_check", "is_error": false, "content": receipt}}}}) +
		claudeResult(t, 4, 0, "success", map[string]any{"result": report})
	denied := prefix + claudeFrame(t, 3, "user", map[string]any{
		"parent_tool_use_id": nil, "message": map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "toolu_check", "is_error": true, "content": "permission denied"}}}}) +
		claudeResult(t, 4, 0, "success", map[string]any{"result": report, "permission_denials": []any{
			map[string]any{"tool_name": "Bash", "tool_use_id": "toolu_check", "tool_input": map[string]any{"command": wrapper}}}})
	script := "test \"$5\" = --permission-mode=acceptEdits\n" +
		"test \"$7\" = --model=" + claudeFixtureModel + "\n" +
		"test -z \"${SHIPIT_BUILD_TOKEN_QA-}\"\ninput=$(/bin/cat)\n" +
		"command=$(printf '%s' " + codexShellLiteral(wrapper) + " | sed \"s|" + cwd + "|$PWD|g\")\n" +
		"printf '%s\\n' \"$input\" | grep -Fx -- \"$command\" >/dev/null\n" +
		"if test -f " + codexShellLiteral(flag) + "; then\n" +
		"printf '%s' " + codexShellLiteral(denied) + " | sed \"s|" + cwd + "|$PWD|g\"\nelse\n" +
		"actual=$(sh -c \"$command\"; printf x)\n" +
		"test \"$actual\" = " + codexShellLiteral(receipt+"x") + "\n" +
		"printf '%s' " + codexShellLiteral(good) + " | sed \"s|" + cwd + "|$PWD|g\"\nfi\n"
	adapter := claudeFixture(t, script)
	inv, err := adapter.Invocation(harness.ClaudeRequest{Prompt: "fixture", Timeout: time.Second})
	check(t, err)
	f.cfg.nativeClaudePath = inv.Executable
	cancel, done := start(t, f.cfg)
	defer func() { cancel(); stopped(t, done) }()
	client := Client{RuntimeDir: f.cfg.RuntimeDir}
	v := waitTADView(t, client, f, task.ID, func(v tracking.TADView) bool { return v.Schedule != nil })
	_, err = client.PublishTADPlan(t.Context(), f.owner, task.ID, v.TaskRevision, 0, tracking.TADPlanInput{
		Actor: "Fixture", Source: v.Source, Instructions: "Read approved service status.", Environment: "production", Capability: tracking.TADShellCapability,
		Checks: []tracking.TADCheck{{ID: "api", Service: "fixture", Command: command, Expected: "healthy", Defect: "regressed"}}, Offsets: []int64{0, 1}})
	check(t, err)
	for _, outcome := range []tracking.TADOutcome{tracking.TADPassed, tracking.TADInconclusive} {
		v, err = client.InspectTAD(t.Context(), f.owner, task.ID, "")
		check(t, err)
		window := len(v.Attempts) + 1
		if outcome == tracking.TADInconclusive {
			check(t, os.WriteFile(flag, nil, 0600))
		}
		_, err = client.DecideTAD(t.Context(), f.owner, task.ID, v.Schedule.ID, window,
			tracking.TADDecisionInput{Action: tracking.TADRun, Actor: "Fixture", Revision: v.Schedule.Jobs[window-1].Revision})
		check(t, err)
		v = waitTADView(t, client, f, task.ID, func(v tracking.TADView) bool {
			return len(v.Attempts) == window && v.Attempts[window-1].Outcome != ""
		})
		a := v.Attempts[window-1]
		if a.Outcome != outcome || a.Route.Harness != config.ClaudeCode || a.Route.Model != claudeFixtureModel || a.Evidence == nil {
			t.Fatalf("configured Claude result did not preserve tool authority: %+v", a)
		}
		if outcome == tracking.TADInconclusive && !a.ObservedAt.IsZero() {
			t.Fatalf("denied tool was treated as an observation: %+v", a)
		}
	}
}

func prepareTADExecutionAttempt(t *testing.T) (qaDaemonFixture, tadWorker, tracking.TADView, tracking.TADAttempt, config.BuildSCM) {
	t.Helper()
	f, task, deployed := setupTADDaemon(t, `{"harness":"codex","model":"fixture-tad-exact"}`)
	settings, err := config.Load(f.cfg.ConfigFile)
	check(t, err)
	binding, _ := settings.BuildBinding(f.owner)
	qa := f.worker(t)
	local := qa.runner.resources.local
	pull := scm.PullRequest{Repository: binding.Repository, Number: 1}
	check(t, local.RecordPRObservation(t.Context(), task, tracking.PRObservation{}, tracking.PRObservation{
		State: tracking.PRMerged, Pull: pull, PullID: 42, Head: f.head, Base: f.commit, Merge: tracking.PRMergeReceipt{Revision: deployed}}, nil))
	ledger := local.Reservations(settings)
	delivery, err := ledger.BeginDelivery(f.owner, task.ID, pull)
	check(t, err)
	worker := deliveryWorker{cfg: f.cfg, local: local}
	stopped, why, result := worker.probe(t.Context(), delivery, binding.TokenEnv, time.Second)
	if !stopped || why != "" || result == nil {
		t.Fatalf("fixture deployment query was not genuine: %t %s %+v", stopped, why, result)
	}
	check(t, local.FinishDelivery(delivery.Attempt, stopped, why, result))
	check(t, local.ReconcileTAD(t.Context(), time.Time{}, settings))
	initial, err := local.InspectTAD(f.owner, task.ID, "")
	check(t, err)
	healthy := tracking.TADReading{Deployment: "verified-fixture", Revision: deployed, Environment: "production", Service: "fixture", Value: "healthy"}
	defect := healthy
	defect.Value = "regressed"
	statusPath := filepath.Join(t.TempDir(), "output")
	check(t, os.WriteFile(statusPath, []byte(qaJSON(t, defect)), 0600))
	checks := []tracking.TADCheck{{ID: "api", Service: "fixture", Command: "/bin/cat " + qaShellQuote(statusPath), Expected: "healthy", Defect: "regressed"}}
	_, err = local.PublishTADPlan(f.owner, task.ID, initial.TaskRevision, 0, tracking.TADPlanInput{
		Actor: "Fixture", Source: initial.Source, Instructions: "Read status.", Environment: "production", Capability: tracking.TADShellCapability, Checks: checks,
	}, settings)
	check(t, err)
	view, err := local.InspectTAD(f.owner, task.ID, "")
	check(t, err)
	_, err = local.DecideTAD(f.owner, task.ID, view.Schedule.ID, 1,
		tracking.TADDecisionInput{Action: tracking.TADRun, Actor: "Fixture", Revision: view.Schedule.Jobs[0].Revision})
	check(t, err)
	selection, _ := settings.Project(f.owner)
	attempt, err := ledger.BeginTAD(f.owner, task.ID, view.Schedule.ID, 1, selection.Roles["tad"])
	check(t, err)
	f.cfg.nativeCodexPath = probeFixtureExecutable(t, tadFixtureNative(t, deployed, checks, healthy, defect))
	qa.cfg = f.cfg
	return f, tadWorker{builder: qa.builder, local: local, configFile: f.cfg.ConfigFile}, view, attempt, binding
}

func TestTADRecoveryReplaysStoppedReceiptsWithoutRelaunch(t *testing.T) {
	for _, scenario := range []string{"current", "new plan", "pause then enable"} {
		t.Run(scenario, func(t *testing.T) {
			f, worker, view, attempt, binding := prepareTADExecutionAttempt(t)
			why, readings := worker.observeTAD(t.Context(), view, attempt, binding)
			if why != "" || len(readings) != 1 || readings[0].Reading == nil {
				t.Fatalf("the actual native receipt was unavailable: %s, %+v", why, readings)
			}
			// No normalized result has been published. Recovery must use the
			// existing stopped process receipt and exact spool artifact.
			old, err := worker.local.InspectTADRun(f.owner, attempt.RunID)
			check(t, err)
			if old.Attempts[0].Outcome != "" {
				t.Fatal("fixture finalized the attempt before recovery")
			}
			want := tracking.TADDefect
			switch scenario {
			case "new plan":
				_, err := worker.local.PublishTADPlan(f.owner, view.TaskID, view.TaskRevision, view.PlanVersion, view.Plan.TADPlanInput, config.Config{})
				check(t, err)
				want = tracking.TADHistorical
			case "pause then enable":
				control, err := worker.local.GetProjectExecution(f.owner)
				check(t, err)
				control, err = worker.local.PauseProjectExecution(f.owner, control.Revision, "Fixture")
				check(t, err)
				_, err = worker.local.EnableProjectExecution(f.owner, control.Revision, "Fixture")
				check(t, err)
				want = tracking.TADHistorical
			}
			check(t, worker.recover(t.Context()))
			check(t, worker.recover(t.Context()))
			after, err := worker.local.InspectTADRun(f.owner, attempt.RunID)
			check(t, err)
			a := after.Attempts[0]
			if a.Outcome != want || a.ObservedAt.IsZero() || a.Evidence == nil ||
				(a.Readings[0].DefectTask != "") != (want == tracking.TADDefect) {
				t.Fatalf("recovery confused current authority with historical receipt: %+v", a)
			}
			bundle, err := worker.runner.resources.Get(f.owner, attempt.RunID)
			check(t, err)
			if bundle.State != tracking.ResourcesReleased {
				t.Fatalf("recovery lost owned cleanup: %+v", bundle)
			}
		})
	}
}

func TestTADUnavailableExactRevisionAndNativeBoundaries(t *testing.T) {
	for _, scenario := range []string{"credential", "repository", "fetch", "worktree", "source", "prompt", "native discovery", "claude unavailable", "failed native process",
		"superseded before launch", "dirty after launch", "redacted", "malformed answer"} {
		t.Run(scenario, func(t *testing.T) {
			f, worker, view, attempt, binding := prepareTADExecutionAttempt(t)
			switch scenario {
			case "credential":
				t.Setenv(binding.TokenEnv, "")
			case "repository":
				worker.runner.resources.dataDir = filepath.Join(t.TempDir(), "unavailable")
			case "fetch":
				// This fake caller requests an absent revision, and the
				// retained exact run still names its genuine object.
				view.Schedule.Subject.MergedRevision = strings.Repeat("f", 40)
			case "worktree":
				check(t, os.MkdirAll(resourceRunDirectory(worker.runner.resources.dataDir, f.owner, attempt.RunID), 0700))
				check(t, os.WriteFile(filepath.Join(resourceRunDirectory(worker.runner.resources.dataDir, f.owner, attempt.RunID), "foreign"), nil, 0600))
			case "source":
				view.Plan.Source.ReleasePlan.ArtifactID = "deadbeefdeadbeefdeadbeefdeadbeef"
			case "prompt":
				view.Plan.Instructions = qaFixtureToken
			case "native discovery":
				worker.cfg.nativeCodexPath = filepath.Join(t.TempDir(), "missing-codex")
			case "claude unavailable":
				attempt.Route.Harness = config.ClaudeCode
				worker.cfg.nativeClaudePath = filepath.Join(t.TempDir(), "missing-claude")
			case "failed native process":
				worker.cfg.nativeCodexPath = probeFixtureExecutable(t, "exit 7\n")
			case "superseded before launch":
				control, err := worker.local.GetProjectExecution(f.owner)
				check(t, err)
				_, err = worker.local.PauseProjectExecution(f.owner, control.Revision, "Fixture")
				check(t, err)
			case "dirty after launch":
				worker.cfg.nativeCodexPath = probeFixtureExecutable(t, "printf dirty > payload\n"+tadFixtureAnswer(t, "{\"checks\":[]}"))
			case "redacted":
				worker.cfg.nativeCodexPath = probeFixtureExecutable(t, tadFixtureAnswer(t, qaFixtureToken))
			case "malformed answer":
				worker.cfg.nativeCodexPath = probeFixtureExecutable(t, tadFixtureAnswer(t, "{\"status\":\"passed\"}"))
			}
			reason, readings := worker.observeTAD(t.Context(), view, attempt, binding)
			if reason == "" || len(readings) != 0 {
				t.Fatalf("a failed boundary yielded a production observation: %q %+v", reason, readings)
			}
		})
	}
}

func tadFixtureAnswer(t *testing.T, answer string) string {
	t.Helper()
	frame := qaJSON(t, map[string]any{"type": "item.completed", "item": map[string]any{
		"type": "agent_message", "id": "answer", "text": answer,
	}})
	return "/bin/cat >/dev/null\nprintf '%s' " + codexShellLiteral(codexFixtureStart+frame+"\n"+codexFixtureComplete) + "\n"
}

func TestTADWrapperSeparatesAndBoundsStreams(t *testing.T) {
	workspace := t.TempDir()
	fixtureGit(t, workspace, "init")
	fixtureGit(t, workspace, "commit", "--allow-empty", "-m", "fixture")
	revision := fixtureGit(t, workspace, "rev-parse", "HEAD")
	reading := tracking.TADReading{Deployment: "fixture", Revision: revision, Environment: "fixture", Service: "api", Value: "healthy"}
	payload := qaJSON(t, reading)
	for _, tc := range []struct {
		name, stdout, stderr string
		exit                 int
		valid                bool
	}{
		{name: "stderr only", stderr: payload},
		{name: "observation plus diagnostic", stdout: payload, stderr: "fixture diagnostic\n", valid: true},
		{name: "diagnostic capped independently", stdout: payload, stderr: strings.Repeat("d", 3000), valid: true},
		{name: "stdout at limit", stdout: payload + strings.Repeat(" ", tadOutputLimit-len(payload)), valid: true},
		{name: "stdout over limit", stdout: payload + strings.Repeat(" ", tadOutputLimit-len(payload)+100)},
		{name: "nonzero exit", stdout: payload, exit: 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command := fmt.Sprintf("printf '%%s' %s; printf '%%s' %s >&2; exit %d", qaShellQuote(tc.stdout), qaShellQuote(tc.stderr), tc.exit)
			cmd := exec.CommandContext(t.Context(), "sh", "-c", tadWrappedCommand(command, workspace, revision))
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("wrapper output %q: %v", output, err)
			}
			if want := tadFixtureReceipt(tc.exit, tc.stdout[:min(len(tc.stdout), tadCapturedLimit)], tc.stderr[:min(len(tc.stderr), tadCapturedLimit)]); string(output) != want {
				t.Fatalf("wrapper did not retain separate bounded evidence: got %q, want %q", output, want)
			}
			got, reason := tadReading(string(output))
			if tc.valid && (got == nil || *got != reading || reason != "") || !tc.valid && (got != nil || reason == "") {
				t.Fatalf("unexpected observation: %+v, reason %q, valid = %v", got, reason, tc.valid)
			}
		})
	}
}

func TestTADRejectsUnsubstantiatedAndMalformedToolResults(t *testing.T) {
	revision := strings.Repeat("a", 40)
	check := tracking.TADCheck{ID: "health", Command: "read-production", Service: "api", Expected: "up", Defect: "down"}
	const workspace = "/fixture"
	report := qaJSON(t, map[string]any{"checks": []tadToolIndex{{ID: check.ID, ToolID: "fixture"}}})
	completeFrame := func(command, output string) string {
		return qaJSON(t, map[string]any{"type": "item.completed", "item": map[string]any{
			"type": "command_execution", "id": "fixture", "command": command, "aggregated_output": output, "exit_code": 0, "status": "completed",
		}})
	}
	for _, scenario := range []struct {
		answer, stream string
		valid          bool
	}{
		{answer: `{"outcome":"defect"}`},
		{answer: `{"checks":null}`},
		{answer: `{"checks":[{"id":"health","tool_id":""}]}`},
		{answer: `{"checks":[{"id":"unreviewed","tool_id":"fixture"}]}`, stream: ""},
		{answer: report, stream: "", valid: true},
		{answer: report, stream: completeFrame("printf claim", qaReceiptStart+"0 2\n{}"+qaReceiptEnd), valid: true},
		{answer: report, stream: completeFrame(tadWrappedCommand(check.Command, workspace, revision), tadFixtureReceipt(0, "{}", "")), valid: true},
	} {
		readings, valid := parseTADReadings(scenario.answer, scenario.stream, "codex", workspace, revision, []tracking.TADCheck{check})
		if valid != scenario.valid || valid && (readings[0].Reading != nil || readings[0].Reason == "") {
			t.Fatalf("unsubstantiated tool output established an observation: %+v, %+v", scenario, readings)
		}
	}
}

func TestTADRecoveryRetainsAnUnprovenLaunch(t *testing.T) {
	f, worker, view, attempt, binding := prepareTADExecutionAttempt(t)
	git, err := openOwnedRemoteGit(t.Context(), worker.runner.resources.dataDir, f.cfg.BuildTransport,
		attempt.Repository.CommonDir, binding.Repository, os.Getenv(binding.TokenEnv))
	check(t, err)
	defer git.close()
	check(t, git.fetchTADRevision(t.Context(), view.Schedule.Subject.MergedRevision))
	identity := project.Identity{ID: f.owner, CommonDir: attempt.Repository.CommonDir}
	_, err = worker.runner.resources.acquireSource(t.Context(), identity, attempt.RunID, view.Schedule.Subject.MergedRevision, nil)
	check(t, err)
	bundle, err := worker.local.GetRunResources(f.owner, attempt.RunID)
	check(t, err)
	_, _, err = worker.local.RecordHarnessLaunch(f.owner, attempt.RunID, 1, bundle.Revision, "codex", nil)
	check(t, err)
	check(t, worker.recover(t.Context()))
	result, err := worker.local.InspectTADRun(f.owner, attempt.RunID)
	check(t, err)
	if result.Attempts[0].Outcome != tracking.TADUncertain || !result.Attempts[0].ObservedAt.IsZero() {
		t.Fatalf("restart guessed the unknown process and result: %+v", result.Attempts[0])
	}
	active, err := worker.local.Reservations(config.Config{}).ActiveForTask(f.owner, view.TaskID)
	check(t, err)
	if !active.ID.Valid() || !active.ReleasedAt.IsZero() {
		t.Fatalf("unknown process lost capacity ownership: %+v", active)
	}
	check(t, worker.cleanupTAD(t.Context(), f.owner, attempt.RunID))
	resources, err := worker.runner.resources.Get(f.owner, attempt.RunID)
	check(t, err)
	if resources.State != tracking.ResourcesReady {
		t.Fatalf("uncertain workspace was removed: %+v", resources)
	}
}

func TestTADRouteAndSchedulerKeepSetupAndCapacityOutOfExecution(t *testing.T) {
	for _, scenario := range []string{"missing route", "wrong binding", "missing credential", "missing checkout", "bad config",
		"busy task", "full capacity", "reservation failure", "result reconciliation failure"} {
		t.Run(scenario, func(t *testing.T) {
			f, worker, view, attempt, binding := prepareTADExecutionAttempt(t)
			local := worker.local
			task := view.TaskID
			settings, err := config.Load(worker.configFile)
			check(t, err)
			if scenario != "busy task" {
				check(t, local.FinishTAD(f.owner, attempt.RunID, "Interrupted before launch.", nil))
			}
			current, err := local.InspectTAD(f.owner, task, "")
			check(t, err)
			_, err = local.DecideTAD(f.owner, task, current.Schedule.ID, 2, tracking.TADDecisionInput{
				Action: tracking.TADRun, Actor: "Fixture", Revision: current.Schedule.Jobs[1].Revision})
			check(t, err)
			switch scenario {
			case "missing route":
				check(t, os.WriteFile(worker.configFile, []byte(`{"version":1}`), 0600))
			case "wrong binding":
				copy := *view.Schedule
				copy.Subject.Pull.Repository.ID++
				if _, _, gap := tadRoute(local, settings, f.owner, copy); gap == "" {
					t.Fatal("untrusted remote had dispatch authority")
				}
				return
			case "missing credential":
				t.Setenv(binding.TokenEnv, "")
			case "missing checkout":
				// Probe evidence remained, but the actual registered checkout
				// binding cannot be looked up for a native assignment.
				qaDamage(t, qaBaselineWorker{builder: worker.builder}, "project.repositories", string(f.owner), nil)
				if _, _, gap := tadRoute(local, settings, f.owner, *view.Schedule); gap == "" {
					t.Fatal("missing repository binding had dispatch authority")
				}
				return
			case "bad config":
				check(t, os.WriteFile(worker.configFile, []byte("bad"), 0600))
				params := qaJSON(t, map[string]any{"project_id": f.owner, "task_id": task})
				value, code := dispatchTAD(t.Context(), local, worker.cfg,
					request{Method: tadInspect, Params: []byte(params)})
				got, ok := value.(tracking.TADView)
				if code != "" || !ok || !strings.Contains(got.ExecutionGap, "daemon configuration") {
					t.Fatalf("inspection hid the broken dispatch configuration: %+v %s", value, code)
				}
			case "full capacity":
				data, err := os.ReadFile(worker.configFile)
				check(t, err)
				data = bytes.Replace(data, []byte(`"version":1`), []byte(`"version":1,"project_concurrency":1`), 1)
				check(t, os.WriteFile(worker.configFile, data, 0600))
				settings, err := config.Load(worker.configFile)
				check(t, err)
				peer, err := local.CreateTask(f.owner, tracking.NewTask{Title: "Peer owns capacity"})
				check(t, err)
				_, err = local.Reservations(settings).Reserve(f.owner, peer.ID, peer.Revision)
				check(t, err)
			case "reservation failure":
				qaDamage(t, qaBaselineWorker{builder: worker.builder}, "execution.reservations.head", "global", []byte("malformed"))
			case "result reconciliation failure":
				directory := t.TempDir()
				started, release := filepath.Join(directory, "started"), filepath.Join(directory, "release")
				worker.cfg.nativeCodexPath = probeFixtureExecutable(t,
					"printf x > "+qaShellQuote(started)+"\n"+
						"while ! test -f "+qaShellQuote(release)+"; do sleep 0.01; done\n"+
						tadFixtureAnswer(t, "{\"checks\":[]}"))
				ctx, cancel := context.WithCancel(t.Context())
				var attempts sync.WaitGroup
				defer func() { cancel(); attempts.Wait() }()
				check(t, worker.tick(ctx, &attempts))
				until := time.Now().Add(3 * time.Second)
				for {
					if _, err := os.Stat(started); err == nil {
						break
					}
					if time.Now().After(until) {
						cancel()
						t.Fatal("native process did not cross the launch barrier")
					}
					time.Sleep(time.Millisecond)
				}
				qaDamage(t, qaBaselineWorker{builder: worker.builder}, "tad.active_attempts", string(f.owner)+"/"+string(task), nil)
				check(t, os.WriteFile(release, nil, 0600))
				attempts.Wait()
				running, err := local.InspectTAD(f.owner, task, "")
				check(t, err)
				if len(running.Attempts) != 2 || running.Attempts[1].Outcome != "" {
					t.Fatalf("result publication ignored the missing ownership index: %+v", running)
				}
				return
			}
			var attempts sync.WaitGroup
			err = worker.tick(t.Context(), &attempts)
			attempts.Wait()
			expectErr := scenario == "bad config" || scenario == "reservation failure"
			if (err != nil) != expectErr {
				t.Fatalf("scheduler did not preserve the expected setup or capacity state: %v", err)
			}
			after, err := local.InspectTAD(f.owner, task, "")
			check(t, err)
			if len(after.Attempts) != 1 || after.Schedule.Jobs[1].Run != "" {
				t.Fatalf("blocked scheduling took a slot: %+v", after)
			}
		})
	}
}

func TestTADRecoveredResultRejectsLostAuthorityAndDamagedDefectKey(t *testing.T) {
	for _, fault := range []string{"plan", "defect", "dirty checkout", "pending index", "harness record", "recorded schedule", "output session", "external report", "noncommit"} {
		t.Run(fault, func(t *testing.T) {
			f, worker, view, attempt, binding := prepareTADExecutionAttempt(t)
			switch fault {
			case "external report":
				view.Plan.Source = tracking.TADSource{QAReport: tracking.InboxArtifactRef{ID: "deadbeefdeadbeefdeadbeefdeadbeef", Version: 1}}
				if err := worker.verifyTADSource(t.Context(), view); err == nil {
					t.Fatal("the pinned external QA report was not reverified")
				}
				return
			case "noncommit":
				blob := fixtureGit(t, f.repo, "rev-parse", f.commit+":payload")
				git, err := openOwnedRemoteGit(t.Context(), worker.runner.resources.dataDir, f.cfg.BuildTransport,
					attempt.Repository.CommonDir, binding.Repository, os.Getenv(binding.TokenEnv))
				check(t, err)
				defer git.close()
				if err := git.fetchTADRevision(t.Context(), blob); err == nil {
					t.Fatal("a non-commit object was used for monitoring work")
				}
				return
			case "dirty checkout":
				worker.cfg.nativeCodexPath = probeFixtureExecutable(t, "printf dirty > payload\n"+tadFixtureAnswer(t, "{\"checks\":[]}"))
				if err := worker.executeTAD(t.Context(), view, attempt, binding); !errors.Is(err, ErrWorkspaceDirty) {
					t.Fatalf("unexpected cleanup outcome for a changed owned checkout: %v", err)
				}
				check(t, worker.recover(t.Context()))
				return
			}
			reason, readings := worker.observeTAD(t.Context(), view, attempt, binding)
			if reason != "" || len(readings) != 1 {
				t.Fatalf("missing actual monitoring evidence: %q %+v", reason, readings)
			}
			qa := qaBaselineWorker{builder: worker.builder}
			switch fault {
			case "plan":
				key := string(f.owner) + "/" + string(view.TaskID)
				qaDamage(t, qa, "tad.plan_heads", key, []byte("damaged"))
				if err := worker.local.FinishTAD(f.owner, attempt.RunID, "", readings); err == nil {
					t.Fatal("corrupt current authority certified old output")
				}
			case "defect":
				c := view.Plan.Checks[0]
				data := qaJSON(t, []string{string(f.owner), string(view.TaskID), view.Schedule.DeploymentID,
					view.Plan.Environment, c.Service, c.ID, c.Command, c.Expected, c.Defect})
				key := sha256.Sum256([]byte(data))
				qaDamage(t, qa, "tad.defects", hex.EncodeToString(key[:]), []byte("damaged"))
				if err := worker.local.FinishTAD(f.owner, attempt.RunID, "", readings); err == nil {
					t.Fatal("corrupt deduplication index certified a defect")
				}
			case "pending index":
				qaDamage(t, qa, "tad.active_attempts", string(f.owner)+"/"+string(view.TaskID), []byte("run_deadbeefdeadbeefdeadbeefdeadbeef"))
				if err := worker.recover(t.Context()); err == nil {
					t.Fatal("recovery treated a missing run as stopped evidence")
				}
			case "harness record":
				qaDamage(t, qa, "execution.harness."+string(f.owner), string(attempt.RunID), nil)
				if err := worker.recover(t.Context()); err == nil {
					t.Fatal("recovery ignored the missing managed attempt")
				}
			case "recorded schedule":
				qaDamage(t, qa, "tracking.tad_schedules."+string(f.owner)+"."+string(view.TaskID), view.Schedule.ID, []byte("damaged"))
				if err := worker.recover(t.Context()); err == nil {
					t.Fatal("recovery certified output without the exact historical schedule")
				}
			case "output session":
				execution, err := worker.runner.Get(f.owner, attempt.RunID)
				check(t, err)
				execution.Completion.Result.Continuation.SessionID = "00000000-0000-0000-0000-000000000000"
				why, result := worker.tadEvidence(t.Context(), view, "", execution)
				if why == "" || result != nil {
					t.Fatal("a different provider session certified this run")
				}
			}
		})
	}
}

func TestTADRecoveryOfPreparedAttemptRecordsNoObservation(t *testing.T) {
	f, worker, _, attempt, _ := prepareTADExecutionAttempt(t)
	check(t, worker.recover(t.Context()))
	view, err := worker.local.InspectTADRun(f.owner, attempt.RunID)
	check(t, err)
	result := view.Attempts[0]
	if result.Outcome != tracking.TADInconclusive || !result.LaunchAt.IsZero() || !result.ObservedAt.IsZero() ||
		result.Evidence != nil || !strings.Contains(result.Reason, "before monitoring launch") {
		t.Fatalf("a prepared attempt claimed to have observed production: %+v", result)
	}
}
