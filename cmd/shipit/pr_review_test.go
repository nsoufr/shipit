package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

const reviewFixtureURL = "https://github.com/FiXtUrE/Shipit/pull/7"
const reviewFixtureBody = "Reject duplicate invoices. Fixes #21. Resolves #22.\n\nTAD: observe the invoice total.\nhttps://untrusted.invalid/issues/99"

func TestPRReviewCLISmoke(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	base := buildFixtureGit(t, repo, "rev-parse", "HEAD")
	identity, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	for _, dir := range []string{f.data, f.config} {
		sessionOK(t, os.Mkdir(dir, 0700))
	}
	db, err := store.Open(filepath.Join(f.data, "shipit.db"))
	sessionOK(t, err)
	local := tracking.NewLocal(db, nil)
	_, err = local.CreateProject(identity.ID, tracking.ProjectDraft{Name: "Intake fixture"})
	sessionOK(t, err)
	_, err = local.EnsureProjectRepository(identity)
	sessionOK(t, err)
	sessionOK(t, db.Close())
	settings := fmt.Sprintf(`{"version":1,"projects":{%q:{"build_scm":{"repository":{"owner":"fixture","name":"shipit","id":6},"base_branch":"main","author_id":17,"token_env":"SHIPIT_BUILD_TOKEN_FIXTURE"}}}}`, identity.ID)
	configFile := filepath.Join(f.config, "config.json")
	sessionOK(t, os.WriteFile(configFile, []byte(settings), 0600))
	t.Setenv("SHIPIT_BUILD_TOKEN_FIXTURE", buildFixtureToken)

	var changed, edited, cleanEdit, unavailable, wrongIdentity atomic.Bool
	var visits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		visits.Add(1)
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+buildFixtureToken {
			t.Errorf("untrusted intake request method or credential")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/user":
			_, _ = fmt.Fprint(w, `{"id":17,"login":"reviewer"}`)
		case "/repos/fixture/shipit":
			id := 6
			if wrongIdentity.Load() {
				id = 66
			}
			_, _ = fmt.Fprintf(w, `{"id":%d,"full_name":"fixture/shipit"}`, id)
		case "/repos/fixture/shipit/pulls/7", "/repos/fixture/shipit/pulls/8":
			if unavailable.Load() {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			head, body := base, reviewFixtureBody
			if changed.Load() {
				head = strings.Repeat("c", 40)
			}
			if edited.Load() {
				body = "edited later"
			}
			title := "Outside invoice fix"
			if edited.Load() {
				title = "Provider echoed " + buildFixtureToken
			}
			if cleanEdit.Load() {
				title = "Clarified invoice scope"
				body = "Record the duplicate invoice error."
			}
			id, number := 43, 7
			if strings.HasSuffix(r.URL.Path, "/8") {
				id, number = 44, 8
			}
			_, _ = fmt.Fprintf(w, `{"id":%d,"number":%d,"title":%q,"body":%q,"state":"open","merged":false,"user":{"id":18,"login":"contributor"},"head":{"ref":"invoice-fix","sha":%q,"repo":{"id":8,"full_name":"maker/shipit"}},"base":{"ref":"main","sha":%q,"repo":{"id":6,"full_name":"fixture/shipit"}}}`, id, number, title, body, head, base)
		case "/repos/fixture/shipit/issues/21":
			_, _ = fmt.Fprint(w, `{"id":92,"number":21,"title":"Duplicate invoices","body":"Record an error and keep a single invoice."}`)
		case "/repos/fixture/shipit/issues/22":
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected GET %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	start := func() func() {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		ready := make(chan struct{})
		go func() {
			done <- daemon.Run(ctx, daemon.Config{DataDir: f.data, RuntimeDir: f.run, ConfigFile: configFile,
				BuildTransport: daemon.BuildTransport{API: server.URL},
				OnReady:        func(context.Context) error { close(ready); return nil }})
		}()
		stop := sync.OnceFunc(func() { cancel(); sessionOK(t, <-done) })
		t.Cleanup(stop)
		select {
		case <-ready:
		case runErr := <-done:
			done <- runErr
			t.Fatalf("daemon did not start: %v", runErr)
		case <-t.Context().Done():
			t.Fatal(t.Context().Err())
		}
		return stop
	}
	stop := start()
	for _, bad := range []string{"http://github.com/fixture/shipit/pull/7", "https://github.com@evil.invalid/fixture/shipit/pull/7", "https://github.com/fixture/shipit/pull/%37", "https://github.com/fixture/shipit/pull/07", "https://github.com/fixture/shipit/pull/7?other=1", "https://github.com/fixture/other/pull/7"} {
		if got := f.call(t, "pr-review", bad); got.code == 0 {
			t.Fatalf("accepted untrusted URL %q", bad)
		}
	}
	if visits.Load() != 0 {
		t.Fatal("unbound URL reached credentialed provider")
	}
	jsonError(t, f.call(t, "--json", "pr-review", "http://github.com/fixture/shipit/pull/7"), 4, "invalid_input")
	jsonError(t, f.call(t, "--json", "pr-review", "https://github.com/fixture/unknown/pull/7"), 4, "pr_review_binding")
	wrongIdentity.Store(true)
	jsonError(t, f.call(t, "--json", "pr-review", reviewFixtureURL), 4, "pr_review_provider")
	wrongIdentity.Store(false)
	unavailable.Store(true)
	jsonError(t, f.call(t, "--json", "pr-review", reviewFixtureURL), 4, "pr_review_provider")
	unavailable.Store(false)
	if got := f.call(t, "pr-review", "--help"); got.code != 0 || !strings.Contains(got.out, "<pr-url>") {
		t.Fatalf("unusable intake help: %+v", got)
	}
	jsonError(t, f.call(t, "--json", "pr-review", "--repo", repo, "--project-id", string(identity.ID), reviewFixtureURL), 2, "invalid_arguments")
	jsonError(t, f.call(t, "--json", "pr-review", "--repo", filepath.Join(repo, "missing"), reviewFixtureURL), 1, "project_discovery")
	const concurrent = 4
	receipts := make(chan tracking.PRIntakeReceipt, concurrent)
	var first tracking.PRIntakeReceipt
	var group sync.WaitGroup
	for range concurrent {
		group.Go(func() {
			receipts <- successJSON[tracking.PRIntakeReceipt](t, f, "pr-review", reviewFixtureURL)
		})
	}
	group.Wait()
	close(receipts)
	for receipt := range receipts {
		if receipt.Disposition == tracking.PRIntakeCreated {
			if first.Task.ID != "" {
				t.Fatalf("more than one concurrent intake created a task")
			}
			first = receipt
		} else if receipt.Disposition != tracking.PRIntakeLinked {
			t.Fatalf("unexpected concurrent disposition %s", receipt.Disposition)
		}
	}
	if first.Disposition != "created" || !first.Task.ID.Valid() || first.Task.ProjectID != identity.ID ||
		first.Task.OriginalReport != reviewFixtureBody || first.Task.Title != "Outside invoice fix" ||
		first.Task.PR != (tracking.PRRevision{Identity: "fixture/shipit#7", Revision: base}) ||
		!first.Task.ExternalReview || first.Task.Plan != (tracking.PlanVersion{}) || first.Task.DecisionVersion != 0 ||
		first.Task.Phase != tracking.PhaseQA || first.Task.Status != tracking.StatusQueued {
		t.Fatalf("unexpected creation receipt: %+v", first.Task)
	}
	if first.Snapshot == nil || !strings.Contains(first.Snapshot.Context.Issues[0].Body, "Record an error") ||
		!strings.Contains(first.Snapshot.Context.Issues[1].Gap, "absent or inaccessible") ||
		!strings.Contains(first.Snapshot.Context.Body, "observe the invoice total") ||
		first.Snapshot.Context.Author == nil || first.Snapshot.Context.Author.Login != "contributor" {
		t.Fatalf("snapshot missing source evidence: %+v", first.Snapshot)
	}
	human := f.call(t, "pr-review", reviewFixtureURL)
	if human.code != 0 || !strings.Contains(human.out, "Issue #22. Issue context: absent or inaccessible.") {
		t.Fatalf("human output did not report linked source gaps: %+v", human)
	}
	invalidConfig := filepath.Join(f.root, "malformed")
	sessionOK(t, os.Mkdir(invalidConfig, 0700))
	sessionOK(t, os.WriteFile(filepath.Join(invalidConfig, "config.json"), []byte("malformed"), 0600))
	jsonError(t, f.call(t, "--json", "--config-dir", invalidConfig, "pr-review", reviewFixtureURL), 1, "configuration_error")
	const lostURL = "https://github.com/fixture/shipit/pull/8"
	unread, output, err := os.Pipe()
	sessionOK(t, err)
	sessionOK(t, unread.Close())
	uncertain := f.command(t, "--json", "pr-review", lostURL)
	uncertain.Stdout = output
	var stderr bytes.Buffer
	uncertain.Stderr = &stderr
	err = uncertain.Run()
	sessionOK(t, output.Close())
	if err == nil || !strings.Contains(stderr.String(), "output_error") {
		t.Fatalf("fixture did not lose the successful intake output: %v %s", err, stderr.String())
	}
	stop()
	stop = start()
	recovered := successJSON[tracking.PRIntakeReceipt](t, f, "pr-review", lostURL)
	if recovered.Disposition != tracking.PRIntakeLinked || recovered.Current.Subject.ID != 44 ||
		recovered.Task.ID == first.Task.ID || recovered.Task.Revision != 1 {
		t.Fatalf("restart did not reconcile intake with lost output: %+v", recovered)
	}
	edited.Store(true)
	client := daemon.Client{RuntimeDir: f.run}
	result := successJSON[tracking.PRIntakeReceipt](t, f, "pr-review", "--project-id", string(identity.ID), reviewFixtureURL)
	if result.Disposition != tracking.PRIntakeLinked || result.Task.ID != first.Task.ID || result.Task.Stopped ||
		result.Task.Revision != first.Task.Revision || !reflect.DeepEqual(first.Snapshot, result.Snapshot) ||
		result.Current.ID == first.Snapshot.ID || !result.ContextChanged || result.Current.Context.Title != "" ||
		!strings.Contains(strings.Join(result.Current.Context.Gaps, " "), "title was withheld") {
		t.Fatalf("repeat changed task/snapshot, ignored credential, or hid new context: %+v", result)
	}
	for _, arguments := range [][]string{{"pr-review", "--repo", repo, reviewFixtureURL}, {"--json", "pr-review", reviewFixtureURL}} {
		got := f.call(t, arguments...)
		if got.code != 0 || strings.Contains(got.out+got.errOut, buildFixtureToken) || !strings.Contains(got.out, "withheld") {
			t.Fatalf("intake did not safely withhold a configured credential")
		}
	}
	cleanEdit.Store(true)
	active, err := client.TransitionTask(t.Context(), identity.ID, first.Task.ID, first.Task.Revision, tracking.StartQA, first.Task.Plan, first.Task.PR)
	sessionOK(t, err)
	failed, err := client.TransitionTask(t.Context(), identity.ID, active.ID, active.Revision, tracking.ReportQAIncomplete, active.Plan, active.PR)
	sessionOK(t, err)
	newSource := successJSON[tracking.PRIntakeReceipt](t, f, "pr-review", reviewFixtureURL)
	hint := f.call(t, "pr-review", reviewFixtureURL)
	if hint.code != 0 || !strings.Contains(hint.out, "--pr-source "+newSource.Current.ID) {
		t.Fatalf("external retry hint omitted current source: %+v", hint)
	}
	retryArgs := []string{"task", "decision", "retry-qa", "--project-id", string(identity.ID), "--task-id", string(failed.ID),
		"--revision", strconv.FormatUint(failed.Revision, 10), "--actor", "fixture user", "--pr-id", failed.PR.Identity, "--pr-head", failed.PR.Revision}
	jsonError(t, f.call(t, append(append([]string{"--json"}, retryArgs...), "--pr-source", "")...), 2, "invalid_arguments")
	jsonError(t, f.call(t, append(append([]string{"--json"}, retryArgs...), "--pr-source", first.Current.ID)...), 6, "conflict")
	retry := successJSON[daemon.DecisionReceipt](t, f, append(retryArgs, "--pr-source", newSource.Current.ID)...)
	if retry.Decision.PRSource != newSource.Current.ID || retry.Task.OriginalReport != first.Task.OriginalReport ||
		retry.Task.Status != tracking.StatusQueued || retry.Task.Plan != first.Task.Plan {
		t.Fatalf("versioned retry did not pin observed source: %+v", retry)
	}
	recorded := f.call(t, "task", "decision", "get", "--project-id", string(identity.ID), "--task-id", string(retry.Task.ID), "--version", "1")
	if recorded.code != 0 || !strings.Contains(recorded.out, "Pinned PR source: "+newSource.Current.ID) {
		t.Fatalf("operator could not read the pinned source decision: %+v", recorded)
	}
	current, err := client.RecordHumanDecision(t.Context(), identity.ID, retry.Task.ID, retry.Task.Revision,
		tracking.DecisionInput{Action: tracking.Stop, Actor: "fixture user", PR: retry.Task.PR})
	sessionOK(t, err)
	changed.Store(true)
	result = successJSON[tracking.PRIntakeReceipt](t, f, "pr-review", reviewFixtureURL)
	if result.Disposition != tracking.PRIntakeMismatch || result.Task.ID != first.Task.ID || result.Task.PR != first.Task.PR || !result.Task.Stopped || result.Task.Revision != current.Task.Revision ||
		result.Current.Subject.Head.SHA == first.Task.PR.Revision {
		t.Fatalf("changed head overwrote tracked subject: %+v", result)
	}
	got := f.call(t, "pr-review", reviewFixtureURL)
	if got.code != 0 || !strings.Contains(got.out, "Tracked head "+base) {
		t.Fatalf("human mismatch output lost tracked subject: %+v", got)
	}
	stop()
	db, err = store.Open(filepath.Join(f.data, "shipit.db"))
	sessionOK(t, err)
	defer db.Close()
	tasks, err := tracking.NewLocal(db, nil).ListTasks(identity.ID, tracking.PageRequest{})
	sessionOK(t, err)
	if len(tasks.Items) != 2 {
		t.Fatalf("intake did not retain exactly one task per stable pull: %+v", tasks)
	}
	for _, task := range tasks.Items {
		if task.ID != first.Task.ID && task.ID != recovered.Task.ID {
			t.Fatalf("intake created an unexpected task: %+v", task)
		}
	}
}
