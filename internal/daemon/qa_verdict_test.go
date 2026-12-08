package daemon

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/scm/publication"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestQAUserRetriesSameHeadAfterBaseDrift(t *testing.T) {
	f, w, baseline := correctnessFixture(t, correctnessFixtureReport)
	local := w.runner.resources.local
	check(t, os.WriteFile(f.changed, []byte("base"), 0600))
	var group sync.WaitGroup
	check(t, w.schedule(t.Context(), &group))
	group.Wait()
	current, err := local.GetTask(f.owner, f.task.ID)
	check(t, err)
	if current.Status != tracking.StatusRunning || current.PR != f.task.PR {
		t.Fatalf("base drift unexpectedly mutated task: %+v", current)
	}
	native, err := local.GetNativeStatus(f.owner, f.task.ID)
	check(t, err)
	if len(native.Candidates) != 1 {
		t.Fatalf("unexpected native launch on base drift: %+v", native)
	}
	// This is the same versioned decision used by the workflow CLI.
	check(t, w.db.Close())
	fixtureGit(t, f.remote, "update-ref", "refs/heads/main", f.head)
	const retryThread = "8d640589-9b5e-4278-a39b-506787297c9e"
	retryScript := "test \"$5\" = --model=qa-model\n" + qaCodexCheck(t, f.head, "make check", "", "", "")
	f.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+
		strings.ReplaceAll(retryScript, codexFixtureThread, retryThread))
	cancel, done := start(t, f.cfg)
	defer func() { cancel(); stopped(t, done) }()
	client := Client{RuntimeDir: f.cfg.RuntimeDir}
	input := tracking.DecisionInput{Actor: "Operator", Action: tracking.RetryQA, Plan: current.Plan, PR: current.PR}
	if _, err := client.RecordHumanDecision(t.Context(), f.owner, f.task.ID, current.Revision-1, input); !errors.Is(err, tracking.ErrConflict) {
		t.Fatalf("stale recovery authority was not rejected before admission: %v", err)
	}
	receipt, err := client.RecordHumanDecision(t.Context(), f.owner, f.task.ID, current.Revision, input)
	check(t, err)
	if receipt.Task.Status != tracking.StatusQueued || receipt.Task.PR != current.PR ||
		receipt.Decision.Version != baseline.DecisionVersion+1 {
		t.Fatalf("explicit retry did not authorize a fresh baseline: %+v", receipt)
	}
	if _, err := client.RecordHumanDecision(t.Context(), f.owner, f.task.ID, current.Revision, input); err == nil {
		t.Fatal("the previous revision could authorize a duplicate retry")
	}

	proof := receipt.Decision.QABaseRecovery
	if proof == nil || proof.Baseline != qaStageReference(baseline) || proof.Previous != baseline.Subject ||
		proof.Current.Head != baseline.Subject.Head || proof.Current.Base.SHA != f.head {
		t.Fatalf("decision lost the old report or same-head base change: %+v", proof)
	}
	stored, err := client.GetTaskDecision(t.Context(), f.owner, f.task.ID, receipt.Decision.Version)
	check(t, err)
	if stored.QABaseRecovery == nil || *stored.QABaseRecovery != *proof {
		t.Fatalf("persisted decision lost recovery authority: %+v", stored)
	}
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); {
		page, err := client.ListArtifacts(t.Context(), f.owner, f.task.ID, tracking.PageRequest{})
		check(t, err)
		var baselineReports int
		for _, artifact := range page.Items {
			if artifact.Title != "Repository QA baseline evidence" {
				continue
			}
			var body bytes.Buffer
			_, err := client.ExportArtifact(t.Context(), f.owner, f.task.ID, artifact.ID, artifact.Version, &body)
			check(t, err)
			var result qaBaselineEvidence
			check(t, json.Unmarshal(body.Bytes(), &result))
			expected := baseline.Subject
			if artifact.ID != baseline.Report.ID {
				expected = proof.Current
			}
			if result.Outcome != tracking.QABaselineSucceeded || result.Subject != expected {
				t.Fatalf("unexpected preserved baseline evidence: %+v", result)
			}
			baselineReports++
		}
		if baselineReports == 2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("explicit retry did not produce a fresh pinned baseline")
}

func TestQAVerdictRequiresExactCompleteEvidence(t *testing.T) {
	for _, scenario := range []string{"all excluded", "pending stage", "unknown", "changed base", "damaged artifact", "mixed findings and gaps"} {
		t.Run(scenario, func(t *testing.T) {
			f, w, baseline := correctnessFixture(t, correctnessFixtureReport)
			local := w.runner.resources.local
			review := fixtureCorrectnessReport(f.head, f.commit, baseline.RunID)
			if scenario == "mixed findings and gaps" {
				review.Findings = append(review.Findings, correctnessFinding{
					Basis: "source", Location: fixtureSpecializedSource(), Trigger: "Run the payload in the fixture",
					Expected: "Print nothing", Observed: "Prints contributor payload", Impact: "Unexpected output",
					Evidence: "The payload contains a fixed line.",
				})
				review.Gaps = append(review.Gaps, "The required CI integration job was unavailable.")
			}
			w.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+"/bin/cat >/dev/null\nprintf '%s' "+
				codexShellLiteral(correctnessFixtureAnswer(t, review, correctnessFixtureThread))+"\n")
			var group sync.WaitGroup
			check(t, w.schedule(t.Context(), &group))
			group.Wait()
			if scenario != "mixed findings and gaps" {
				enableSpecializedFixture(t, f, tracking.QAApplicability)
				correctness, err := local.LatestQACorrectness(f.owner, f.task.ID)
				check(t, err)
				report := fixtureSpecializedReport(f, tracking.QAApplicability, baseline.RunID, correctness.RunID)
				report.Facets = fixtureSpecializedFacets("not_applicable", "not_applicable", "not_applicable")
				switch scenario {
				case "unknown":
					report.Facets = fixtureSpecializedFacets("unknown", "not_applicable", "not_applicable")
				case "pending stage":
					report.Facets = fixtureSpecializedFacets("required", "not_applicable", "not_applicable")
				}
				app := runSpecializedFixture(t, &w, f, tracking.QAApplicability, report, specializedThread, "", 0, "", "")
				if scenario == "changed base" {
					check(t, os.WriteFile(f.changed, []byte("base"), 0600))
				}
				if scenario == "damaged artifact" {
					paths, err := filepath.Glob(filepath.Join(f.cfg.DataDir, "artifacts", "*."+string(app.Report.ID)+".*"))
					check(t, err)
					if len(paths) != 1 {
						t.Fatalf("normalized artifact paths: %v", paths)
					}
					check(t, os.Remove(paths[0]))
				}
			}
			check(t, w.finalizeQA(t.Context()))
			verdicts, err := local.ListQAVerdicts(tracking.PageRequest{})
			check(t, err)
			task, err := local.GetTask(f.owner, f.task.ID)
			check(t, err)
			if scenario == "pending stage" {
				if len(verdicts.Items) != 0 || task.Status != tracking.StatusRunning {
					t.Fatalf("missing required UI plan prematurely finalized QA: %+v %+v", task, verdicts)
				}
				return
			}
			if len(verdicts.Items) != 1 {
				t.Fatalf("expected one combined verdict: %+v", verdicts)
			}
			result := verdicts.Items[0]
			if result.Attempt.Baseline != baseline {
				t.Fatalf("verdict replaced the pinned baseline: %+v", result)
			}
			outcome, message, phase := tracking.QAVerdictIncomplete, "Verification gaps", tracking.PhaseQA
			switch scenario {
			case "all excluded":
				outcome, message, phase = tracking.QAVerdictPass, "source-backed not applicable", tracking.PhaseShip
			case "mixed findings and gaps":
				outcome, message = tracking.QAVerdictFindings, "Trigger `Run the payload in the fixture`"
				if !strings.Contains(result.Body, "The required CI integration job was unavailable.") ||
					!strings.Contains(result.Body, "Observed `Prints contributor payload`") {
					t.Fatalf("mixed result lost material evidence: %s", result.Body)
				}
			case "changed base":
				message = "differs from this attempt"
			case "damaged artifact":
				message = "normalized evidence could not be verified"
			}
			if result.Outcome != outcome || task.Phase != phase || !strings.Contains(result.Body, message) {
				t.Fatalf("wanted %s, %s and %q: task=%+v body=%s", outcome, phase, message, task, result.Body)
			}
			if phase == tracking.PhaseQA {
				input := tracking.DecisionInput{Actor: "Operator", PR: task.PR, Action: tracking.Repair}
				if _, _, err := local.RecordHumanDecision(f.owner, task.ID, task.Revision, input); !errors.Is(err, tracking.ErrTransition) {
					t.Fatalf("external PR was eligible for repair: %v", err)
				}
				input.Action = tracking.ReturnToShaping
				if _, _, err := local.RecordHumanDecision(f.owner, task.ID, task.Revision, input); !errors.Is(err, tracking.ErrTransition) {
					t.Fatalf("external PR could fabricate shaping history: %v", err)
				}
				input.Action = tracking.RetryQA
				next, decision, err := local.RecordHumanDecision(f.owner, task.ID, task.Revision, input)
				check(t, err)
				if next.Status != tracking.StatusQueued || decision.QABaseRecovery != nil || next.Revision != task.Revision+1 {
					t.Fatalf("ordinary retry did not queue a new generation: %+v %+v", next, decision)
				}
			}
		})
	}
}

func TestQAPublicationPreservesNewDecisionAndReconcilesLostWrite(t *testing.T) {
	for _, when := range []string{"before dispatch", "after dispatch"} {
		t.Run(when, func(t *testing.T) {
			f, w, baseline, review := specializedWorkerFixture(t, tracking.QAApplicability)
			report := fixtureSpecializedReport(f, tracking.QAApplicability, baseline.RunID, review.RunID)
			report.Facets = fixtureSpecializedFacets("not_applicable", "not_applicable", "not_applicable")
			runSpecializedFixture(t, &w, f, tracking.QAApplicability, report, specializedThread, "", 0, "", "")
			local := w.runner.resources.local
			task, err := local.GetTask(f.owner, f.task.ID)
			check(t, err)
			settings, err := config.Load(f.cfg.ConfigFile)
			check(t, err)
			check(t, w.finalizeQATask(t.Context(), settings, task))
			page, err := local.ListQAVerdicts(tracking.PageRequest{})
			check(t, err)
			if len(page.Items) != 1 || page.Items[0].Outcome != tracking.QAVerdictPass {
				t.Fatalf("fixture did not produce PASS: %+v", page)
			}
			verdict := page.Items[0]
			stopped := func() {
				current, err := local.GetTask(f.owner, f.task.ID)
				if err == nil {
					_, _, err = local.RecordHumanDecision(f.owner, current.ID, current.Revision,
						tracking.DecisionInput{Action: tracking.Stop, Actor: "Operator", PR: current.PR})
				}
				if err != nil {
					t.Error(err)
				}
			}
			p := f.publication
			p.mu.Lock()
			p.enabled = true
			if when == "before dispatch" {
				p.beforePull = stopped
			} else {
				p.afterReport, p.lost, p.hideComments = stopped, true, true
			}
			p.mu.Unlock()
			check(t, w.deliverQA(t.Context(), settings, verdict, scm.PublishReport))
			reportID := verdict.Publication(scm.PublishReport).ID
			delivery, err := local.GetQADelivery(reportID)
			check(t, err)
			if when == "before dispatch" {
				if !delivery.Blocked || delivery.Dispatched {
					t.Fatalf("Stop failed to fence preflight: %+v", delivery)
				}
			} else {
				if !delivery.Dispatched || delivery.Result.Status != publication.Uncertain {
					t.Fatalf("lost report did not retain the dispatched fence: %+v", delivery)
				}
				canceled, cancel := context.WithCancel(t.Context())
				cancel()
				check(t, w.deliverQAAt(canceled, settings, verdict, scm.PublishReport, delivery.RetryAt))
				retained, err := local.GetQADelivery(reportID)
				check(t, err)
				if !retained.Dispatched || retained.Result != delivery.Result || !retained.RetryAt.After(delivery.RetryAt) {
					t.Fatalf("canceled reconciliation did not preserve the dispatched result and retry: %+v", retained)
				}
				delivery = retained
				p.mu.Lock()
				p.hideComments = false
				p.mu.Unlock()
				check(t, w.deliverQAAt(t.Context(), settings, verdict, scm.PublishReport, delivery.RetryAt))
				confirmed, err := local.GetQADelivery(reportID)
				check(t, err)
				if confirmed.Result.Status != publication.Confirmed || confirmed.Result.Receipt.Evidence != scm.ListedPublication {
					t.Fatalf("read-only reconciliation did not observe the old report: %+v", confirmed)
				}
			}
			check(t, w.deliverQA(t.Context(), settings, verdict, scm.PublishReview))
			current, err := local.GetTask(f.owner, task.ID)
			check(t, err)
			if !current.Stopped || current.DecisionVersion != 1 {
				t.Fatalf("publication overrode Stop: %+v", current)
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			wantReports := 0
			if when == "after dispatch" {
				wantReports = 1
			}
			if len(p.comments) != wantReports || len(p.reviews) != 0 {
				t.Fatalf("unexpected writes after Stop/reconciliation: comments=%d reviews=%d", len(p.comments), len(p.reviews))
			}
		})
	}
}

func TestQAPublicationWaitsForResumeAndPinnedCredential(t *testing.T) {
	f, w, baseline, review := specializedWorkerFixture(t, tracking.QAApplicability)
	report := fixtureSpecializedReport(f, tracking.QAApplicability, baseline.RunID, review.RunID)
	report.Facets = fixtureSpecializedFacets("not_applicable", "not_applicable", "not_applicable")
	runSpecializedFixture(t, &w, f, tracking.QAApplicability, report, specializedThread, "", 0, "", "")
	local := w.runner.resources.local
	task, err := local.GetTask(f.owner, f.task.ID)
	check(t, err)
	settings, err := config.Load(f.cfg.ConfigFile)
	check(t, err)
	check(t, w.finalizeQATask(t.Context(), settings, task))
	page, err := local.ListQAVerdicts(tracking.PageRequest{})
	check(t, err)
	verdict := page.Items[0]
	f.publication.mu.Lock()
	f.publication.enabled = true
	f.publication.beforePull = func() {
		if _, err := local.PauseProjectExecution(f.owner, 1, "Operator"); err != nil {
			t.Error(err)
		}
	}
	f.publication.mu.Unlock()
	check(t, w.deliverQA(t.Context(), settings, verdict, scm.PublishReport))
	intent := verdict.Publication(scm.PublishReport)
	deferred, err := local.GetQADelivery(intent.ID)
	check(t, err)
	if deferred != (tracking.QADelivery{}) {
		t.Fatalf("pause changed durable publication state: %+v", deferred)
	}
	check(t, w.deliverQA(t.Context(), settings, verdict, scm.PublishReport))
	f.publication.mu.Lock()
	posts := len(f.publication.comments)
	f.publication.mu.Unlock()
	if posts != 0 {
		t.Fatalf("posted while paused: %d", posts)
	}
	_, err = local.EnableProjectExecution(f.owner, 2, "Operator")
	check(t, err)
	t.Setenv(verdict.TokenEnv, "")
	check(t, w.deliverQA(t.Context(), settings, verdict, scm.PublishReport))
	waiting, err := local.GetQADelivery(intent.ID)
	check(t, err)
	if waiting.Blocked || waiting.Dispatched || waiting.RetryAt.IsZero() {
		t.Fatalf("missing credential should defer the same unpublished report: %+v", waiting)
	}
	t.Setenv(verdict.TokenEnv, qaFixtureToken)
	check(t, w.deliverQAAt(t.Context(), settings, verdict, scm.PublishReport, waiting.RetryAt))
	receipt, err := local.GetQADelivery(intent.ID)
	check(t, err)
	if receipt.Result.Status != publication.Confirmed {
		t.Fatalf("resume could not complete the pinned report: %+v", receipt)
	}
	f.publication.mu.Lock()
	defer f.publication.mu.Unlock()
	if len(f.publication.comments) != 1 {
		t.Fatalf("resume produced duplicate reports: %d", len(f.publication.comments))
	}
}

func TestQAVerdictRejectsMismatchedNormalizedEvidence(t *testing.T) {
	f, w, baseline, correctness := specializedWorkerFixture(t, tracking.QAApplicability, tracking.QAAPI)
	appReport := fixtureSpecializedReport(f, tracking.QAApplicability, baseline.RunID, correctness.RunID)
	appReport.Facets = fixtureSpecializedFacets("not_applicable", "required", "not_applicable")
	scope := runSpecializedFixture(t, &w, f, tracking.QAApplicability, appReport, specializedThread, "", 0, "", "")
	apiReport := fixtureSpecializedReport(f, tracking.QAAPI, baseline.RunID, correctness.RunID)
	api := runSpecializedFixture(t, &w, f, tracking.QAAPI, apiReport, "9d640589-9b5e-4278-a39b-506787297c9e", "", 0, "", "")
	for _, row := range []tracking.QABaseline{baseline, correctness, scope, api} {
		body, err := w.pinnedQABody(t.Context(), f.task, qaStageReference(row))
		check(t, err)
		var summary qaVerdictSummary
		if _, _, ok := summary.readStage(row, "stage", strings.Replace(body, f.head, f.commit, 1)); ok {
			t.Fatalf("wrong subject accepted for %+v", row)
		}
	}
	body, err := w.pinnedQABody(t.Context(), f.task, qaStageReference(scope))
	check(t, err)
	scope.RequiredFacets = 0
	var summary qaVerdictSummary
	if _, _, ok := summary.readStage(scope, "Applicability", body); ok {
		t.Fatal("a changed required-facet ledger certified a missing review")
	}
	body, err = w.pinnedQABody(t.Context(), f.task, qaStageReference(api))
	check(t, err)
	var apiEvidence qaSpecializedEvidence
	check(t, json.Unmarshal([]byte(body), &apiEvidence))
	api.Outcome, apiEvidence.Outcome = tracking.QACorrectnessFindings, tracking.QACorrectnessFindings
	apiEvidence.SupportedFindingIndices = []int{10}
	if _, _, ok := summary.readStage(api, "API", qaJSON(t, apiEvidence)); ok {
		t.Fatal("invalid API finding index was accepted")
	}
	body, err = w.pinnedQABody(t.Context(), f.task, qaStageReference(correctness))
	check(t, err)
	var correctnessProof correctnessEvidence
	check(t, json.Unmarshal([]byte(body), &correctnessProof))
	correctness.Outcome, correctnessProof.Outcome = tracking.QACorrectnessFindings, tracking.QACorrectnessFindings
	correctnessProof.SupportedFindingIndices = []int{10}
	if _, _, ok := summary.readStage(correctness, "Correctness", qaJSON(t, correctnessProof)); ok {
		t.Fatal("invalid correctness finding index was accepted")
	}
	body, err = w.pinnedQABody(t.Context(), f.task, qaStageReference(baseline))
	check(t, err)
	var evidence qaBaselineEvidence
	check(t, json.Unmarshal([]byte(body), &evidence))
	failure := 7
	evidence.Checks[0].ExitCode = &failure
	unverified := evidence.Checks[0]
	unverified.ExitCode = nil
	evidence.Checks = append(evidence.Checks, unverified)
	evidence.Omissions = []qaOmission{{Reason: "A required external test service was unavailable."}}
	evidence.Outcome, baseline.Outcome = tracking.QABaselineFailed, tracking.QABaselineFailed
	if _, _, ok := summary.readStage(baseline, "Baseline", qaJSON(t, evidence)); !ok || len(summary.findings) != 1 || len(summary.gaps) != 2 {
		t.Fatalf("a genuine check failure must preserve the omission and unverified required check: %+v", summary)
	}
	if text := qaVerdictText(strings.Repeat("@long", 200)); len([]rune(text)) != 143 || strings.Contains(text, "@") {
		t.Fatalf("unbounded or mention-capable rendered text: %q", text)
	}
	summary.gaps = make([]string, 26)
	verdict := tracking.QAVerdict{Attempt: tracking.QAAttempt{Baseline: baseline}, Outcome: tracking.QAVerdictIncomplete}
	if body := summary.render(verdict); !strings.Contains(body, "2 additional entries retained") {
		t.Fatalf("truncation was not disclosed: %s", body)
	}
}

func TestQAUserSameHeadRecoveryRequiresCurrentVerifiedSubject(t *testing.T) {
	for _, scenario := range []string{"old revision", "bad config", "missing binding", "missing token", "same base", "changed head", "bad baseline", "baseline absent"} {
		t.Run(scenario, func(t *testing.T) {
			f, w, _ := correctnessFixture(t, correctnessFixtureReport)
			local := w.runner.resources.local
			task, err := local.GetTask(f.owner, f.task.ID)
			check(t, err)
			params := decisionParams{taskRevisionParams: taskRevisionParams{taskScope{projectScope{f.owner}, task.ID}, task.Revision},
				DecisionInput: tracking.DecisionInput{Action: tracking.RetryQA, Actor: "Operator", PR: task.PR}}
			want := tracking.ErrTransition
			index := string(f.owner) + "/" + string(task.ID)
			switch scenario {
			case "old revision":
				params.Revision--
				want = tracking.ErrConflict
			case "bad config":
				check(t, os.WriteFile(f.cfg.ConfigFile, []byte("bad"), 0600))
			case "missing binding":
				check(t, os.WriteFile(f.cfg.ConfigFile, []byte(`{"version":1}`), 0600))
			case "missing token":
				t.Setenv("SHIPIT_BUILD_TOKEN_QA", "")
			case "changed head":
				check(t, os.WriteFile(f.changed, []byte("head"), 0600))
			case "bad baseline":
				qaDamage(t, w, "execution.qa_baselines.latest", index, []byte("unknown"))
				want = store.ErrCorrupt
			case "baseline absent":
				check(t, w.db.Write([]store.Change{{Namespace: "execution.qa_baselines.latest", Key: index, Delete: true}}, []store.NewEvent{{Namespace: "fixture"}}))
			}
			proof, err := retryQARecovery(t.Context(), local, f.cfg, params)
			if proof != nil || !errors.Is(err, want) {
				t.Fatalf("got recovery proof %+v and error %v, want %v", proof, err, want)
			}
		})
	}
}

func TestQAVerdictReportsPreparationFailureWithoutReportOrCredential(t *testing.T) {
	f := newQADaemonFixture(t)
	w := f.worker(t)
	offer, reservations := f.offer(t, w)
	claim, err := reservations.Reserve(f.owner, f.task.ID, f.task.Revision)
	check(t, err)
	local := w.runner.resources.local
	run, err := local.BindQABaseline(claim, offer.spec)
	check(t, err)
	check(t, local.FinishQABaseline(f.owner, run.ID, tracking.QABaselineResult{Outcome: tracking.QABaselineIncomplete,
		Message: "The synthetic Git setup failed before launch."}))
	check(t, os.WriteFile(f.cfg.ConfigFile, []byte(`{"version":1}`), 0600))
	check(t, w.finalizeQA(t.Context()))
	page, err := local.ListQAVerdicts(tracking.PageRequest{})
	check(t, err)
	if len(page.Items) != 1 || page.Items[0].Outcome != tracking.QAVerdictIncomplete ||
		!strings.Contains(page.Items[0].Body, "has no normalized report") || page.Items[0].Observed != nil {
		t.Fatalf("incomplete preparation lost provenance: %+v", page)
	}
	delivery, err := local.GetQADelivery(page.Items[0].Publication(scm.PublishReport).ID)
	check(t, err)
	if !delivery.Blocked || delivery.Dispatched {
		t.Fatalf("a report without a trusted SCM scope was published: %+v", delivery)
	}
	check(t, w.finalizeQA(t.Context()))
}

func TestQAVerdictStructuralFaultsRemainVisible(t *testing.T) {
	for _, scenario := range []string{"invalid config", "another backend", "corrupted project", "corrupted task", "corrupted verdict", "missing run", "wrong artifact provenance"} {
		t.Run(scenario, func(t *testing.T) {
			f, w, baseline := correctnessFixture(t, correctnessFixtureReport)
			local := w.runner.resources.local
			switch scenario {
			case "invalid config":
				check(t, os.WriteFile(f.cfg.ConfigFile, []byte("invalid"), 0600))
				check(t, w.finalizeQA(t.Context()))
			case "another backend":
				check(t, os.WriteFile(f.cfg.ConfigFile, []byte(`{"version":1,"backend":"todoist"}`), 0600))
				check(t, w.finalizeQA(t.Context()))
			case "corrupted project":
				qaDamage(t, w, "tracking.projects", string(f.owner), []byte("{}"))
				if err := w.finalizeQA(t.Context()); !errors.Is(err, store.ErrCorrupt) {
					t.Fatalf("bad project row was treated as a verification gap: %v", err)
				}
			case "corrupted task":
				qaDamage(t, w, "tracking.tasks."+string(f.owner), string(f.task.ID), []byte("{}"))
				if err := w.finalizeQA(t.Context()); !errors.Is(err, store.ErrCorrupt) {
					t.Fatalf("bad task row was treated as a verification gap: %v", err)
				}
			case "corrupted verdict":
				qaDamage(t, w, "execution.qa_verdict", string(baseline.RunID), []byte("{}"))
				settings, err := config.Load(f.cfg.ConfigFile)
				check(t, err)
				if err := w.deliverQAVerdicts(t.Context(), settings); !errors.Is(err, store.ErrCorrupt) {
					t.Fatalf("bad verdict row was treated as a delivery gap: %v", err)
				}
			case "missing run":
				baseline.RunID = tracking.RunID("run_" + strings.Repeat("a", 32))
				var summary qaVerdictSummary
				_, err := w.summarizeQAStage(t.Context(), f.task, baseline, "Baseline", &summary)
				if !errors.Is(err, tracking.ErrNotFound) {
					t.Fatalf("bad run reference was reduced to a gap: %v", err)
				}
			case "wrong artifact provenance":
				run, err := local.GetRun(f.owner, baseline.RunID)
				check(t, err)
				namespace := "tracking.artifact_versions." + string(f.owner) + "." + string(f.task.ID) + "." + string(baseline.Report.ID)
				qaDamage(t, w, namespace, "0000000000000001", []byte("{}"))
				var summary qaVerdictSummary
				_, err = w.summarizeQAStage(t.Context(), f.task, baseline, "Baseline", &summary)
				if !errors.Is(err, store.ErrCorrupt) {
					t.Fatalf("provenance fault for %s became a verification gap: %v", run.ID, err)
				}
			}
		})
	}
}

func TestQAReportAndApprovalHaveSeparateAuthorizedOutcomes(t *testing.T) {
	for _, scenario := range []string{"self review", "recover actor", "head moves after report"} {
		t.Run(scenario, func(t *testing.T) {
			f, w, baseline, review := specializedWorkerFixture(t, tracking.QAApplicability)
			report := fixtureSpecializedReport(f, tracking.QAApplicability, baseline.RunID, review.RunID)
			report.Facets = fixtureSpecializedFacets("not_applicable", "not_applicable", "not_applicable")
			runSpecializedFixture(t, &w, f, tracking.QAApplicability, report, specializedThread, "", 0, "", "")
			local := w.runner.resources.local
			task, err := local.GetTask(f.owner, f.task.ID)
			check(t, err)
			settings, err := config.Load(f.cfg.ConfigFile)
			check(t, err)
			check(t, w.finalizeQATask(t.Context(), settings, task))
			page, err := local.ListQAVerdicts(tracking.PageRequest{})
			check(t, err)
			verdict := page.Items[0]
			p := f.publication
			p.mu.Lock()
			p.enabled = true
			switch scenario {
			case "self review":
				p.prAuthor = p.actor
			case "recover actor":
				p.actor = 73
			case "head moves after report":
				p.afterReport = func() {
					if err := os.WriteFile(f.changed, []byte("head"), 0600); err != nil {
						t.Error(err)
					}
				}
			}
			p.mu.Unlock()
			comment := verdict.Publication(scm.PublishReport)
			approval := verdict.Publication(scm.PublishReview)
			check(t, w.deliverQA(t.Context(), settings, verdict, scm.PublishReport))
			reportDelivery, err := local.GetQADelivery(comment.ID)
			check(t, err)
			if scenario == "recover actor" {
				if reportDelivery.Blocked || reportDelivery.Dispatched || !strings.Contains(reportDelivery.Reason, "permission") {
					t.Fatalf("wrong actor should defer an undispatched report: %+v", reportDelivery)
				}
				p.mu.Lock()
				p.actor = 71
				p.mu.Unlock()
				check(t, w.deliverQAAt(t.Context(), settings, verdict, scm.PublishReport, reportDelivery.RetryAt))
				reportDelivery, err = local.GetQADelivery(comment.ID)
				check(t, err)
			}
			if reportDelivery.Result.Status != publication.Confirmed || reportDelivery.Result.Receipt.Head != comment.Head {
				t.Fatalf("confirmed report did not retain the old review subject: %+v", reportDelivery)
			}
			check(t, w.deliverQA(t.Context(), settings, verdict, scm.PublishReview))
			approvalDelivery, err := local.GetQADelivery(approval.ID)
			check(t, err)
			if scenario == "recover actor" {
				if approvalDelivery.Result.Status != publication.Confirmed {
					t.Fatalf("verified actor could not approve: %+v", approvalDelivery)
				}
			} else if !approvalDelivery.Blocked || approvalDelivery.Dispatched {
				t.Fatalf("ineligible/stale approval was dispatched: %+v", approvalDelivery)
			}
			current, err := local.GetTask(f.owner, task.ID)
			check(t, err)
			if current.Phase != tracking.PhaseShip || current.PR.Revision != f.head {
				t.Fatalf("remote writes changed the pinned local verdict: %+v", current)
			}
		})
	}
}

func TestQAVerdictFailuresKeepCurrentTaskAndPublicationFence(t *testing.T) {
	for _, scenario := range []string{"structural baseline", "structural report provenance", "structural credential notice", "canceled evidence read", "canceled upstream observation", "credential matched report",
		"corrupt report projection", "corrupt approval projection", "corrupt delivery after preflight", "unpersistable confirmation", "canceled dispatch"} {
		t.Run(scenario, func(t *testing.T) {
			f, w, baseline, review := specializedWorkerFixture(t, tracking.QAApplicability)
			report := fixtureSpecializedReport(f, tracking.QAApplicability, baseline.RunID, review.RunID)
			report.Facets = fixtureSpecializedFacets("not_applicable", "not_applicable", "not_applicable")
			runSpecializedFixture(t, &w, f, tracking.QAApplicability, report, specializedThread, "", 0, "", "")
			local := w.runner.resources.local
			task, err := local.GetTask(f.owner, f.task.ID)
			check(t, err)
			settings, err := config.Load(f.cfg.ConfigFile)
			check(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			p := f.publication
			want := store.ErrCorrupt
			switch scenario {
			case "structural baseline":
				qaDamage(t, w, "execution.qa_baselines.latest", string(f.owner)+"/"+string(f.task.ID), []byte("unknown"))
				err = w.finalizeQA(ctx)
			case "structural report provenance":
				namespace := "tracking.artifact_versions." + string(f.owner) + "." + string(f.task.ID) + "." + string(baseline.Report.ID)
				const key = "0000000000000001"
				raw, readErr := w.db.Get(namespace, key)
				check(t, readErr)
				altered := bytes.Replace(raw, []byte("Repository QA baseline evidence"), []byte("Different QA evidence"), 1)
				if bytes.Equal(raw, altered) {
					t.Fatal("fixture did not identify the expected normalized artifact title")
				}
				qaDamage(t, w, namespace, key, altered)
				err = w.finalizeQA(ctx)
			case "structural credential notice":
				key := string(f.owner) + "/qa/" + string(f.task.ID) + "/" + qaVerdictCredentialNotice
				qaDamage(t, w, "execution.investigation_prerequisites", key, []byte("{}"))
				err = w.finalizeQA(ctx)
			case "canceled evidence read":
				cancel()
				err, want = w.finalizeQATask(ctx, settings, task), context.Canceled
			case "canceled upstream observation":
				p.mu.Lock()
				p.beforePull = cancel
				p.mu.Unlock()
				err, want = w.finalizeQATask(ctx, settings, task), context.Canceled
			case "credential matched report":
				p.mu.Lock()
				p.badCredential = true
				p.mu.Unlock()
				t.Setenv("SHIPIT_BUILD_TOKEN_QA", string(baseline.RunID))
				check(t, w.finalizeQATask(ctx, settings, task))
				check(t, w.finalizeQATask(ctx, settings, task))
				verdicts, err := local.ListQAVerdicts(tracking.PageRequest{})
				check(t, err)
				if len(verdicts.Items) != 0 {
					t.Fatal("report with the configured credential was retained")
				}
				notices, err := local.ListInboxEntries(f.owner, tracking.InboxFilter{}, tracking.PageRequest{})
				check(t, err)
				var matches int
				for _, notice := range notices.Items {
					if strings.Contains(notice.Message, "report was withheld") && notice.TaskID == task.ID {
						matches++
						raw := qaJSON(t, notice)
						if strings.Contains(raw, string(baseline.RunID)) || !strings.Contains(notice.ActionHint, "Rotate") {
							t.Fatal("withholding notice included report content or lacked a recovery action")
						}
					}
				}
				if matches != 1 {
					t.Fatalf("expected a single actionable credential notice, got %d", matches)
				}
				t.Setenv("SHIPIT_BUILD_TOKEN_QA", qaFixtureToken)
				check(t, w.finalizeQA(ctx))
				verdicts, err = local.ListQAVerdicts(tracking.PageRequest{})
				check(t, err)
				if len(verdicts.Items) != 1 || verdicts.Items[0].Outcome != tracking.QAVerdictPass {
					t.Fatal("credential recovery failed to resume finalization")
				}
				return
			default:
				check(t, w.finalizeQATask(ctx, settings, task))
				page, err := local.ListQAVerdicts(tracking.PageRequest{})
				check(t, err)
				verdict := page.Items[0]
				report := verdict.Publication(scm.PublishReport)
				p.mu.Lock()
				p.enabled = true
				p.mu.Unlock()
				switch scenario {
				case "corrupt report projection":
					qaDamage(t, w, "execution.qa_delivery", report.ID, []byte("{}"))
				case "corrupt approval projection":
					check(t, w.deliverQA(ctx, settings, verdict, scm.PublishReport))
					qaDamage(t, w, "execution.qa_delivery", verdict.Publication(scm.PublishReview).ID, []byte("{}"))
				case "corrupt delivery after preflight":
					p.mu.Lock()
					p.beforePull = func() {
						qaDamage(t, w, "execution.qa_delivery", report.ID, []byte("{}"))
					}
					p.mu.Unlock()
				case "unpersistable confirmation":
					w.runner.resources.local = tracking.NewLocal(w.db, func() time.Time { return time.Time{} })
					want = tracking.ErrInvalid
				case "canceled dispatch":
					upstream, err := w.connectBuild(configuredQABinding(t, settings, f.task))
					check(t, err)
					cancel()
					_, _, err = w.sendQAVerdict(ctx, verdict, report, upstream, tracking.QADelivery{}, time.Now().UTC())
					if !errors.Is(err, context.Canceled) || !errors.Is(w.deliverQAVerdicts(ctx, settings), context.Canceled) {
						t.Fatalf("cancellation was converted to a new dispatch: %v", err)
					}
					return
				}
				if got := w.deliverQAVerdicts(ctx, settings); !errors.Is(got, want) {
					t.Fatalf("publication fault surfaced %v, wanted %v", got, want)
				}
				return
			}
			if !errors.Is(err, want) {
				t.Fatalf("verdict fault surfaced %v, wanted %v", err, want)
			}
		})
	}
}

func configuredQABinding(t *testing.T, settings config.Config, task tracking.Task) config.BuildSCM {
	t.Helper()
	binding, ok := settings.BuildBinding(task.ProjectID)
	if !ok {
		t.Fatal("fixture has no SCM binding")
	}
	return binding
}

func TestQAPreparationReturnsStructuralStageErrors(t *testing.T) {
	f, w, baseline, _ := specializedWorkerFixture(t, tracking.QAApplicability)
	task, err := w.runner.resources.local.GetTask(f.owner, f.task.ID)
	check(t, err)
	settings, err := config.Load(f.cfg.ConfigFile)
	check(t, err)
	project, _ := settings.Project(f.owner)
	index := string(f.owner) + "/" + string(f.task.ID)
	qaDamage(t, w, "execution.qa_correctness.latest", index, []byte("absent"))
	if _, _, err := w.specializedInputs(t.Context(), task, baseline.QABaselineSpec, tracking.QAApplicability, qaFixtureToken); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("invalid correctness row treated as an ordinary unmet prerequisite: %v", err)
	}
	qaDamage(t, w, "execution.qa_baselines.latest", index, []byte("absent"))
	if _, err := w.prepare(t.Context(), settings, project.Roles["qa_correctness"], task); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("invalid baseline row treated as an ordinary unmet prerequisite: %v", err)
	}
}
