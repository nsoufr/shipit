package daemon

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

const correctnessFixtureThread = "1c1cdbc1-8485-4e4d-aadd-bdcac0e881fb"

const correctnessFixtureReport = "The payload command should print contributor payload. The direct fail-check command should succeed."

func enableCorrectnessFixture(t *testing.T, f qaDaemonFixture) {
	t.Helper()
	data, err := os.ReadFile(f.cfg.ConfigFile)
	check(t, err)
	settings := strings.Replace(string(data), `"roles":{`, `"roles":{"qa_correctness":{"harness":"codex","model":"review-model"},`, 1)
	check(t, os.WriteFile(f.cfg.ConfigFile, []byte(settings), 0600))
}

func fixtureCorrectnessReport(head, base string, baseline tracking.RunID) correctnessReport {
	return correctnessReport{
		Head: head, Base: base, BaselineRun: baseline,
		Inspected: []correctnessSource{{qaSource: qaSource{Path: "payload", Line: 1}, Revision: "head"}},
		Checks:    []correctnessCheck{}, Findings: []correctnessFinding{}, Suspicions: []string{}, Gaps: []string{},
	}
}

func correctnessFixtureAnswer(t *testing.T, report correctnessReport, thread string) string {
	t.Helper()
	answer := qaJSON(t, map[string]any{"type": "item.completed", "item": map[string]any{
		"type": "agent_message", "id": "review", "text": qaJSON(t, report),
	}})
	return strings.Replace(codexFixtureStart, codexFixtureThread, thread, 1) + answer + "\n" + codexFixtureComplete
}

func TestQACorrectnessSmoke(t *testing.T) {
	f := newQADaemonFixtureWithReport(t, correctnessFixtureReport)
	enableCorrectnessFixture(t, f)
	marker := filepath.Join(t.TempDir(), "independent-workspaces")
	baseline := qaCodexCheck(t, f.head, "make check", "", "test \"$5\" = --model=qa-model\nprintf '%s\\n' \"$PWD\" >> "+codexShellLiteral(marker), "")
	const placeholder = "FIXTURE_BASELINE_RUN"
	report := fixtureCorrectnessReport(f.head, f.commit, placeholder)
	review := correctnessFixtureAnswer(t, report, correctnessFixtureThread)
	f.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+`
if test "$5" = --model=review-model
then
  input=$(/bin/cat)
  test "$(git rev-parse HEAD)" = `+codexShellLiteral(f.head)+`
  printf '%s' "$input" | grep -F `+codexShellLiteral(correctnessFixtureReport)+` >/dev/null
  pin=$(printf '%s\n' "$input" | sed -n 's/^{"BaselineRun":"\([^"]*\)".*/\1/p')
  test -n "$pin"
  printf '%s\n' "$PWD" >> `+codexShellLiteral(marker)+`
  printf '%s' `+codexShellLiteral(review)+` | sed "s/`+placeholder+`/$pin/g"
else
`+baseline+"fi\n")
	cancel, done := start(t, f.cfg)
	t.Cleanup(func() {
		if done != nil {
			cancel()
			stopped(t, done)
		}
	})
	client := Client{RuntimeDir: f.cfg.RuntimeDir}
	baselineEvidence := waitQAEvidence(t, f, client)
	if baselineEvidence.Outcome != tracking.QABaselineSucceeded {
		t.Fatalf("baseline did not succeed: %+v", baselineEvidence)
	}
	var result correctnessEvidence
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) && result.Report == nil {
		page, err := client.ListArtifacts(t.Context(), f.owner, f.task.ID, tracking.PageRequest{})
		check(t, err)
		for _, artifact := range page.Items {
			if artifact.Title != "Independent QA correctness evidence" {
				continue
			}
			var output bytes.Buffer
			_, err := client.ExportArtifact(t.Context(), f.owner, f.task.ID, artifact.ID, artifact.Version, &output)
			check(t, err)
			check(t, json.Unmarshal(output.Bytes(), &result))
			if result.Outcome != tracking.QACorrectnessPass {
				t.Fatalf("expected normalized independent pass, got %+v", result)
			}
		}
		if result.Report == nil {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if result.Report == nil {
		t.Fatal("independent QA did not retain normalized evidence")
	}
	body, err := os.ReadFile(marker)
	check(t, err)
	workspaces := strings.Fields(string(body))
	if len(workspaces) != 2 || workspaces[0] == workspaces[1] || result.Subject != baselineEvidence.Subject ||
		result.ObservedAfter == nil || *result.ObservedAfter != result.Subject || result.Raw == nil ||
		result.BaselineRun != result.Report.BaselineRun || !result.BaselineReport.ID.Valid() {
		t.Fatalf("review lost subject, workspace or retained evidence: %+v, workspaces %q", result, body)
	}
	task, err := client.GetTask(t.Context(), f.owner, f.task.ID)
	check(t, err)
	if task.Phase != tracking.PhaseQA || task.Status != tracking.StatusRunning || task.DecisionVersion != 0 ||
		task.Revision != f.task.Revision+1 || task.OriginalReport != correctnessFixtureReport {
		t.Fatalf("correctness pass advanced workflow or changed context: %+v", task)
	}
	for time.Now().Before(deadline) {
		status, err := client.NativeStatus(t.Context(), f.owner, f.task.ID)
		check(t, err)
		// Native candidate IDs refer to runs, so require both distinct
		// conversations to have published their terminal stage.
		if len(status.Candidates) == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	stopped(t, done)
	done = nil
	db, err := store.Open(filepath.Join(f.cfg.DataDir, dbName))
	check(t, err)
	defer func() { check(t, db.Close()) }()
	local := tracking.NewLocal(db, nil)
	baselines, err := local.ListQABaselines(tracking.PageRequest{})
	check(t, err)
	reviews, err := local.ListQACorrectness(tracking.PageRequest{})
	check(t, err)
	if len(baselines.Items) != 1 || len(reviews.Items) != 1 || reviews.Items[0].BaselineRun != baselines.Items[0].RunID ||
		reviews.Items[0].BaselineReport != baselines.Items[0].Report || reviews.Items[0].Outcome != tracking.QACorrectnessPass {
		t.Fatalf("unexpected persisted QA stages: %+v and %+v", baselines, reviews)
	}
}

func correctnessFixture(t *testing.T, original string) (qaDaemonFixture, qaBaselineWorker, tracking.QABaseline) {
	t.Helper()
	f := newQADaemonFixtureWithReport(t, original)
	enableCorrectnessFixture(t, f)
	w := f.worker(t)
	var group sync.WaitGroup
	check(t, w.schedule(t.Context(), &group))
	group.Wait()
	baseline, err := w.runner.resources.local.LatestQABaseline(f.owner, f.task.ID)
	check(t, err)
	if baseline.Outcome != tracking.QABaselineSucceeded {
		t.Fatalf("unsuccessful baseline fixture: %+v", baseline)
	}
	return f, w, baseline
}

func correctnessFixtureOffer(t *testing.T, w qaBaselineWorker, f qaDaemonFixture) (qaBaselineOffer, *tracking.Reservations) {
	t.Helper()
	local := w.runner.resources.local
	task, err := local.GetTask(f.owner, f.task.ID)
	check(t, err)
	settings, err := config.Load(w.cfg.ConfigFile)
	check(t, err)
	selection, _ := settings.Project(f.owner)
	offer, err := w.prepare(t.Context(), settings, selection.Roles["qa_correctness"], task)
	check(t, err)
	return offer, local.Reservations(settings)
}

func readCorrectnessFixtureEvidence(t *testing.T, w qaBaselineWorker, row tracking.QABaseline) correctnessEvidence {
	t.Helper()
	run, err := w.runner.resources.local.GetRun(row.ProjectID, row.RunID)
	check(t, err)
	content, err := w.runner.artifacts.OpenQABaselineEvidence(t.Context(), run)
	check(t, err)
	body, err := boundedArtifactText(content, harness.MaxCaptureBytes)
	check(t, err)
	var result correctnessEvidence
	check(t, json.Unmarshal([]byte(body), &result))
	return result
}

func fixtureFinding(basis string) correctnessFinding {
	return correctnessFinding{Basis: basis, Location: correctnessSource{qaSource: qaSource{Path: "fail-check", Line: 1}, Revision: "head"},
		Trigger: "The check invokes fail-check", Expected: "The check succeeds", Observed: "The script exits 3",
		Impact: "The check reports failure", Evidence: "The script exits 3 unconditionally"}
}

func correctnessFixtureCommand(t *testing.T, report correctnessReport, mode string) string {
	t.Helper()
	const workspace = "SHIPIT_FIXTURE_WORKSPACE"
	check := report.Checks[0]
	wrapper := qaWrappedCommand(check.Command, workspace, report.Head)
	receipt := fmt.Sprintf("%s3 0\n%s", qaReceiptStart, qaReceiptEnd)
	published, recorded := receipt, wrapper
	switch mode {
	case "truncated":
		published = strings.TrimSuffix(receipt, qaReceiptEnd)
	case "conflict":
		recorded = qaWrappedCommand("true", workspace, report.Head)
	}
	item := qaJSON(t, map[string]any{"type": "item.completed", "item": map[string]any{
		"type": "command_execution", "id": check.ToolID, "command": recorded, "aggregated_output": published,
		"exit_code": 0, "status": "completed",
	}})
	answer := correctnessFixtureAnswer(t, report, correctnessFixtureThread)
	before := strings.Replace(codexFixtureStart, codexFixtureThread, correctnessFixtureThread, 1)
	after := strings.TrimPrefix(answer, before)
	return "command=$(printf '%s' " + codexShellLiteral(wrapper) + " | sed \"s|" + workspace + "|$PWD|g\")\n" +
		"actual=$(sh -c \"$command\"; printf x)\n" +
		"test \"$actual\" = " + codexShellLiteral(receipt+"x") + " || { printf 'unexpected wrapper output: %s\\n' \"$actual\" >&2; exit 3; }\n" +
		"printf '%s' " + codexShellLiteral(before+item+"\n"+after) + " | sed \"s|" + workspace + "|$PWD|g\"\n"
}

func TestQACorrectnessObservedOutcomes(t *testing.T) {
	for _, scenario := range []string{"source", "dynamic", "truncated", "conflict", "wrong exit", "wrong excerpt", "missing citation", "missing inspected source",
		"base citation", "source changed", "base changed", "missing upstream", "unavailable requirements", "reported gap",
		"suspicion", "already used session", "wrong baseline", "missing output", "native failure", "new decision"} {
		t.Run(scenario, func(t *testing.T) {
			original := correctnessFixtureReport
			if scenario == "unavailable requirements" {
				original = ""
			}
			f, w, baseline := correctnessFixture(t, original)
			local := w.runner.resources.local
			before, err := local.GetTask(f.owner, f.task.ID)
			check(t, err)
			report := fixtureCorrectnessReport(f.head, f.commit, baseline.RunID)
			thread := correctnessFixtureThread
			prelude := "/bin/cat >/dev/null\n"
			outcome := tracking.QABaselineIncomplete
			switch scenario {
			case "source":
				report.Findings = append(report.Findings, fixtureFinding("source"))
				outcome = tracking.QACorrectnessFindings
			case "dynamic", "truncated", "conflict", "wrong exit", "wrong excerpt":
				exit := 3
				excerpt := ""
				if scenario == "wrong exit" {
					exit = 0
				}
				if scenario == "wrong excerpt" {
					excerpt = "unexpected"
				}
				report.Checks = []correctnessCheck{{Command: "sh fail-check", ToolID: "check", ExpectedExit: &exit, OutputExcerpt: excerpt, Observation: "The fixture reproduced an exit status"}}
				finding := fixtureFinding("dynamic")
				finding.ToolID = "check"
				report.Findings = append(report.Findings, finding)
				if scenario == "dynamic" {
					outcome = tracking.QACorrectnessFindings
				}
			case "missing inspected source":
				report.Inspected[0].qaSource.Line = 999
			case "missing citation":
				finding := fixtureFinding("source")
				finding.Location.Line = 200
				report.Findings = append(report.Findings, finding)
			case "base citation":
				outcome = tracking.QACorrectnessPass
				report.Inspected = append(report.Inspected, correctnessSource{qaSource: qaSource{Path: "payload", Line: 1}, Revision: "base"})
			case "source changed":
				prelude += "printf changed >payload\n"
			case "base changed":
				prelude += "printf '%s' base >" + codexShellLiteral(f.changed) + "\n"
				outcome = tracking.QABaselineSuperseded
			case "missing upstream":
				prelude += "printf '%s' unavailable >" + codexShellLiteral(f.changed) + "\n"
			case "reported gap":
				report.Gaps = []string{"The behavior of a required service was unavailable."}
			case "suspicion":
				report.Suspicions = []string{"An optional path may produce a different response."}
				outcome = tracking.QACorrectnessPass
			case "already used session":
				thread = codexFixtureThread
			case "wrong baseline":
				report.BaselineRun = tracking.RunID("run_" + strings.Repeat("a", 32))
			}
			script := "printf '%s' " + codexShellLiteral(correctnessFixtureAnswer(t, report, thread)) + "\n"
			if len(report.Checks) != 0 {
				script = correctnessFixtureCommand(t, report, scenario)
			}
			if scenario == "missing output" {
				script = "printf '%s' " + codexShellLiteral(strings.Replace(codexFixtureStart, codexFixtureThread, thread, 1)+codexFixtureComplete) + "\n"
			}
			if scenario == "native failure" {
				script = "exit 2\n"
			}
			var marker, gate string
			if scenario == "new decision" {
				marker = filepath.Join(t.TempDir(), "review-running")
				gate = filepath.Join(t.TempDir(), "finish-review")
				prelude += "touch " + codexShellLiteral(marker) + "\nwhile test ! -e " + codexShellLiteral(gate) + "; do sleep .01; done\n"
				defer func() { _ = os.WriteFile(gate, nil, 0600) }()
				outcome = tracking.QABaselineSuperseded
			}
			w.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+prelude+script)
			var group sync.WaitGroup
			check(t, w.schedule(t.Context(), &group))
			if marker != "" {
				waitBuildMarker(t, marker)
				_, _, err := local.RecordHumanDecision(f.owner, f.task.ID, before.Revision, tracking.DecisionInput{Action: tracking.Stop, Actor: "operator", PR: before.PR})
				check(t, err)
				check(t, os.WriteFile(gate, nil, 0600))
			}
			group.Wait()
			page, err := local.ListQACorrectness(tracking.PageRequest{})
			check(t, err)
			if len(page.Items) == 1 && scenario != "native failure" && page.Items[0].Report == (tracking.InboxArtifactRef{}) {
				attempt, getErr := w.runner.Get(f.owner, page.Items[0].RunID)
				if getErr != nil || attempt.Completion == nil {
					inbox, err := local.ListInboxEntries(f.owner, tracking.InboxFilter{}, tracking.PageRequest{})
					check(t, err)
					t.Fatalf("no report or native completion: %+v, error %v, inbox %+v", page.Items[0], getErr, inbox.Items)
				}
				for _, output := range []tracking.HarnessOutput{attempt.Completion.Stdout, attempt.Completion.Stderr} {
					if output.Artifact != nil {
						ref := output.Artifact
						body, err := w.readBuildArtifact(t.Context(), before, before.ID,
							tracking.PlanVersion{ArtifactID: ref.ID, Version: ref.Version}, harness.MaxCaptureBytes)
						check(t, err)
						t.Logf("retained synthetic native output: %q", body)
					}
				}
				t.Fatalf("normalized report absent after native run: %+v", attempt.Completion)
			}
			if len(page.Items) != 1 || page.Items[0].Outcome != outcome {
				t.Fatalf("expected terminal %s, got %+v", outcome, page.Items)
			}
			if scenario != "native failure" {
				evidence := readCorrectnessFixtureEvidence(t, w, page.Items[0])
				if scenario == "source" || scenario == "dynamic" {
					if len(evidence.SupportedFindingIndices) != 1 || evidence.Report.Findings[0].Basis != scenario {
						t.Fatalf("finding basis and support missing: %+v", evidence)
					}
					if scenario == "dynamic" && (len(evidence.CheckReceipts) != 1 || evidence.CheckReceipts[0].ExitCode == nil || *evidence.CheckReceipts[0].ExitCode != 3) {
						t.Fatalf("expected actual nonzero check receipt: %+v", evidence)
					}
				}
			}
			current, err := local.GetTask(f.owner, f.task.ID)
			check(t, err)
			switch scenario {
			case "new decision":
				if !current.Stopped || current.DecisionVersion != 1 {
					t.Fatalf("stage overwrote newer stop: %+v", current)
				}
			case "source":
				inbox, err := local.ListInboxEntries(f.owner, tracking.InboxFilter{}, tracking.PageRequest{})
				check(t, err)
				found := false
				for _, entry := range inbox.Items {
					found = found || entry.TaskID == f.task.ID && entry.Kind == tracking.InboxFindings && len(entry.Artifacts) >= 2
				}
				if !found {
					t.Fatalf("missing findings and evidence in inbox: %+v", inbox.Items)
				}
				// Repeated scheduling never retries the completed stage.
				check(t, w.schedule(t.Context(), &group))
				group.Wait()
				next, decision, err := local.RecordHumanDecision(f.owner, f.task.ID, current.Revision, tracking.DecisionInput{Action: tracking.RetryQA, Actor: "operator", PR: current.PR})
				check(t, err)
				if next.Status != tracking.StatusQueued || decision.Version != 1 {
					t.Fatalf("explicit same-head retry did not requeue QA: %+v", next)
				}
				w.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+
					strings.ReplaceAll(qaCodexCheck(t, f.head, "make check", "success", "", ""), codexFixtureThread, "c35018f0-23df-4dfa-8871-657c88287bca"))
				check(t, w.schedule(t.Context(), &group))
				group.Wait()
				retried, err := local.LatestQABaseline(f.owner, f.task.ID)
				check(t, err)
				if retried.Outcome != tracking.QABaselineSucceeded || retried.DecisionVersion != 1 || retried.RunID == baseline.RunID {
					t.Fatalf("retry reused stale baseline: %+v", retried)
				}
			default:
				expectedStatus := tracking.StatusFailed
				if outcome == tracking.QACorrectnessPass {
					expectedStatus = tracking.StatusRunning
				}
				if current.Status != expectedStatus || current.Phase != tracking.PhaseQA || current.PR.Revision != f.head {
					t.Fatalf("stage changed the wrong subject or status: %+v", current)
				}
			}
		})
	}
}

func TestQACorrectnessPreparationFaults(t *testing.T) {
	for _, scenario := range []string{"route", "provider", "missing baseline artifact", "stale base", "confirmed notice corrupt"} {
		t.Run(scenario, func(t *testing.T) {
			f, w, baseline := correctnessFixture(t, correctnessFixtureReport)
			local := w.runner.resources.local
			task, err := local.GetTask(f.owner, f.task.ID)
			check(t, err)
			settings, err := config.Load(w.cfg.ConfigFile)
			check(t, err)
			selection, _ := settings.Project(f.owner)
			route := selection.Roles["qa_correctness"]
			switch scenario {
			case "route":
				route = config.Route{}
			case "provider":
				w.cfg.nativeCodexPath = filepath.Join(t.TempDir(), "missing")
			case "missing baseline artifact":
				paths, err := filepath.Glob(filepath.Join(f.cfg.DataDir, "artifacts", "*."+string(baseline.Report.ID)+".*"))
				check(t, err)
				if len(paths) != 1 {
					t.Fatalf("expected one baseline artifact, got %v", paths)
				}
				check(t, os.WriteFile(paths[0], []byte("corrupt baseline"), 0600))
			case "stale base":
				check(t, os.WriteFile(f.changed, []byte("base"), 0600))
			case "confirmed notice corrupt":
				qaDamage(t, w, "execution.investigation_prerequisites", string(f.owner)+"/qa/"+string(task.ID)+"/correctness_route", []byte("{}"))
			}
			_, err = w.prepare(t.Context(), settings, route, task)
			if !errors.Is(err, tracking.ErrQATaskPrerequisite) && !errors.Is(err, store.ErrCorrupt) {
				t.Fatalf("%s preparation should preserve runnable peers and refuse launch, got %v", scenario, err)
			}
		})
	}
}

func TestQACorrectnessRestart(t *testing.T) {
	for _, scenario := range []string{"prepared", "unproven stop", "persisted report", "corrupt report", "oversized report", "canceled before launch"} {
		t.Run(scenario, func(t *testing.T) {
			f, w, baseline := correctnessFixture(t, correctnessFixtureReport)
			report := fixtureCorrectnessReport(f.head, f.commit, baseline.RunID)
			w.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+"/bin/cat >/dev/null\nprintf '%s' "+
				codexShellLiteral(correctnessFixtureAnswer(t, report, correctnessFixtureThread))+"\n")
			offer, reservations := correctnessFixtureOffer(t, w, f)
			local := w.runner.resources.local
			claim, ok, err := reservations.SelectQA(f.owner, nil, nil)
			check(t, err)
			if !ok {
				t.Fatal("expected independent stage reservation")
			}
			run, err := local.BindQABaseline(claim, offer.spec)
			check(t, err)
			switch scenario {
			case "unproven stop", "persisted report", "corrupt report", "oversized report":
				identity := project.Identity{ID: f.owner, CommonDir: offer.spec.Repository.CommonDir}
				bundle, err := w.runner.resources.acquireSource(t.Context(), identity, run.ID, f.head, nil)
				check(t, err)
				if scenario == "unproven stop" {
					stored, err := local.GetRunResources(f.owner, run.ID)
					check(t, err)
					_, _, err = local.RecordHarnessLaunch(f.owner, run.ID, run.Revision, stored.Revision, "codex", nil)
					check(t, err)
					break
				}
				execution, err := w.runner.Execute(t.Context(), f.owner, run.ID, run.Revision, offer.invocation, nil)
				check(t, err)
				run.HarnessAdapter = execution.Adapter
				if scenario == "corrupt report" || scenario == "oversized report" {
					body := []byte("{}")
					if scenario == "oversized report" {
						body = bytes.Repeat([]byte("x"), harness.MaxCaptureBytes+1)
					}
					_, err := w.runner.artifacts.WriteQABaselineEvidence(run, body)
					check(t, err)
					break
				}
				git, err := openOwnedRemoteGit(t.Context(), f.cfg.DataDir, f.cfg.BuildTransport, offer.spec.Repository.CommonDir,
					offer.spec.Subject.Pull.Repository, offer.connection.token)
				check(t, err)
				defer git.close()
				result, err := w.collectCorrectness(t.Context(), run, offer.spec, bundle, execution, git, offer.connection)
				check(t, err)
				if result.Outcome != tracking.QACorrectnessPass {
					t.Fatalf("expected normalized pass before simulated restart: %+v", result)
				}
			case "canceled before launch":
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				if err := w.execute(ctx, run, offer); !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled stage should leave restart evidence, got %v", err)
				}
			}
			check(t, local.RecoverInterruptedExecutions(t.Context()))
			err = w.reconcile(t.Context())
			if scenario == "corrupt report" || scenario == "oversized report" {
				if !errors.Is(err, errQAEvidence) {
					t.Fatalf("malformed saved report accepted: %v", err)
				}
				return
			}
			check(t, err)
			stages, err := local.ListQACorrectness(tracking.PageRequest{})
			check(t, err)
			if len(stages.Items) != 1 {
				t.Fatalf("restart changed run identity: %+v", stages)
			}
			if scenario == "unproven stop" {
				if stages.Items[0].Outcome != "" {
					t.Fatalf("restart presumed uncertain process stopped: %+v", stages)
				}
				active, err := reservations.ActiveForTask(f.owner, f.task.ID)
				check(t, err)
				if active != claim {
					t.Fatalf("lost claim for uncertain process ownership: %+v", active)
				}
			} else if stages.Items[0].Outcome != tracking.QABaselineIncomplete ||
				(scenario == "persisted report" && stages.Items[0].Report == (tracking.InboxArtifactRef{})) {
				t.Fatalf("restart did not preserve incomplete attempt: %+v", stages)
			}
			var group sync.WaitGroup
			check(t, w.schedule(t.Context(), &group))
			group.Wait()
			stages, err = local.ListQACorrectness(tracking.PageRequest{})
			check(t, err)
			if len(stages.Items) != 1 {
				t.Fatalf("restart launched a replacement review: %+v", stages)
			}
		})
	}
}

func TestQACorrectnessReportRejectsUnsupportedClaims(t *testing.T) {
	spec := tracking.QABaselineSpec{BaselineRun: "fixture"}
	for _, scenario := range []string{"unsafe source", "invalid command", "unsupported finding", "blank hypothesis"} {
		t.Run(scenario, func(t *testing.T) {
			report := fixtureCorrectnessReport("", "", spec.BaselineRun)
			switch scenario {
			case "unsafe source":
				report.Inspected[0].Path = "../outside"
			case "invalid command":
				report.Checks = []correctnessCheck{{Command: "make check\nextra", ToolID: "x"}}
			case "unsupported finding":
				finding := fixtureFinding("dynamic")
				finding.ToolID = "absent"
				report.Findings = []correctnessFinding{finding}
			case "blank hypothesis":
				report.Suspicions = []string{" "}
			}
			_, err := parseCorrectnessReport(qaJSON(t, report), spec)
			if !errors.Is(err, errQAEvidence) {
				t.Fatalf("malformed report accepted: %v", err)
			}
		})
	}
}

func TestQACorrectnessPinsVerifiedBaselineArtifact(t *testing.T) {
	f, w, baseline := correctnessFixture(t, correctnessFixtureReport)
	offer, reservations := correctnessFixtureOffer(t, w, f)
	local := w.runner.resources.local
	task, err := local.GetTask(f.owner, f.task.ID)
	check(t, err)

	unreadablePlan := task
	unreadablePlan.Plan = tracking.PlanVersion{ArtifactID: tracking.ArtifactID(strings.Repeat("a", 32)), Version: 1}
	_, err = w.correctnessPrompt(t.Context(), unreadablePlan, offer.spec, qaFixtureToken)
	if !errors.Is(err, tracking.ErrNotFound) {
		t.Fatalf("missing plan accepted in correctness prompt: %v", err)
	}
	inconsistent := offer.spec
	inconsistent.Subject.ID++
	_, err = w.correctnessPrompt(t.Context(), task, inconsistent, qaFixtureToken)
	if !errors.Is(err, errQAEvidence) {
		t.Fatalf("baseline report for a different PR accepted: %v", err)
	}
	_, err = w.correctnessPrompt(t.Context(), task, offer.spec, correctnessFixtureReport)
	if !errors.Is(err, errQAEvidence) {
		t.Fatalf("known credential entered correctness prompt: %v", err)
	}

	claim, ok, err := reservations.SelectQA(f.owner, nil, nil)
	check(t, err)
	if !ok {
		t.Fatal("missing correctness reservation")
	}
	run, err := local.BindQABaseline(claim, offer.spec)
	check(t, err)
	paths, err := filepath.Glob(filepath.Join(f.cfg.DataDir, "artifacts", "*."+string(baseline.Report.ID)+".*"))
	check(t, err)
	if len(paths) != 1 {
		t.Fatalf("incorrect baseline artifact files: %v", paths)
	}
	check(t, os.WriteFile(paths[0], []byte("damaged before launch"), 0600))
	check(t, w.execute(t.Context(), run, offer))
	page, err := local.ListQACorrectness(tracking.PageRequest{})
	check(t, err)
	if len(page.Items) != 1 || page.Items[0].Outcome != tracking.QABaselineIncomplete {
		t.Fatalf("corrupt baseline admitted launch: %+v", page)
	}
	run, err = local.GetRun(f.owner, run.ID)
	check(t, err)
	if run.State != tracking.RunPrepared {
		t.Fatalf("corrupt evidence received launch authority: %+v", run)
	}
}

func TestQACorrectnessCollectionFaults(t *testing.T) {
	for _, scenario := range []string{"baseline lost", "read failure", "corrupt PR source", "canceled", "known credential", "output write failure", "lost stdout"} {
		t.Run(scenario, func(t *testing.T) {
			f, w, baseline := correctnessFixture(t, correctnessFixtureReport)
			report := fixtureCorrectnessReport(f.head, f.commit, baseline.RunID)
			w.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+"/bin/cat >/dev/null\nprintf '%s' "+
				codexShellLiteral(correctnessFixtureAnswer(t, report, correctnessFixtureThread))+"\n")
			offer, reservations := correctnessFixtureOffer(t, w, f)
			local := w.runner.resources.local
			claim, ok, err := reservations.SelectQA(f.owner, nil, nil)
			check(t, err)
			if !ok {
				t.Fatal("correctness claim not granted")
			}
			run, err := local.BindQABaseline(claim, offer.spec)
			check(t, err)
			bundle, err := w.runner.resources.acquireSource(t.Context(), project.Identity{ID: f.owner, CommonDir: offer.spec.Repository.CommonDir}, run.ID, f.head, nil)
			check(t, err)
			execution, err := w.runner.Execute(t.Context(), f.owner, run.ID, run.Revision, offer.invocation, nil)
			check(t, err)
			run.HarnessAdapter = execution.Adapter
			git, err := openOwnedRemoteGit(t.Context(), f.cfg.DataDir, f.cfg.BuildTransport, offer.spec.Repository.CommonDir,
				offer.spec.Subject.Pull.Repository, offer.connection.token)
			check(t, err)
			defer git.close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch scenario {
			case "baseline lost":
				offer.spec.BaselineReport.ID = tracking.ArtifactID(strings.Repeat("b", 32))
			case "read failure":
				qaDamage(t, w, "tracking.tasks."+string(f.owner), string(run.TaskID), nil)
			case "corrupt PR source":
				qaDamage(t, w, "pr.intake."+string(f.owner), "1", []byte("{}"))
			case "canceled":
				cancel()
			case "known credential":
				offer.connection.token = "payload"
			case "output write failure":
				_, err := w.runner.artifacts.WriteQABaselineEvidence(run, []byte("inconsistent artifact already present"))
				check(t, err)
			case "lost stdout":
				execution.Completion.Stdout = tracking.HarnessOutput{Unavailable: true}
			}
			result, err := w.collectCorrectness(ctx, run, offer.spec, bundle, execution, git, offer.connection)
			switch scenario {
			case "read failure":
				if !errors.Is(err, tracking.ErrNotFound) {
					t.Fatalf("lost task allowed stage completion: %v", err)
				}
			case "canceled":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled completion was published: %+v, %v", result, err)
				}
			case "output write failure", "corrupt PR source":
				if !errors.Is(err, store.ErrCorrupt) {
					t.Fatalf("conflicting report was overwritten: %v", err)
				}
			default:
				check(t, err)
				if result.Outcome != tracking.QABaselineIncomplete {
					t.Fatalf("missing or unsafe evidence certified: %+v", result)
				}
			}
		})
	}
}
