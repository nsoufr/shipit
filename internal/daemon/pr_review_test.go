package daemon

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/scm/publication"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestPRReviewAdmissionSmoke(t *testing.T) {
	const original = "Print contributor payload. Fixes #26. TAD: inspect the emitted payload."
	f := prepareQADaemonFixture(t, original, true)
	enableCorrectnessFixture(t, f)
	prompt := filepath.Join(t.TempDir(), "review-prompt")
	baseline := qaCodexCheck(t, f.head, "make check", "", "", "")
	const placeholder = "FIXTURE_BASELINE_RUN"
	answer := correctnessFixtureAnswer(t, fixtureCorrectnessReport(f.head, f.commit, placeholder), correctnessFixtureThread)
	f.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+`
if test "$5" = --model=review-model
then
  input=$(/bin/cat)
  printf '%s\n' "$input" > `+codexShellLiteral(prompt)+`
  pin=$(printf '%s\n' "$input" | sed -n 's/^{"BaselineRun":"\([^"]*\)".*/\1/p')
  test -n "$pin"
  printf '%s' `+codexShellLiteral(answer)+` | sed "s/`+placeholder+`/$pin/g"
else
`+baseline+"fi\n")
	cancel, done := start(t, f.cfg)
	defer func() { cancel(); stopped(t, done) }()
	client := Client{RuntimeDir: f.cfg.RuntimeDir}
	receipt, err := client.ReviewPR(t.Context(), "https://github.com/FIXTURE/qa/pull/1", "")
	check(t, err)
	f.task = receipt.Task
	control, err := client.GetProjectExecution(t.Context(), f.owner)
	check(t, err)
	if f.task.Status != tracking.StatusQueued || f.task.OriginalReport != original || control.State == tracking.ExecutionEnabled {
		t.Fatalf("intake fabricated execution or history: task=%+v control=%+v", f.task, control)
	}
	artifacts, err := client.ListArtifacts(t.Context(), f.owner, f.task.ID, tracking.PageRequest{})
	check(t, err)
	if len(artifacts.Items) != 0 {
		t.Fatalf("intake fabricated artifacts: %+v", artifacts)
	}
	_, err = client.EnableProjectExecution(t.Context(), f.owner, control.Revision, "Fixture operator")
	check(t, err)
	evidence := waitQAEvidence(t, f, client)
	if evidence.Outcome != tracking.QABaselineSucceeded || evidence.Subject != receipt.Current.Subject {
		t.Fatalf("accepted baseline did not run on verified subject: %+v", evidence)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		page, err := client.ListArtifacts(t.Context(), f.owner, f.task.ID, tracking.PageRequest{})
		check(t, err)
		for _, artifact := range page.Items {
			if artifact.Title != "Independent QA correctness evidence" {
				continue
			}
			var out bytes.Buffer
			_, err = client.ExportArtifact(t.Context(), f.owner, f.task.ID, artifact.ID, artifact.Version, &out)
			check(t, err)
			var reviewed correctnessEvidence
			check(t, json.Unmarshal(out.Bytes(), &reviewed))
			rawPrompt, err := os.ReadFile(prompt)
			check(t, err)
			if reviewed.Outcome != tracking.QABaselineIncomplete || reviewed.Report == nil ||
				!strings.Contains(strings.Join(reviewed.Gaps, " "), "GitHub issue #26: Issue context: absent or inaccessible.") ||
				!bytes.Contains(rawPrompt, []byte(receipt.Current.ID)) || !bytes.Contains(rawPrompt, []byte(original)) ||
				!bytes.Contains(rawPrompt, []byte("ExternalSource")) {
				t.Fatalf("native evidence lost pinned requirement source or gap: %+v", reviewed)
			}
			if actual := fixtureGit(t, f.repo, "rev-parse", "HEAD"); actual != f.commit {
				t.Fatalf("intake or QA changed registered worktree from %s to %s", f.commit, actual)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("independent QA did not retain normalized evidence")
}

func TestPRReviewRegisteredBindingBoundaries(t *testing.T) {
	f := newResourceFixture(t)
	settings := filepath.Join(t.TempDir(), "settings.json")
	cfg := Config{ConfigFile: settings}
	tokenEnv := "SHIPIT_BUILD_TOKEN_INTAKE_FIXTURE"
	const token = "synthetic-intake-scm-value"
	t.Setenv(tokenEnv, "")
	other := project.ID(strings.Repeat("f", 64))
	_, err := f.local.CreateProject(other, tracking.ProjectDraft{Name: "Other registered worktree"})
	check(t, err)
	bound := fmt.Sprintf(`{"repository":{"owner":"fixture","name":"intake","id":22},"base_branch":"main","author_id":7,"token_env":%q}`, tokenEnv)
	writeCfg := func(owners ...project.ID) {
		projectConfig := make(map[project.ID]any)
		for _, id := range owners {
			projectConfig[id] = map[string]any{"build_scm": jsontext.Value(bound)}
		}
		raw := qaJSON(t, map[string]any{"version": 1, "projects": projectConfig})
		check(t, os.WriteFile(settings, []byte(raw), 0600))
	}
	const url = "https://github.com/fixture/intake/pull/1"
	p := prReviewRequest{URL: url}
	check(t, os.WriteFile(settings, []byte("invalid configuration"), 0600))
	_, err = reviewPR(t.Context(), f.local, cfg, p)
	resourceError(t, err, ErrPRBinding)
	_, err = reviewPR(t.Context(), f.local, cfg, prReviewRequest{URL: url, ProjectID: "invalid"})
	resourceError(t, err, tracking.ErrInvalid)
	writeCfg(f.owner, other)
	_, err = reviewPR(t.Context(), f.local, cfg, p)
	resourceError(t, err, tracking.ErrConflict)
	check(t, os.WriteFile(settings, []byte(fmt.Sprintf(`{"version":1,"backend":"todoist","projects":{%q:{"build_scm":%s}}}`, f.owner, bound)), 0600))
	_, err = reviewPR(t.Context(), f.local, cfg, p)
	resourceError(t, err, ErrPRBinding)
	writeCfg(f.owner, other)
	p.ProjectID = f.owner
	_, err = reviewPR(t.Context(), f.local, cfg, p)
	resourceError(t, err, ErrPRBinding)
	identity, err := project.Discover(t.Context(), f.repo)
	check(t, err)
	_, err = f.local.EnsureProjectRepository(identity)
	check(t, err)
	_, err = reviewPR(t.Context(), f.local, cfg, p)
	resourceError(t, err, ErrPRBinding)
	t.Setenv(tokenEnv, token)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"id":7}`)
		case "/repos/fixture/intake":
			fmt.Fprint(w, `{"full_name":"fixture/intake","id":22}`)
		case "/repos/fixture/intake/pulls/1":
			fmt.Fprintf(w, `{"id":16,"number":1,"state":"open","head":{"sha":%q,"ref":%q,"repo":{"full_name":"fixture/intake","id":22}},"base":{"sha":%q,"ref":"main","repo":{"full_name":"fixture/intake","id":22}}}`, f.commit, token, f.commit)
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
		}
	}))
	defer server.Close()
	cfg.BuildTransport.API = server.URL
	_, err = reviewPR(t.Context(), f.local, cfg, p)
	resourceError(t, err, ErrPRProvider)
	tasks, err := f.local.ListTasks(f.owner, tracking.PageRequest{})
	check(t, err)
	if len(tasks.Items) != 0 {
		t.Fatal("failed binding checks created a task")
	}
	check(t, f.db.Write([]store.Change{{Namespace: "project.repositories", Key: string(f.owner), Value: []byte("corrupt")}},
		[]store.NewEvent{{Namespace: "fixture"}}))
	_, err = reviewPR(t.Context(), f.local, cfg, p)
	resourceError(t, err, store.ErrCorrupt)
	check(t, f.db.Close())
	_, err = reviewPR(t.Context(), f.local, cfg, p)
	resourceError(t, err, store.ErrClosed)

	value, code := dispatchTracking(t.Context(), f.local, request{Method: prReviewMethod, Params: jsontext.Value(`{"url":null}`)})
	if value != nil || code != codeInvalidRequest {
		t.Fatalf("invalid configless wire call reached intake: %v %v", value, code)
	}
}

func TestPRReviewCorruptIntakeEvidenceStopsQA(t *testing.T) {
	f, w, baseline := correctnessFixture(t, correctnessFixtureReport)
	local := w.runner.resources.local
	task, err := local.GetTask(f.owner, f.task.ID)
	check(t, err)
	qaDamage(t, w, "pr.intake."+string(f.owner), "1", []byte("{}"))
	_, err = w.qaRequirements(t.Context(), task, baseline.QABaselineSpec)
	resourceError(t, err, store.ErrCorrupt)
}

func TestPRReviewVerdictIncludesIntakeGapsAndRejectsCorruptSource(t *testing.T) {
	for _, mode := range []string{"missing source", "corrupt source"} {
		t.Run(mode, func(t *testing.T) {
			f, w, baseline, review := specializedWorkerFixture(t, tracking.QAApplicability)
			report := fixtureSpecializedReport(f, tracking.QAApplicability, baseline.RunID, review.RunID)
			report.Facets = fixtureSpecializedFacets("not_applicable", "not_applicable", "not_applicable")
			runSpecializedFixture(t, &w, f, tracking.QAApplicability, report, specializedThread, "", 0, "", "")
			local := w.runner.resources.local
			task, err := local.GetTask(f.owner, f.task.ID)
			check(t, err)
			settings, err := config.Load(f.cfg.ConfigFile)
			check(t, err)
			if mode == "corrupt source" {
				qaDamage(t, w, "pr.intake."+string(f.owner), "1", []byte("{}"))
				err = w.finalizeQATask(t.Context(), settings, task)
				resourceError(t, err, store.ErrCorrupt)
				return
			}
			receipt, err := reviewPR(t.Context(), local, f.cfg, prReviewRequest{URL: "https://github.com/fixture/qa/pull/1", ProjectID: f.owner})
			check(t, err)
			check(t, w.finalizeQATask(t.Context(), settings, task))
			page, err := local.ListQAVerdicts(tracking.PageRequest{})
			check(t, err)
			if len(page.Items) != 1 || page.Items[0].Outcome != tracking.QAVerdictIncomplete || !strings.Contains(page.Items[0].Body, receipt.Current.ID) {
				t.Fatalf("active legacy review was silently certified against newly linked source: %+v", page)
			}
		})
	}
}

func TestPRReviewNewContextBlocksPendingPublicationAfterLocalPass(t *testing.T) {
	for _, mode := range []string{"before preflight", "during preflight", "after dispatch", "corrupt source"} {
		t.Run(mode, func(t *testing.T) {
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
			verdicts, err := local.ListQAVerdicts(tracking.PageRequest{})
			check(t, err)
			if len(verdicts.Items) != 1 || verdicts.Items[0].Outcome != tracking.QAVerdictPass {
				t.Fatalf("fixture did not reach a real local pass")
			}
			verdict := verdicts.Items[0]
			before, err := local.GetTask(f.owner, task.ID)
			check(t, err)
			p := f.publication
			p.mu.Lock()
			p.enabled = true
			switch mode {
			case "during preflight":
				p.beforePull = func() {
					_, err := local.IntakeExternalReview(t.Context(), f.owner, tracking.PRSource{Subject: baseline.Subject,
						Context: scm.PullContext{Title: "Outside requirements", Body: "Context changed during preflight"}})
					if err != nil {
						t.Error(err)
					}
				}
			case "after dispatch":
				p.lost = true
				p.afterReport = func() { p.hideComments = true }
			}
			p.mu.Unlock()
			observe := func() {
				intake, err := reviewPR(t.Context(), local, f.cfg, prReviewRequest{URL: "https://github.com/fixture/qa/pull/1", ProjectID: f.owner})
				check(t, err)
				if intake.Task.Phase != tracking.PhaseShip || intake.Task.Revision != before.Revision {
					t.Fatalf("intake revised a prior local PASS: %+v", intake.Task)
				}
				_, _, err = local.RecordHumanDecision(f.owner, before.ID, before.Revision,
					tracking.DecisionInput{Actor: "fixture user", Action: tracking.RetryQA, PR: before.PR, PRSource: intake.Current.ID})
				resourceError(t, err, tracking.ErrTransition)
			}
			if mode == "before preflight" {
				observe()
			}
			if mode == "corrupt source" {
				qaDamage(t, w, "pr.intake."+string(f.owner), "1", []byte("{}"))
				err := w.deliverQA(t.Context(), settings, verdict, scm.PublishReport)
				resourceError(t, err, store.ErrCorrupt)
				return
			}
			intent := verdict.Publication(scm.PublishReport)
			check(t, w.deliverQA(t.Context(), settings, verdict, scm.PublishReport))
			delivery, err := local.GetQADelivery(intent.ID)
			check(t, err)
			if mode == "after dispatch" {
				if !delivery.Dispatched || delivery.Result.Status != publication.Uncertain {
					t.Fatalf("fixture did not retain its lost report: %+v", delivery)
				}
				observe()
				p.mu.Lock()
				p.hideComments = false
				p.mu.Unlock()
				check(t, w.deliverQAAt(t.Context(), settings, verdict, scm.PublishReport, delivery.RetryAt.Add(time.Second)))
				delivery, err = local.GetQADelivery(intent.ID)
				check(t, err)
				if !delivery.Dispatched || delivery.Result.Status != publication.Confirmed {
					t.Fatalf("changed context suppressed read-only reconciliation: %+v", delivery)
				}
			} else if !delivery.Blocked || delivery.Dispatched || !strings.Contains(delivery.Reason, "external PR context") {
				t.Fatalf("expected a durable context hold: %+v", delivery)
			}
			p.mu.Lock()
			p.beforePull = func() { t.Error("terminal delivery consulted GitHub again") }
			p.mu.Unlock()
			check(t, w.deliverQA(t.Context(), settings, verdict, scm.PublishReport))
			check(t, w.deliverQA(t.Context(), settings, verdict, scm.PublishReview))
			approval, err := local.GetQADelivery(verdict.Publication(scm.PublishReview).ID)
			check(t, err)
			if !approval.Blocked || approval.Dispatched {
				t.Fatalf("approval was not held before provider preflight: %+v", approval)
			}
			p.mu.Lock()
			count := len(p.comments)
			p.mu.Unlock()
			if mode == "after dispatch" && count != 1 || mode != "after dispatch" && count != 0 {
				t.Fatalf("subsequent intake or reconciliation repeated publication: comments=%d", count)
			}
			after, err := local.GetTask(f.owner, task.ID)
			check(t, err)
			if after.Revision != before.Revision || after.PR != before.PR || after.Phase != tracking.PhaseShip {
				t.Fatalf("blocked delivery rewrote local PASS authority: before=%+v after=%+v", before, after)
			}
		})
	}
}
