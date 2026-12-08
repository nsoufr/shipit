package daemon

import (
	json "encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestQAVerdictRequiresPinnedPrimaryReceipts(t *testing.T) {
	for _, scenario := range []struct {
		name  string
		stage int
		gap   string
	}{
		{"missing baseline", 0, "Baseline"},
		{"short correctness", 1, "Correctness and security"},
		{"unsafe applicability", 2, "Applicability"},
		{"digest mismatch required API", 3, "API"},
		{"intact required API", 3, ""},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f, w, baseline, correctness := specializedWorkerFixture(t, tracking.QAApplicability, tracking.QAAPI)
			app := fixtureSpecializedReport(f, tracking.QAApplicability, baseline.RunID, correctness.RunID)
			app.Facets = fixtureSpecializedFacets("not_applicable", "required", "not_applicable")
			scope := runSpecializedFixture(t, &w, f, tracking.QAApplicability, app, specializedThread, "", 0, "", "")
			apiReport := fixtureSpecializedReport(f, tracking.QAAPI, baseline.RunID, correctness.RunID)
			api := runSpecializedFixture(t, &w, f, tracking.QAAPI, apiReport, "9d640589-9b5e-4278-a39b-506787297c9e", "", 0, "", "")
			row := []tracking.QABaseline{baseline, correctness, scope, api}[scenario.stage]
			local := w.runner.resources.local
			execution, err := local.GetHarnessExecution(f.owner, row.RunID)
			check(t, err)
			ref := execution.Completion.Stdout.Artifact
			paths, err := filepath.Glob(filepath.Join(f.cfg.DataDir, "artifacts", "*."+string(ref.ID)+".*"))
			check(t, err)
			if len(paths) != 1 {
				t.Fatal("expected exactly one owned stdout blob")
			}
			path := paths[0]
			switch scenario.name {
			case "missing baseline":
				check(t, os.Remove(path))
			case "short correctness":
				check(t, os.Truncate(path, ref.Size-1))
			case "unsafe applicability":
				target := filepath.Join(t.TempDir(), "receipt")
				check(t, os.Rename(path, target))
				check(t, os.Symlink(target, path))
			case "digest mismatch required API":
				body, err := os.ReadFile(path)
				check(t, err)
				body[0] ^= 1
				check(t, os.WriteFile(path, body, 0600))
			}
			check(t, w.finalizeQA(t.Context()))
			verdicts, err := local.ListQAVerdicts(tracking.PageRequest{})
			check(t, err)
			task, err := local.GetTask(f.owner, f.task.ID)
			check(t, err)
			if len(verdicts.Items) != 1 {
				t.Fatal("expected one recorded verdict")
			}
			verdict := verdicts.Items[0]
			if scenario.gap == "" {
				if verdict.Outcome != tracking.QAVerdictPass || task.Phase != tracking.PhaseShip {
					t.Fatal("intact primary receipts did not allow PASS and Ship")
				}
				return
			}
			if verdict.Outcome != tracking.QAVerdictIncomplete || task.Phase != tracking.PhaseQA ||
				!strings.Contains(verdict.Body, scenario.gap+" primary native stdout evidence could not be verified.") ||
				!strings.Contains(verdict.Body, "Baseline —") {
				t.Fatalf("lost primary receipt did not preserve evidence and block Ship: %s", verdict.Body)
			}
		})
	}
}

func TestQAVerdictPinsPrimaryReceiptToExactCompletion(t *testing.T) {
	f, w, baseline := correctnessFixture(t, correctnessFixtureReport)
	local := w.runner.resources.local
	run, err := local.GetRun(f.owner, baseline.RunID)
	check(t, err)
	execution, err := local.GetHarnessExecution(f.owner, run.ID)
	check(t, err)
	stdout, stderr := execution.Completion.Stdout.Artifact, execution.Completion.Stderr.Artifact
	exact := &tracking.InboxArtifactRef{ID: stdout.ID, Version: stdout.Version}
	for name, ref := range map[string]*tracking.InboxArtifactRef{
		"absent":        nil,
		"stderr":        {ID: stderr.ID, Version: stderr.Version},
		"wrong version": {ID: stdout.ID, Version: stdout.Version + 1},
		"exact":         exact,
	} {
		t.Run(name, func(t *testing.T) {
			verified, err := w.verifyQANativeReceipt(t.Context(), run, ref)
			check(t, err)
			if verified != (name == "exact") {
				t.Fatal("normalized Raw was not bound to exact stdout")
			}
		})
	}
	namespace := "execution.harness." + string(f.owner)
	execution.Completion.Stdout.Redacted = true
	raw, err := json.Marshal(execution)
	check(t, err)
	qaDamage(t, w, namespace, string(run.ID), raw)
	verified, err := w.verifyQANativeReceipt(t.Context(), run, exact)
	check(t, err)
	if verified {
		t.Fatal("redacted stdout certified the stage")
	}
	execution.Completion.Stdout.Redacted = false
	execution.Completion.Outcome = tracking.HarnessCanceled
	raw, err = json.Marshal(execution)
	check(t, err)
	qaDamage(t, w, namespace, string(run.ID), raw)
	var summary qaVerdictSummary
	if _, err := w.summarizeQAStage(t.Context(), f.task, baseline, "Baseline", &summary); err != nil ||
		len(summary.gaps) != 1 || summary.outcome(true) != tracking.QAVerdictIncomplete {
		t.Fatalf("retained report for canceled native execution did not produce a gap: %v", err)
	}
	qaDamage(t, w, namespace, string(run.ID), []byte("{}"))
	if _, err := w.summarizeQAStage(t.Context(), f.task, baseline, "Baseline", &summary); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("a corrupt completion surfaced %v", err)
	}
}

func TestQAVerdictPreservesVerifiedFailureWhenPrimaryReceiptDisappears(t *testing.T) {
	f := newQADaemonFixture(t)
	w := f.worker(t)
	w.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+
		qaCodexCheck(t, f.head, "sh fail-check", "failure", "", ""))
	var group sync.WaitGroup
	check(t, w.schedule(t.Context(), &group))
	group.Wait()
	local := w.runner.resources.local
	baseline, err := local.LatestQABaseline(f.owner, f.task.ID)
	check(t, err)
	if baseline.Outcome != tracking.QABaselineFailed {
		t.Fatalf("fixture did not produce a failed check: %s", baseline.Outcome)
	}
	execution, err := local.GetHarnessExecution(f.owner, baseline.RunID)
	check(t, err)
	ref := execution.Completion.Stdout.Artifact
	paths, err := filepath.Glob(filepath.Join(f.cfg.DataDir, "artifacts", "*."+string(ref.ID)+".*"))
	check(t, err)
	if len(paths) != 1 {
		t.Fatal("expected exactly one owned stdout blob")
	}
	check(t, os.Remove(paths[0]))
	check(t, w.finalizeQA(t.Context()))
	verdicts, err := local.ListQAVerdicts(tracking.PageRequest{})
	check(t, err)
	if len(verdicts.Items) != 1 {
		t.Fatal("expected one recorded verdict")
	}
	verdict := verdicts.Items[0]
	if verdict.Outcome != tracking.QAVerdictFindings || !strings.Contains(verdict.Body, "sh fail-check") ||
		!strings.Contains(verdict.Body, "Baseline primary native stdout evidence could not be verified.") {
		t.Fatalf("the verdict lost a verified finding or material gap: %s", verdict.Body)
	}
}

func TestQAVerdictCredentialWithholdingStillSweepsPendingDelivery(t *testing.T) {
	f := newQADaemonFixture(t)
	w := f.worker(t)
	w.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+
		qaCodexCheck(t, f.head, "sh fail-check", "failure", "", ""))
	local := w.runner.resources.local
	var group sync.WaitGroup
	check(t, w.schedule(t.Context(), &group))
	group.Wait()
	settings, err := config.Load(f.cfg.ConfigFile)
	check(t, err)
	task, err := local.GetTask(f.owner, f.task.ID)
	check(t, err)
	check(t, w.finalizeQATask(t.Context(), settings, task))
	verdicts, err := local.ListQAVerdicts(tracking.PageRequest{})
	check(t, err)
	if len(verdicts.Items) != 1 || verdicts.Items[0].Outcome != tracking.QAVerdictFindings {
		t.Fatal("fixture requires an existing verdict awaiting delivery")
	}
	intent := verdicts.Items[0].Publication(scm.PublishReport)

	other, err := local.CreateExternalReview(f.owner, tracking.NewTask{Title: "Another local review"}, f.task.PR)
	check(t, err)
	check(t, w.schedule(t.Context(), &group))
	group.Wait()
	row, err := local.LatestQABaseline(f.owner, other.ID)
	check(t, err)
	if row.Outcome != tracking.QABaselineFailed {
		t.Fatal("fixture requires a second terminal QA baseline")
	}
	f.publication.mu.Lock()
	f.publication.badCredential = true
	f.publication.mu.Unlock()
	t.Setenv("SHIPIT_BUILD_TOKEN_QA", string(row.RunID))
	check(t, w.finalizeQA(t.Context()))
	delivery, err := local.GetQADelivery(intent.ID)
	check(t, err)
	if delivery.Dispatched || delivery.RetryAt.IsZero() || delivery.Reason == "" {
		t.Fatalf("the independent delivery was never considered: %+v", delivery)
	}
}
