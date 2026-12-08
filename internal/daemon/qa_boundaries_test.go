package daemon

import (
	"context"
	"errors"

	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

const qaFixtureToken = "qa-backend-fixture-token"

func (f qaDaemonFixture) worker(t *testing.T) qaBaselineWorker {
	t.Helper()
	db, err := store.Open(filepath.Join(f.cfg.DataDir, dbName))
	check(t, err)
	t.Cleanup(func() { check(t, db.Close()) })
	resources, err := NewResources(tracking.NewLocal(db, nil), f.cfg.DataDir)
	check(t, err)
	runner, err := NewRunner(resources)
	check(t, err)
	f.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+
		qaCodexCheck(t, f.head, "make check", "success", "", ""))
	return qaBaselineWorker{builder{cfg: f.cfg, runner: runner, db: db}}
}

func (f qaDaemonFixture) offer(t *testing.T, w qaBaselineWorker) (qaBaselineOffer, *tracking.Reservations) {
	t.Helper()
	settings, err := config.Load(w.cfg.ConfigFile)
	check(t, err)
	selection, _ := settings.Project(f.owner)
	offer, err := w.prepare(t.Context(), settings, selection.Roles["qa"], f.task)
	check(t, err)
	return offer, w.runner.resources.local.Reservations(settings)
}

func qaDamage(t *testing.T, w qaBaselineWorker, ns, key string, value []byte) {
	t.Helper()
	check(t, w.db.Write([]store.Change{{Namespace: ns, Key: key, Value: value, Delete: value == nil}}, []store.NewEvent{{Namespace: "qa.fixture"}}))
}

func TestQAWorkerPrerequisitesAndSchedulingFaults(t *testing.T) {
	for _, scenario := range []string{"config", "no binding", "wrong subject", "missing source", "missing credential", "shifted head", "upstream access", "unsupported native", "bad notice",
		"corrupt confirmed notice", "paused", "other backend", "closed store", "cancellation", "pages", "failed bind", "control corrupt", "config control corrupt", "config notice clock", "corrupt config notice"} {
		t.Run(scenario, func(t *testing.T) {
			f := newQADaemonFixture(t)
			w := f.worker(t)
			local := w.runner.resources.local
			var group sync.WaitGroup
			ctx := t.Context()
			notice := ""
			switch scenario {
			case "config":
				check(t, os.WriteFile(w.cfg.ConfigFile, []byte("bad config"), 0600))
				notice = "configuration"
			case "no binding":
				check(t, os.WriteFile(w.cfg.ConfigFile, []byte("{\"version\":1,\"roles\":{\"qa\":{\"harness\":\"codex\"}}}"), 0600))
				notice = "build_scm"
			case "wrong subject":
				revision := f.task.PR
				revision.Revision = "short"
				_, err := local.UpdatePRRevision(f.owner, f.task.ID, f.task.Revision, revision)
				check(t, err)
				notice = "full head SHA"
			case "missing source":
				qaDamage(t, w, "project.repositories", string(f.owner), nil)
				notice = "bound local repository"
			case "missing credential":
				t.Setenv("SHIPIT_BUILD_TOKEN_QA", "")
				notice = "environment reference"
			case "shifted head":
				check(t, os.WriteFile(f.changed, nil, 0600))
				notice = "changed head"
			case "upstream access":
				// A missing shared endpoint must not be treated as a missing pull.
				var count atomic.Int32
				upstream := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, request *http.Request) {
					if request.URL.Path != "/user" {
						t.Errorf("unexpected upstream probe %s", request.URL.Path)
					}
					count.Add(1)
					http.NotFound(out, request)
				}))
				defer upstream.Close()
				w.cfg.BuildTransport.API = upstream.URL
				preferred, err := local.CreateExternalReview(f.owner, tracking.NewTask{Title: "Another PR", Priority: tracking.P1},
					tracking.PRRevision{Identity: "fixture/qa#2", Revision: f.head})
				check(t, err)
				check(t, w.schedule(ctx, &group))
				group.Wait()
				entries, err := local.ListInboxEntries(f.owner, tracking.InboxFilter{}, tracking.PageRequest{})
				check(t, err)
				if count.Load() != 1 || len(entries.Items) != 1 || entries.Items[0].TaskID != preferred.ID {
					t.Fatalf("shared upstream outage probed for %d tasks with notices %+v", count.Load(), entries.Items)
				}
				return
			case "unsupported native":
				w.cfg.nativeCodexPath = filepath.Join(t.TempDir(), "missing")
				notice = "native CLI"
			case "bad notice":
				w.cfg.nativeCodexPath = filepath.Join(t.TempDir(), "missing")
				qaDamage(t, w, "execution.investigation_prerequisites", string(f.owner)+"/qa/"+string(f.task.ID)+"/provider", []byte("{}"))
				wantError(t, w.schedule(ctx, &group), store.ErrCorrupt)
				return
			case "corrupt confirmed notice":
				qaDamage(t, w, "execution.investigation_prerequisites", string(f.owner)+"/qa/"+string(f.task.ID)+"/provider", []byte("{}"))
				wantError(t, w.schedule(ctx, &group), store.ErrCorrupt)
				return
			case "paused":
				_, err := local.PauseProjectExecution(f.owner, 1, "Human")
				check(t, err)
			case "other backend":
				check(t, os.WriteFile(w.cfg.ConfigFile, []byte("{\"version\":1,\"backend\":\"todoist\"}"), 0600))
			case "closed store":
				check(t, w.db.Close())
				wantError(t, w.schedule(ctx, &group), store.ErrClosed)
				wantError(t, w.reconcile(ctx), store.ErrClosed)
				wantError(t, w.prelaunch(ctx, tracking.Run{ProjectID: f.owner}, false, "fixture"), store.ErrClosed)
				cancelled, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
				defer cancel()
				w.loop(cancelled)
				return
			case "cancellation":
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				wantError(t, w.schedule(cancelled, &group), context.Canceled)
				wantError(t, w.reconcile(cancelled), context.Canceled)
				wantError(t, w.prelaunch(cancelled, tracking.Run{ProjectID: f.owner}, false, "fixture"), context.Canceled)
				return
			case "pages":
				for i := 1; i <= tracking.DefaultPageSize; i++ {
					_, err := local.CreateProject(project.ID(fmt.Sprintf("%064x", i)), tracking.ProjectDraft{Name: "Paused fixture"})
					check(t, err)
				}
				offer, ledger := f.offer(t, w)
				for i := 0; i <= tracking.DefaultPageSize; i++ {
					claim, err := ledger.Reserve(f.owner, f.task.ID, f.task.Revision)
					check(t, err)
					run, err := local.BindQABaseline(claim, offer.spec)
					check(t, err)
					check(t, local.FinishQABaseline(f.owner, run.ID, tracking.QABaselineResult{Outcome: tracking.QABaselineDeferred}))
				}
				check(t, w.reconcile(ctx))
				_, err := local.PauseProjectExecution(f.owner, 1, "Human")
				check(t, err)
			case "failed bind":
				offer, ledger := f.offer(t, w)
				claim, err := ledger.Reserve(f.owner, f.task.ID, f.task.Revision)
				check(t, err)
				offer.spec.DecisionVersion++
				wantError(t, w.start(ctx, &group, ledger, claim, offer), tracking.ErrConflict)
				_, err = ledger.ActiveForTask(f.owner, f.task.ID)
				wantError(t, err, tracking.ErrNotFound)
				return
			case "corrupt config notice":
				qaDamage(t, w, "execution.investigation_prerequisites", string(f.owner)+"/qa//configuration", []byte("{}"))
				wantError(t, w.schedule(ctx, &group), store.ErrCorrupt)
				return
			case "config notice clock":
				check(t, os.WriteFile(w.cfg.ConfigFile, []byte("invalid"), 0600))
				w.runner.resources.local = tracking.NewLocal(w.db, func() time.Time { return time.Time{} })
				wantError(t, w.schedule(ctx, &group), tracking.ErrInvalid)
				return
			case "control corrupt", "config control corrupt":
				if scenario == "config control corrupt" {
					check(t, os.WriteFile(w.cfg.ConfigFile, []byte("invalid"), 0600))
				}
				qaDamage(t, w, "project.execution", string(f.owner), []byte("{}"))
				wantError(t, w.schedule(ctx, &group), store.ErrCorrupt)
				return
			}
			check(t, w.schedule(ctx, &group))
			group.Wait()
			if notice != "" {
				check(t, w.schedule(ctx, &group))
			}
			entries, err := local.ListInboxEntries(f.owner, tracking.InboxFilter{}, tracking.PageRequest{})
			check(t, err)
			if notice == "" {
				if len(entries.Items) != 0 {
					t.Fatalf("unexpected notices: %+v", entries)
				}
			} else if len(entries.Items) != 1 || !strings.Contains(entries.Items[0].ActionHint, notice) || scenario != "config" && entries.Items[0].TaskID != f.task.ID {
				t.Fatalf("expected task notice about %q: %+v", notice, entries)
			}
		})
	}
}

func TestQAExecutionPreparationFailureAndLostDurableReply(t *testing.T) {
	for _, scenario := range []string{"staging", "failed fetch", "wrong ref", "workspace", "prelaunch drift", "oversized workspace prompt", "pause",
		"missing run", "orphan state", "evidence conflict", "provider exit"} {
		t.Run(scenario, func(t *testing.T) {
			f := newQADaemonFixture(t)
			w := f.worker(t)
			local := w.runner.resources.local
			offer, ledger := f.offer(t, w)
			claim, err := ledger.Reserve(f.owner, f.task.ID, f.task.Revision)
			check(t, err)
			run, err := local.BindQABaseline(claim, offer.spec)
			check(t, err)
			expected := tracking.QABaselineIncomplete
			switch scenario {
			case "staging":
				w.runner.resources.dataDir = filepath.Join(f.cfg.DataDir, "missing", "data")
			case "failed fetch":
				fixtureGit(t, f.remote, "update-ref", "-d", "refs/pull/1/head")
			case "wrong ref":
				fixtureGit(t, f.remote, "update-ref", "refs/pull/1/head", f.commit)
			case "workspace":
				check(t, os.WriteFile(filepath.Join(f.cfg.DataDir, workspaceDirectory), nil, 0600))
			case "prelaunch drift":
				check(t, os.WriteFile(f.changed, nil, 0600))
			case "oversized workspace prompt":
				offer.invocation.Stdin = strings.Repeat("X", harness.MaxStdinBytes)
			case "pause":
				_, err = local.PauseProjectExecution(f.owner, 1, "Human")
				check(t, err)
				expected = tracking.QABaselineDeferred
			case "evidence conflict":
				started := run
				started.HarnessAdapter = "codex"
				_, err = w.runner.artifacts.WriteQABaselineEvidence(started, []byte("different immutable evidence"))
				check(t, err)
			case "provider exit":
				w.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+"exit 2\n")
				offer.invocation, err = w.buildInvocation(t.Context(), offer.spec.Route, "Fixture", qaFixtureToken)
				check(t, err)
			}
			if scenario == "missing run" || scenario == "orphan state" {
				decode := offer.invocation.Decode
				offer.invocation.Decode = func(line []byte) harness.Event {
					event := decode(line)
					if event.Kind == harness.EventResult {
						namespace := "execution.runs."
						if scenario == "orphan state" {
							namespace = "execution.harness."
						}
						qaDamage(t, w, namespace+string(f.owner), string(run.ID), []byte("{}"))
					}
					return event
				}
			}
			if scenario == "missing run" {
				// Reconcile a worker after a run's optimistic bind was replayed.
				var group sync.WaitGroup
				check(t, w.start(t.Context(), &group, ledger, claim, offer))
				group.Wait()
				_, err = local.GetRun(f.owner, run.ID)
				wantError(t, err, store.ErrCorrupt)
				return
			}
			err = w.execute(t.Context(), run, offer)
			if scenario == "orphan state" || scenario == "evidence conflict" {
				wantError(t, err, store.ErrCorrupt)
				return
			}
			check(t, err)
			page, err := local.ListQABaselines(tracking.PageRequest{})
			check(t, err)
			if len(page.Items) != 1 || page.Items[0].Outcome != expected {
				t.Fatalf("incorrect prelaunch outcome: %+v", page)
			}
			_, err = ledger.ActiveForTask(f.owner, f.task.ID)
			wantError(t, err, tracking.ErrNotFound)
		})
	}
}

func TestQAReportsCanceledOrRecoveredEvidenceWithoutSecondProcess(t *testing.T) {
	for _, scenario := range []string{"prepared restart", "uncertain launch", "canceled process", "existing evidence", "bad evidence", "missing run", "malformed rows"} {
		t.Run(scenario, func(t *testing.T) {
			f := newQADaemonFixture(t)
			w := f.worker(t)
			local := w.runner.resources.local
			offer, ledger := f.offer(t, w)
			claim, err := ledger.Reserve(f.owner, f.task.ID, f.task.Revision)
			check(t, err)
			run, err := local.BindQABaseline(claim, offer.spec)
			check(t, err)
			switch scenario {
			case "missing run":
				qaDamage(t, w, "execution.runs."+string(f.owner), string(run.ID), []byte("{}"))
				wantError(t, w.reconcile(t.Context()), store.ErrCorrupt)
				return
			case "malformed rows":
				qaDamage(t, w, "execution.qa_baselines", "run_"+strings.Repeat("0", 32), []byte("{}"))
				err := serve(t.Context(), investigationFixtureListener(t), w.runner.resources, w.cfg, w.db)
				if err == nil || !strings.Contains(err.Error(), "reconcile daemon QA baseline") {
					t.Fatalf("damaged ledger accepted at startup: %v", err)
				}
				return
			case "prepared restart":
				check(t, local.RecoverInterruptedExecutions(t.Context()))
			default:
				git, err := openOwnedRemoteGit(t.Context(), f.cfg.DataDir, w.cfg.BuildTransport, offer.spec.Repository.CommonDir, offer.spec.Subject.Pull.Repository, qaFixtureToken)
				check(t, err)
				defer git.close()
				check(t, git.fetchQASubject(t.Context(), offer.spec.Subject))
				bundle, err := w.runner.resources.acquireSource(t.Context(), project.Identity{ID: f.owner, CommonDir: offer.spec.Repository.CommonDir}, run.ID, offer.spec.Subject.Head.SHA, nil)
				check(t, err)
				if scenario == "uncertain launch" {
					_, _, err = local.RecordHarnessLaunch(f.owner, run.ID, run.Revision, 2, "codex", nil)
					check(t, err)
				} else if scenario == "canceled process" {
					marker := filepath.Join(t.TempDir(), "started")
					w.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+"/bin/cat >/dev/null\nprintf once > "+codexShellLiteral(marker)+"\nexec /bin/sleep 30\n")
					offer.invocation, err = w.buildInvocation(t.Context(), offer.spec.Route, "Fixture", qaFixtureToken)
					check(t, err)
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					done := make(chan error, 1)
					go func() { done <- w.execute(ctx, run, offer) }()
					waitBuildMarker(t, marker)
					cancel()
					wantError(t, <-done, context.Canceled)
				} else {
					execution, err := w.runner.Execute(t.Context(), f.owner, run.ID, run.Revision, offer.invocation, nil)
					check(t, err)
					run.HarnessAdapter = execution.Adapter
					if scenario == "bad evidence" {
						_, err = w.runner.artifacts.WriteQABaselineEvidence(run, []byte("{}"))
						check(t, err)
						wantError(t, w.reconcile(t.Context()), errQAEvidence)
						return
					}
					result, err := w.collect(t.Context(), run, offer.spec, bundle, execution, git, offer.connection)
					check(t, err)
					if result.Outcome != tracking.QABaselineSucceeded {
						t.Fatalf("baseline did not retain complete evidence: %+v", result)
					}
				}
			}
			check(t, w.reconcile(t.Context()))
			check(t, w.reconcile(t.Context()))
			page, err := local.ListQABaselines(tracking.PageRequest{})
			check(t, err)
			if len(page.Items) != 1 {
				t.Fatalf("restart duplicated stage: %+v", page)
			}
			row := page.Items[0]
			switch scenario {
			case "uncertain launch":
				if row.Outcome != "" {
					t.Fatalf("unknown process was released: %+v", row)
				}
				_, err = ledger.ActiveForTask(f.owner, f.task.ID)
				check(t, err)
			case "existing evidence":
				if row.Outcome != tracking.QABaselineSucceeded || row.Report == (tracking.InboxArtifactRef{}) {
					t.Fatalf("verified report lost on restart: %+v", row)
				}
			default:
				if row.Outcome != tracking.QABaselineIncomplete {
					t.Fatalf("lost explicit incomplete outcome: %+v", row)
				}
			}
		})
	}
}

func TestQAUsesExactReleasedRequirementsAndPreservesPinnedParent(t *testing.T) {
	f := newQADaemonFixture(t)
	w := f.worker(t)
	ctx := t.Context()
	local := w.runner.resources.local
	artifacts := w.runner.artifacts
	origin, err := local.CreateTask(f.owner, tracking.NewTask{Title: "Internal requirements", OriginalReport: "Original internal scope"})
	check(t, err)
	plan, err := artifacts.CreateArtifact(f.owner, origin.ID, tracking.ArtifactDraft{Title: "Reviewed plan",
		Provenance: tracking.Provenance{Source: tracking.SourceHuman, Author: "Operator"}}, strings.NewReader("Released internal requirements"))
	check(t, err)
	origin.Plan = tracking.PlanVersion{ArtifactID: plan.ID, Version: 1}
	extra, err := local.CreateTask(f.owner, tracking.NewTask{Title: "Parent requirements"})
	check(t, err)
	shared, err := artifacts.CreateArtifact(f.owner, extra.ID, tracking.ArtifactDraft{Title: "Reviewed parent plan",
		Provenance: tracking.Provenance{Source: tracking.SourceHuman, Author: "Operator"}}, strings.NewReader("Pinned shared plan"))
	check(t, err)
	origin.Split = tracking.SplitOrigin{ParentID: extra.ID, SharedPlan: tracking.PlanVersion{ArtifactID: shared.ID, Version: 1}}
	offer, _ := f.offer(t, w)
	prompt, err := w.qaPrompt(ctx, origin, offer.spec, qaFixtureToken)
	check(t, err)
	for _, want := range []string{"Released internal requirements", "Pinned shared plan", "Original internal scope", f.head, f.commit} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("exact requirements/subject missing from native prompt: %q", want)
		}
	}
	originalParent := origin.Split
	origin.Split.SharedPlan.Version++
	_, err = w.qaPrompt(ctx, origin, offer.spec, qaFixtureToken)
	wantError(t, err, tracking.ErrNotFound)
	origin.Split = originalParent
	origin.Plan.Version++
	_, err = w.qaPrompt(ctx, origin, offer.spec, qaFixtureToken)
	wantError(t, err, tracking.ErrNotFound)
	origin.ID, origin.PR = f.task.ID, f.task.PR
	settings, err := config.Load(w.cfg.ConfigFile)
	check(t, err)
	_, err = w.prepare(ctx, settings, offer.spec.Route, origin)
	var unmet buildPrerequisite
	if !errors.As(err, &unmet) || unmet.reason != "requirements" {
		t.Fatalf("missing plan not surfaced: %v", err)
	}
	origin.Plan = tracking.PlanVersion{}
	origin.Split = tracking.SplitOrigin{}
	origin.OriginalReport = strings.Repeat("r", harness.MaxStdinBytes)
	_, err = w.qaPrompt(ctx, origin, offer.spec, qaFixtureToken)
	wantError(t, err, errQAEvidence)
	origin.OriginalReport = string([]byte{0xff})
	if _, err = w.qaPrompt(ctx, origin, offer.spec, qaFixtureToken); err == nil {
		t.Fatal("invalid UTF-8 context accepted")
	}
}

func TestQAGitVerifiesExactOwnedCheckoutAndTrackedSource(t *testing.T) {
	for _, scenario := range []string{"missing bundle", "owner marker changed", "detached head changed", "index unreadable", "index hidden flag"} {
		t.Run(scenario, func(t *testing.T) {
			f := newQADaemonFixture(t)
			w := f.worker(t)
			offer, ledger := f.offer(t, w)
			local := w.runner.resources.local
			ctx := t.Context()
			claim, err := ledger.Reserve(f.owner, f.task.ID, f.task.Revision)
			check(t, err)
			run, err := local.BindQABaseline(claim, offer.spec)
			check(t, err)
			resources := w.runner.resources
			if scenario == "missing bundle" {
				wantError(t, resources.verifyQAWorkspace(ctx, run), tracking.ErrNotFound)
				return
			}
			git, err := openOwnedRemoteGit(ctx, f.cfg.DataDir, w.cfg.BuildTransport, offer.spec.Repository.CommonDir, offer.spec.Subject.Pull.Repository, qaFixtureToken)
			check(t, err)
			defer git.close()
			check(t, git.fetchQASubject(ctx, offer.spec.Subject))
			bundle, err := resources.acquireSource(ctx, project.Identity{ID: f.owner, CommonDir: offer.spec.Repository.CommonDir}, run.ID, f.head, nil)
			check(t, err)
			ownedErr := ErrWorkspaceDirty
			switch scenario {
			case "owner marker changed":
				check(t, os.WriteFile(filepath.Join(bundle.Directory, workspaceMarker), []byte("different owner"), 0600))
				ownedErr = ErrWorkspaceOwnership
			case "detached head changed":
				fixtureGit(t, bundle.Worktree, "checkout", "--detach", f.commit)
			case "index unreadable":
				path := fixtureGit(t, bundle.Worktree, "rev-parse", "--git-path", "index")
				check(t, os.WriteFile(path, []byte("malformed index"), 0600))
				ownedErr = ErrWorkspaceGit
			case "index hidden flag":
				fixtureGit(t, bundle.Worktree, "update-index", "--assume-unchanged", "payload")
			}
			wantError(t, resources.verifyQAWorkspace(ctx, run), ownedErr)
		})
	}
}

func TestQACollectionPreservesMissingCorruptAndStaleEvidence(t *testing.T) {
	for _, scenario := range []string{"missing stdout", "unreadable stdout", "malformed response", "missing source citation", "unknown session", "SCM unavailable",
		"credential echo", "cancel", "invalid evidence encoding", "bad immutable provenance", "artifact unreadable"} {
		t.Run(scenario, func(t *testing.T) {
			f := newQADaemonFixture(t)
			w := f.worker(t)
			offer, ledger := f.offer(t, w)
			resources := w.runner.resources
			local := resources.local
			ctx := t.Context()
			claim, err := ledger.Reserve(f.owner, f.task.ID, f.task.Revision)
			check(t, err)
			run, err := local.BindQABaseline(claim, offer.spec)
			check(t, err)
			git, err := openOwnedRemoteGit(ctx, f.cfg.DataDir, w.cfg.BuildTransport, offer.spec.Repository.CommonDir, offer.spec.Subject.Pull.Repository, qaFixtureToken)
			check(t, err)
			defer git.close()
			check(t, git.fetchQASubject(ctx, offer.spec.Subject))
			bundle, err := resources.acquireSource(ctx, project.Identity{ID: f.owner, CommonDir: offer.spec.Repository.CommonDir}, run.ID, f.head, nil)
			check(t, err)
			if scenario == "malformed response" || scenario == "missing source citation" {
				output := codexFixtureStart + codexFixtureComplete
				if scenario == "missing source citation" {
					text := qaJSON(t, qaReport{Head: f.head, Checks: []qaCheck{},
						Omissions: []qaOmission{{qaSource: qaSource{Path: "other.txt", Line: 10}, Reason: "missing gate"}}})
					output = investigationCodexOutput(text)
				}
				w.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+
					"/bin/cat >/dev/null\nprintf '%s' "+codexShellLiteral(output)+"\n")
				offer.invocation, err = w.buildInvocation(ctx, offer.spec.Route, "Fixture", qaFixtureToken)
				check(t, err)
			}
			execution, err := w.runner.Execute(ctx, f.owner, run.ID, run.Revision, offer.invocation, nil)
			check(t, err)
			run.HarnessAdapter = execution.Adapter
			if execution.Completion.Outcome != tracking.HarnessSucceeded {
				t.Fatalf("invalid collection fixture: %+v", execution)
			}
			switch scenario {
			case "missing stdout":
				execution.Completion.Stdout.Artifact = nil
			case "unreadable stdout":
				execution.Completion.Stdout.Artifact.ID = tracking.ArtifactID(strings.Repeat("0", 32))
			case "unknown session":
				execution.Completion.Result.Continuation.SessionID = ""
			case "SCM unavailable":
				check(t, os.WriteFile(f.changed, []byte("unavailable"), 0600))
			case "credential echo":
				offer.connection.token = "contributor"
			case "cancel":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			case "invalid evidence encoding":
				offer.spec.Subject.Head.Branch = string([]byte{0xff})
			case "bad immutable provenance":
				_, err = w.runner.artifacts.WriteBuildEvidence(run, []byte("Wrong stage"))
				check(t, err)
				wantError(t, w.reconcileBaseline(ctx, tracking.QABaseline{RunID: run.ID, ProjectID: run.ProjectID}), store.ErrCorrupt)
				return
			case "artifact unreadable":
				_, err = w.runner.artifacts.WriteQABaselineEvidence(run, []byte("tampered"))
				check(t, err)
				// Locate the only daemon-owned blob with these exact fixture bytes and damage it.
				check(t, filepath.WalkDir(f.cfg.DataDir, func(path string, entry os.DirEntry, walkErr error) error {
					if walkErr != nil || entry.IsDir() {
						return walkErr
					}
					if entry.Name() == dbName {
						return nil
					}
					data, err := os.ReadFile(path)
					if err == nil && string(data) == "tampered" {
						return os.WriteFile(path, []byte("altered!"), 0600)
					}
					return nil
				}))
				if err = w.reconcileBaseline(ctx, tracking.QABaseline{RunID: run.ID, ProjectID: run.ProjectID}); err == nil {
					t.Fatal("tampered artifact was trusted")
				}
				return
			}
			got, err := w.collect(ctx, run, offer.spec, bundle, execution, git, offer.connection)
			switch scenario {
			case "cancel":
				wantError(t, err, context.Canceled)
			case "invalid evidence encoding":
				if err == nil {
					t.Fatal("invalid evidence encoding accepted")
				}
			default:
				check(t, err)
				if got.Outcome != tracking.QABaselineIncomplete {
					t.Fatalf("corrupted or missing evidence accepted: %+v", got)
				}
			}
		})
	}
}
