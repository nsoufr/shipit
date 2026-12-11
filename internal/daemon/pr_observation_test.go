package daemon

import (
	"bytes"
	"context"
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

func TestPRObservationUpdatesPausedExternalReview(t *testing.T) {
	f := prepareQADaemonFixture(t, "Original contributor requirements.", true)
	cancel, done := start(t, f.cfg)
	defer func() { cancel(); stopped(t, done) }()
	client := Client{RuntimeDir: f.cfg.RuntimeDir}
	initial, err := client.ReviewPR(t.Context(), "https://github.com/fixture/qa/pull/1", f.owner)
	check(t, err)
	_, err = client.ReviewPR(t.Context(), "https://github.com/fixture/qa/pull/1", project.ID(strings.Repeat("6", 64)))
	wantError(t, err, ErrPRBinding)
	check(t, os.WriteFile(f.changed, []byte("unavailable"), 0600))
	_, err = client.ReviewPR(t.Context(), "https://github.com/fixture/qa/pull/1", f.owner)
	wantError(t, err, ErrPRProvider)
	check(t, os.WriteFile(f.changed, []byte("new-head"), 0600))
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		task, err := client.GetTask(t.Context(), f.owner, initial.Task.ID)
		check(t, err)
		if task.PR.Revision == f.commit {
			if task.Phase != tracking.PhaseQA || task.Status != tracking.StatusQueued ||
				task.DecisionVersion != initial.Task.DecisionVersion || task.OriginalReport != initial.Task.OriginalReport {
				t.Fatalf("head observation rewrote authority or report: %+v", task)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("trusted background observation did not queue the changed head while execution was paused")
}

func waitObservedTask(t *testing.T, client Client, f qaDaemonFixture, head string) tracking.Task {
	t.Helper()
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		task, err := client.GetTask(t.Context(), f.owner, f.task.ID)
		check(t, err)
		if task.PR.Revision == head {
			return task
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("task never observed head %s", head)
	return tracking.Task{}
}

func TestPRObservationCoalescesActiveHeadsAndRestartsAtLatest(t *testing.T) {
	f := prepareQADaemonFixture(t, "Requirements for A.", true)
	paths := t.TempDir()
	contributor := filepath.Join(paths, "contributor")
	fixtureGit(t, f.repo, "clone", "--branch=main", f.remote, contributor)
	fixtureGit(t, contributor, "fetch", f.remote, "refs/pull/1/head")
	fixtureGit(t, contributor, "checkout", "--detach", f.head)
	revisions := []string{f.head}
	for _, name := range []string{"B", "C"} {
		check(t, os.WriteFile(filepath.Join(contributor, name), []byte(name+"\n"), 0600))
		fixtureGit(t, contributor, "add", name)
		fixtureGit(t, contributor, "commit", "-m", "Contributor "+name)
		revisions = append(revisions, fixtureGit(t, contributor, "rev-parse", "HEAD"))
	}
	var visible atomic.Int32
	f.publication.observePull = func(w http.ResponseWriter, _ *http.Request) bool {
		index := visible.Load()
		if index == 0 {
			return false
		}
		fmt.Fprint(w, qaJSON(t, map[string]any{"id": 42, "number": 1, "title": "Contributed change",
			"body": "Requirements for " + []string{"A", "B", "C"}[index] + ".", "user": map[string]any{"id": 72, "login": "contributor"},
			"state": "open", "merged": false, "head": map[string]any{"ref": "contributor", "sha": revisions[index], "repo": map[string]any{"id": 25, "full_name": "fork/qa"}},
			"base": map[string]any{"ref": "main", "sha": f.commit, "repo": map[string]any{"id": 24, "full_name": "fixture/qa"}}}))
		return true
	}

	launches, release, latestPrompt := filepath.Join(paths, "launches"), filepath.Join(paths, "release"), filepath.Join(paths, "latest-prompt")
	marker := "printf '%s\\n' \"$(git rev-parse HEAD)\" >> " + codexShellLiteral(launches) + "\n"
	hold := marker + "while test ! -f " + codexShellLiteral(release) + "; do /bin/sleep 0.05; done"
	first := qaCodexCheck(t, revisions[0], "make check", "head changed", hold, "")
	latest := strings.ReplaceAll(qaCodexCheck(t, revisions[2], "make check", "success", marker, ""), codexFixtureThread, "f6929145-cee4-498c-88ae-df2da5efa006")
	latest = strings.Replace(latest, "/bin/cat >/dev/null", "/bin/cat > "+codexShellLiteral(latestPrompt), 1)
	script := investigationCodexProbe + "\ncase \"$(git rev-parse HEAD)\" in\n" +
		revisions[0] + ")\n" + first + ";;\n" + revisions[2] + ")\n" + latest + ";;\n*)\n" + marker + "exit 2\n;;\nesac\n"
	f.cfg.nativeCodexPath = nativeFixturePath(t, script)
	cancel, done := start(t, f.cfg)
	defer func() {
		if done != nil {
			cancel()
			stopped(t, done)
		}
	}()
	client := Client{RuntimeDir: f.cfg.RuntimeDir}
	initial, err := client.ReviewPR(t.Context(), "https://github.com/fixture/qa/pull/1", f.owner)
	check(t, err)
	f.task = initial.Task
	control, err := client.GetProjectExecution(t.Context(), f.owner)
	check(t, err)
	enabled, err := client.EnableProjectExecution(t.Context(), f.owner, control.Revision, "Fixture operator")
	check(t, err)
	waitQAFixtureFile(t, launches, revisions[0])

	for i := 1; i < len(revisions); i++ {
		fixtureGit(t, contributor, "push", f.remote, revisions[i]+":refs/pull/1/head")
		visible.Store(int32(i))
		task := waitObservedTask(t, client, f, revisions[i])
		if task.Status != tracking.StatusQueued || task.Phase != tracking.PhaseQA || task.DecisionVersion != 0 || task.PRHeadRevision == 0 {
			t.Fatalf("fresh head was not queued behind active native execution: %+v", task)
		}
	}
	if calls, err := os.ReadFile(launches); err != nil || string(calls) != revisions[0]+"\n" {
		t.Fatalf("started a competing native run: %q %v", calls, err)
	}
	paused, err := client.PauseProjectExecution(t.Context(), f.owner, enabled.Revision, "Fixture operator")
	check(t, err)
	check(t, os.WriteFile(release, nil, 0600))
	evidence := waitQAEvidence(t, f, client)
	if evidence.Outcome != tracking.QABaselineSuperseded || evidence.Subject.Head.SHA != revisions[0] || evidence.Raw == nil {
		t.Fatalf("late old-head response lost historical evidence: %+v", evidence)
	}
	cancel()
	stopped(t, done)
	done = nil
	db, err := store.Open(filepath.Join(f.cfg.DataDir, dbName))
	check(t, err)
	local := tracking.NewLocal(db, nil)
	persisted, err := local.GetPRObservation(f.owner, f.task.ID)
	check(t, err)
	if persisted.State != tracking.PRPending || persisted.Head != revisions[2] || persisted.PullID != initial.Current.Subject.ID {
		t.Fatalf("restart would lose latest trusted observation: %+v", persisted)
	}
	check(t, db.Close())

	cancel, done = start(t, f.cfg)
	task := waitObservedTask(t, client, f, revisions[2])
	if task.Status != tracking.StatusQueued {
		t.Fatalf("restart bypassed pause: %+v", task)
	}
	_, err = client.EnableProjectExecution(t.Context(), f.owner, paused.Revision, "Fixture operator")
	check(t, err)
	waitQAFixtureFile(t, launches, revisions[2])
	waitQAFixtureFile(t, latestPrompt, "Requirements for C.")
	calls, err := os.ReadFile(launches)
	check(t, err)
	if string(calls) != revisions[0]+"\n"+revisions[2]+"\n" {
		t.Fatalf("intermediate head ran or latest head duplicated: %q", calls)
	}
	prompt, err := os.ReadFile(latestPrompt)
	check(t, err)
	if !bytes.Contains(prompt, []byte("Requirements for A.")) || bytes.Contains(prompt, []byte("Requirements for B.")) ||
		!bytes.Contains(prompt, []byte("ExternalSource")) {
		t.Fatalf("latest attempt was not bound to its own requirements: %q", prompt)
	}
}

func waitQAFixtureFile(t *testing.T, path, want string) {
	t.Helper()
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if bytes, err := os.ReadFile(path); err == nil && strings.Contains(string(bytes), want) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("missing native fixture output %q in %s", want, path)
}

func TestPRObservationUnavailablePeerDoesNotDelayReadyQA(t *testing.T) {
	f := newQADaemonFixture(t)
	w := f.worker(t)
	local := w.runner.resources.local
	preferred, err := local.CreateExternalReview(f.owner, tracking.NewTask{Title: "Unavailable trusted pull", Priority: tracking.P1},
		tracking.PRRevision{Identity: "fixture/qa#2", Revision: f.head})
	check(t, err)
	check(t, w.observePulls(t.Context()))
	unknown, err := local.GetPRObservation(f.owner, preferred.ID)
	check(t, err)
	if unknown.State != tracking.PRUnavailable || unknown.Pull.Number != 2 || unknown.PullID != 0 {
		t.Fatalf("unavailable peer was certified: %+v", unknown)
	}
	ready, err := local.GetPRObservation(f.owner, f.task.ID)
	check(t, err)
	if ready.State != tracking.PRPending || ready.PullID != 42 {
		t.Fatalf("available peer was not observed: %+v", ready)
	}
	var group sync.WaitGroup
	check(t, w.schedule(t.Context(), &group))
	group.Wait()
	baseline, err := local.LatestQABaseline(f.owner, f.task.ID)
	check(t, err)
	if baseline.Outcome != tracking.QABaselineSucceeded {
		t.Fatalf("unavailable high priority pull prevented ready QA: %+v", baseline)
	}
	task, err := local.GetTask(f.owner, preferred.ID)
	check(t, err)
	if task.Status != tracking.StatusQueued || task.Revision != preferred.Revision {
		t.Fatalf("availability loss triggered execution or fabricated a failure: %+v", task)
	}
}

func TestPRObservationRecordsExternalMergeAndOutageForStoppedTask(t *testing.T) {
	f := newQADaemonFixture(t)
	w := f.worker(t)
	local := w.runner.resources.local
	revision := strings.Repeat("c", 40)
	mergedAt := time.Date(2026, 8, 7, 6, 5, 4, 0, time.UTC)
	var providerState atomic.Int32
	f.publication.observePull = func(out http.ResponseWriter, request *http.Request) bool {
		readState := providerState.Load()
		if readState == 2 {
			http.NotFound(out, request)
			return true
		}
		facts := map[string]any{"id": 42, "number": 1, "state": "closed", "merged": readState == 1, "merge_commit_sha": revision,
			"updated_at": "2026-08-07T06:05:05Z", "head": map[string]any{"ref": "contributor", "sha": f.head, "repo": nil},
			"base": map[string]any{"ref": "main", "sha": f.commit, "repo": map[string]any{"id": 24, "full_name": "fixture/qa"}}}
		if readState == 1 {
			facts["merged_at"] = mergedAt
		}
		fmt.Fprint(out, qaJSON(t, facts))
		return true
	}
	at := mergedAt.Add(time.Hour)
	local = tracking.NewLocal(w.db, func() time.Time { return at })
	w.runner.resources.local = local
	check(t, w.observePulls(t.Context()))
	closed, err := local.GetPRObservation(f.owner, f.task.ID)
	check(t, err)
	if closed.State != tracking.PRClosed || closed.Merge != (tracking.PRMergeReceipt{}) {
		t.Fatalf("test merge SHA was interpreted as actual merge: %+v", closed)
	}
	task, _, err := local.RecordHumanDecision(f.owner, f.task.ID, f.task.Revision, tracking.DecisionInput{
		Action: tracking.Stop, Actor: "Fixture operator", PR: f.task.PR})
	check(t, err)
	providerState.Store(1)
	check(t, w.observePulls(t.Context()))
	merged, err := local.GetPRObservation(f.owner, f.task.ID)
	check(t, err)
	if merged.State != tracking.PRMerged || merged.Merge != (tracking.PRMergeReceipt{Revision: revision, MergedAt: mergedAt, ObservedAt: at}) ||
		merged.ProjectID != f.owner || merged.TaskID != f.task.ID || merged.PullID != 42 || merged.Pull.Repository.ID != 24 {
		t.Fatalf("actual merge lost provider evidence: %+v", merged)
	}
	providerState.Store(2)
	check(t, w.observePulls(t.Context()))
	unavailable, err := local.GetPRObservation(f.owner, f.task.ID)
	check(t, err)
	if unavailable.State != tracking.PRUnavailable || unavailable.Merge != merged.Merge {
		t.Fatalf("outage erased actual merge observation: %+v", unavailable)
	}
	current, err := local.GetTask(f.owner, f.task.ID)
	check(t, err)
	if current.Revision != task.Revision || !current.Stopped || current.Phase != tracking.PhaseQA {
		t.Fatalf("merge bypassed user Stop or changed delivery state: %+v", current)
	}
}

func TestPRObservationProjectReadFences(t *testing.T) {
	for _, scenario := range []string{"pages", "config", "canceled", "missing credential", "missing repository", "corrupt repository",
		"offline Git", "corrupt task", "corrupt receipt", "invalid clock"} {
		t.Run(scenario, func(t *testing.T) {
			f := newQADaemonFixture(t)
			w := f.worker(t)
			local := w.runner.resources.local
			settings, err := config.Load(w.cfg.ConfigFile)
			check(t, err)
			binding, _ := settings.BuildBinding(f.owner)
			if scenario == "pages" {
				for i := 1; i <= tracking.DefaultPageSize; i++ {
					_, err := local.CreateProject(project.ID(fmt.Sprintf("%064x", i)), tracking.ProjectDraft{Name: "Unbound project"})
					check(t, err)
					_, err = local.CreateTask(f.owner, tracking.NewTask{Title: fmt.Sprintf("Unlinked task %d", i)})
					check(t, err)
				}
				check(t, w.observePulls(t.Context()))
				got, err := local.GetPRObservation(f.owner, f.task.ID)
				check(t, err)
				if got.State != tracking.PRPending {
					t.Fatalf("paged registered task was not polled: %+v", got)
				}
				return
			}
			var wantErr error
			switch scenario {
			case "config":
				check(t, os.WriteFile(w.cfg.ConfigFile, []byte("invalid"), 0600))
			case "canceled":
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				wantError(t, w.observePulls(ctx), context.Canceled)
				wantError(t, w.observeProjectPulls(ctx, f.owner, binding, config.Config{}), context.Canceled)
				return
			case "missing credential":
				t.Setenv(binding.TokenEnv, "")
			case "missing repository":
				qaDamage(t, w, "project.repositories", string(f.owner), nil)
			case "corrupt repository":
				qaDamage(t, w, "project.repositories", string(f.owner), []byte("{}"))
				wantErr = store.ErrCorrupt
			case "offline Git":
				repository, err := local.GetProjectRepository(f.owner)
				check(t, err)
				check(t, os.Rename(repository.CommonDir, repository.CommonDir+".offline"))
			case "corrupt task":
				qaDamage(t, w, "tracking.tasks."+string(f.owner), string(f.task.ID), []byte("{}"))
				wantErr = store.ErrCorrupt
			case "corrupt receipt":
				qaDamage(t, w, "pr.github_observation", string(f.owner)+"/"+string(f.task.ID), []byte("{}"))
				wantErr = store.ErrCorrupt
			case "invalid clock":
				w.runner.resources.local = tracking.NewLocal(w.db, func() time.Time { return time.Time{} })
				wantErr = tracking.ErrInvalid
			}
			err = w.observePulls(t.Context())
			if wantErr != nil {
				wantError(t, err, wantErr)
				return
			}
			check(t, err)
			got, err := local.GetPRObservation(f.owner, f.task.ID)
			check(t, err)
			want := tracking.PRLifecycle("")
			switch scenario {
			case "missing credential":
				want = tracking.PRUnavailable
			case "offline Git":
				want = tracking.PRPending
			}
			if got.State != want {
				t.Fatalf("untrusted repository or credentials affected tracked lifecycle: %+v", got)
			}
		})
	}
}

func TestPRObservationDoesNotRetainCredentialInUpstreamFields(t *testing.T) {
	for _, field := range []string{"head SHA", "head branch", "merged SHA"} {
		t.Run(field, func(t *testing.T) {
			f := newQADaemonFixture(t)
			w := f.worker(t)
			local := w.runner.resources.local
			const token = "deadbeef"
			sha := strings.Repeat(token, 5)
			t.Setenv("SHIPIT_BUILD_TOKEN_QA", token)
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case "/user":
					fmt.Fprint(out, "{\"id\":71}")
				case "/repos/fixture/qa":
					fmt.Fprint(out, "{\"id\":24,\"full_name\":\"fixture/qa\"}")
				case "/repos/fixture/qa/pulls/1":
					head := map[string]any{"ref": "candidate", "sha": f.head, "repo": map[string]any{"id": 25, "full_name": "fork/qa"}}
					facts := map[string]any{"id": 42, "number": 1, "state": "open", "merged": false, "head": head,
						"base": map[string]any{"ref": "main", "sha": f.commit, "repo": map[string]any{"id": 24, "full_name": "fixture/qa"}}}
					switch field {
					case "head SHA":
						head["sha"] = sha
					case "head branch":
						head["ref"] = token
					case "merged SHA":
						facts["state"], facts["merged"], facts["merge_commit_sha"] = "closed", true, sha
					}
					fmt.Fprint(out, qaJSON(t, facts))
				default:
					t.Errorf("unexpected route %s", request.URL.Path)
				}
			}))
			defer server.Close()
			w.cfg.BuildTransport.API = server.URL
			check(t, w.observePulls(t.Context()))
			observation, err := local.GetPRObservation(f.owner, f.task.ID)
			check(t, err)
			if observation.State != tracking.PRUnavailable || observation.Merge != (tracking.PRMergeReceipt{}) ||
				observation.Head != "" || observation.Base != "" {
				t.Fatalf("retained credential-bearing provider metadata: %+v", observation)
			}
		})
	}
}

func TestPRObservationLateCorrectnessReadsHistoricalRequirements(t *testing.T) {
	f, w, baseline := correctnessFixture(t, correctnessFixtureReport)
	local := w.runner.resources.local
	upstream, err := reviewPR(t.Context(), local, w.cfg, prReviewRequest{URL: "https://github.com/fixture/qa/pull/1", ProjectID: f.owner})
	check(t, err)
	if upstream.Task.ID != f.task.ID || upstream.Current.Subject != baseline.Subject {
		t.Fatalf("fixture did not record the original review's intake evidence: %+v", upstream)
	}
	paths := t.TempDir()
	launches, release := filepath.Join(paths, "launches"), filepath.Join(paths, "release")
	report := fixtureCorrectnessReport(f.head, f.commit, baseline.RunID)
	script := investigationCodexProbe + "\n/bin/cat >/dev/null\nprintf '%s' started > " + codexShellLiteral(launches) +
		"\nwhile test ! -f " + codexShellLiteral(release) + "; do /bin/sleep 0.05; done\nprintf '%s' " +
		codexShellLiteral(correctnessFixtureAnswer(t, report, correctnessFixtureThread)) + "\n"
	w.cfg.nativeCodexPath = nativeFixturePath(t, script)
	var group sync.WaitGroup
	check(t, w.schedule(t.Context(), &group))
	defer group.Wait()
	defer func() { _ = os.WriteFile(release, nil, 0600) }()
	waitQAFixtureFile(t, launches, "started")
	check(t, os.WriteFile(f.changed, nil, 0600))
	check(t, w.observePulls(t.Context()))
	current, err := local.GetTask(f.owner, f.task.ID)
	check(t, err)
	if current.PR.Revision != f.commit || current.Status != tracking.StatusQueued {
		t.Fatalf("changed head was not queued while correctness was running: %+v", current)
	}
	check(t, os.WriteFile(release, nil, 0600))
	group.Wait()
	stage, err := local.LatestQACorrectness(f.owner, f.task.ID)
	check(t, err)
	if stage.Subject != baseline.Subject || stage.Outcome != tracking.QABaselineSuperseded || stage.Report.ID == "" {
		t.Fatalf("older correctness evidence was lost or became authoritative: %+v", stage)
	}
	run, err := local.GetRun(f.owner, stage.RunID)
	check(t, err)
	content, err := w.runner.artifacts.OpenQABaselineEvidence(t.Context(), run)
	check(t, err)
	body, err := boundedArtifactText(content, harness.MaxCaptureBytes)
	check(t, err)
	if !strings.Contains(body, "No verified intake source was pinned for this external QA attempt.") ||
		strings.Contains(body, "Pinned external requirements were captured for a different PR subject.") {
		t.Fatalf("correctness callback used the newer head's requirements: %s", body)
	}
}

func TestPRObservationFencesSelectionDuringProviderRead(t *testing.T) {
	for _, fate := range []string{"already damaged", "damaged during read", "closed during read"} {
		t.Run(fate, func(t *testing.T) {
			f := newQADaemonFixture(t)
			w := f.worker(t)
			local := w.runner.resources.local
			check(t, w.observePulls(t.Context()))
			observed, err := local.GetPRObservation(f.owner, f.task.ID)
			check(t, err)
			damage := func() {
				qaDamage(t, w, "pr.github_observation", string(f.owner)+"/"+string(f.task.ID), []byte("{}"))
			}
			var want error = store.ErrCorrupt
			switch fate {
			case "already damaged":
				damage()
			case "damaged during read":
				f.publication.beforePull = damage
			case "closed during read":
				want = tracking.ErrQATaskPrerequisite
				f.publication.beforePull = func() {
					closed := observed
					closed.State = tracking.PRClosed
					check(t, local.RecordPRObservation(t.Context(), f.task, observed, closed, nil))
				}
			}
			settings, err := config.Load(w.cfg.ConfigFile)
			check(t, err)
			selection, _ := settings.Project(f.owner)
			_, err = w.prepare(t.Context(), settings, selection.Roles["qa"], f.task)
			wantError(t, err, want)
		})
	}
}

func TestPRCorrectionConflictingMergeSignalsKeepTrackedHead(t *testing.T) {
	f := newQADaemonFixture(t)
	w := f.worker(t)
	local := w.runner.resources.local
	check(t, w.observePulls(t.Context()))
	first, err := local.GetPRObservation(f.owner, f.task.ID)
	check(t, err)
	if first.State != tracking.PRPending || first.Head != f.head {
		t.Fatalf("normal open pull was not observed: %+v", first)
	}

	var includeMergeTime atomic.Bool
	includeMergeTime.Store(true)
	f.publication.observePull = func(out http.ResponseWriter, request *http.Request) bool {
		if request.Method != http.MethodGet {
			t.Errorf("unexpected mutation %s %s", request.Method, request.URL.Path)
			out.WriteHeader(http.StatusMethodNotAllowed)
			return true
		}
		facts := map[string]any{"id": 42, "number": 1, "state": "open",
			"head": map[string]any{"ref": "contributor", "sha": f.commit, "repo": map[string]any{"id": 25, "full_name": "fork/qa"}},
			"base": map[string]any{"ref": "main", "sha": f.commit, "repo": map[string]any{"id": 24, "full_name": "fixture/qa"}}}
		if includeMergeTime.Load() {
			facts["merged_at"] = "2026-01-02T03:04:05Z"
		}
		fmt.Fprint(out, qaJSON(t, facts))
		return true
	}
	check(t, w.observePulls(t.Context()))
	unavailable, err := local.GetPRObservation(f.owner, f.task.ID)
	check(t, err)
	current, err := local.GetTask(f.owner, f.task.ID)
	check(t, err)
	if unavailable.State != tracking.PRUnavailable || unavailable.PullID != first.PullID ||
		unavailable.Head != "" || unavailable.Merge != (tracking.PRMergeReceipt{}) ||
		current.PR != f.task.PR || current.Revision != f.task.Revision {
		t.Fatalf("contradictory lifecycle metadata changed tracked authority: %+v %+v", unavailable, current)
	}

	includeMergeTime.Store(false)
	check(t, w.observePulls(t.Context()))
	current, err = local.GetTask(f.owner, f.task.ID)
	check(t, err)
	if current.PR.Revision != f.commit || current.PRHeadRevision == 0 {
		t.Fatalf("a coherent open read did not advance the tracked head: %+v", current)
	}
}
