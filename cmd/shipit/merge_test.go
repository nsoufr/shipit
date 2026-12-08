package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestMergeCLISmoke(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	head := buildFixtureGit(t, repo, "rev-parse", "HEAD")
	identity, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	for _, dir := range []string{f.data, f.config} {
		sessionOK(t, os.Mkdir(dir, 0700))
	}
	db, err := store.Open(filepath.Join(f.data, "shipit.db"))
	sessionOK(t, err)
	local := tracking.NewLocal(db, nil)
	_, err = local.CreateProject(identity.ID, tracking.ProjectDraft{Name: "Merge fixture"})
	sessionOK(t, err)
	_, err = local.EnsureProjectRepository(identity)
	sessionOK(t, err)
	sessionOK(t, db.Close())
	settings := fmt.Sprintf(`{"version":1,"projects":{%q:{"build_scm":{"repository":{"owner":"fixture","name":"shipit","id":6},"base_branch":"main","author_id":17,"token_env":"SHIPIT_BUILD_TOKEN_FIXTURE"}}}}`, identity.ID)
	configFile := filepath.Join(f.config, "config.json")
	sessionOK(t, os.WriteFile(configFile, []byte(settings), 0600))
	t.Setenv("SHIPIT_BUILD_TOKEN_FIXTURE", buildFixtureToken)

	mergedSHA := strings.Repeat("b", 40)
	var merged, mergedOther, blocked, lost atomic.Bool
	var writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+buildFixtureToken {
			t.Error("unexpected merge credential")
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			_, _ = fmt.Fprint(w, `{"id":17,"login":"fixture-user"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/fixture/shipit":
			_, _ = fmt.Fprint(w, `{"id":6,"full_name":"fixture/shipit"}`)
		case r.Method == http.MethodGet && (r.URL.Path == "/repos/fixture/shipit/pulls/7" || r.URL.Path == "/repos/fixture/shipit/pulls/8"):
			other := strings.HasSuffix(r.URL.Path, "/8")
			number := 7
			if other {
				number = 8
			}
			state, merge := "open", `"merged":false`
			if !other && merged.Load() || other && mergedOther.Load() {
				state, merge = "closed", fmt.Sprintf(`"merged":true,"merge_commit_sha":%q,"merged_at":"2026-01-02T03:04:05Z","merged_by":{"id":17,"login":"fixture-user"}`, mergedSHA)
			}
			_, _ = fmt.Fprintf(w, `{"id":%d,"number":%d,"state":%q,%s,"draft":false,"mergeable":true,"mergeable_state":"clean","head":{"ref":"fix","sha":%q,"repo":{"id":8,"full_name":"maker/shipit"}},"base":{"ref":"main","sha":%q,"repo":{"id":6,"full_name":"fixture/shipit"}}}`, 36+number, number, state, merge, head, head)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/fixture/shipit/rules/branches/main":
			_, _ = fmt.Fprint(w, "[]")
		case r.Method == http.MethodGet && r.URL.Path == "/repos/fixture/shipit/branches/main":
			_, _ = fmt.Fprint(w, `{"name":"main","protected":false}`)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/fixture/shipit/branches/main/protection":
			_, _ = fmt.Fprint(w, "{}")
		case r.Method == http.MethodGet && r.URL.Path == "/repos/fixture/shipit/commits/"+head+"/check-runs":
			_, _ = fmt.Fprint(w, `{"total_count":0,"check_runs":[]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/fixture/shipit/commits/"+head+"/status":
			_, _ = fmt.Fprintf(w, `{"sha":%q,"state":"pending","total_count":0,"statuses":[]}`, head)
		case r.Method == http.MethodPut && (r.URL.Path == "/repos/fixture/shipit/pulls/7/merge" || r.URL.Path == "/repos/fixture/shipit/pulls/8/merge"):
			writes.Add(1)
			var payload map[string]string
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || len(payload) != 1 || payload["sha"] != head {
				t.Errorf("unexpected normal merge payload: %+v / %v", payload, err)
			}
			if blocked.Load() {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			if lost.Load() {
				panic(http.ErrAbortHandler)
			}
			merged.Store(true)
			_, _ = fmt.Fprintf(w, `{"merged":true,"sha":%q,"message":"Pull Request successfully merged"}`, mergedSHA)
		default:
			t.Errorf("unexpected provider request %s %s", r.Method, r.URL.Path)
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
	if got := f.call(t, "merge", "--help"); got.code != 0 || !strings.Contains(got.out, "<task-or-pr>") {
		t.Fatalf("unusable merge help: %+v", got)
	}
	if got := f.call(t, "--json", "merge", "https://attacker.invalid/fixture/shipit/pull/7", "--force"); got.code == 0 || writes.Load() != 0 {
		t.Fatalf("untrusted merge target: %+v, writes %d", got, writes.Load())
	}
	const target = "https://github.com/fixture/shipit/pull/7"
	jsonError(t, f.call(t, "--json", "merge", "--repo", repo, "--project-id", string(identity.ID), target), 2, "invalid_arguments")
	jsonError(t, f.call(t, "--json", "merge", "--repo", filepath.Join(repo, "missing"), target), 1, "project_discovery")
	invalidConfig := filepath.Join(f.root, "invalid-merge-config")
	sessionOK(t, os.Mkdir(invalidConfig, 0700))
	sessionOK(t, os.WriteFile(filepath.Join(invalidConfig, "config.json"), []byte("malformed"), 0600))
	jsonError(t, f.call(t, "--json", "--config-dir", invalidConfig, "merge", target), 1, "configuration_error")
	got := f.call(t, "merge", target)
	if got.code != 4 || writes.Load() != 0 || !strings.Contains(got.out, "local_block") ||
		!strings.Contains(got.out, "current_qa") || !strings.Contains(got.out, "missing") || strings.Contains(got.out, "Bypassed") {
		t.Fatalf("untracked merge passed normal gates: %+v, writes %d", got, writes.Load())
	}
	blocked.Store(true)
	got = f.call(t, "merge", "--force", target)
	if got.code != 4 || writes.Load() != 1 || !strings.Contains(got.out, "HTTP 405") || !strings.Contains(got.out, "Bypassed current_qa") {
		t.Fatalf("force changed provider authority or lost the rejection: %+v, writes %d", got, writes.Load())
	}
	blocked.Store(false)
	got = f.call(t, "--json", "merge", target, "--force")
	if got.code != 0 || writes.Load() != 2 || !strings.Contains(got.out, mergedSHA) || !strings.Contains(got.out, `"version":3`) {
		t.Fatalf("forced normal merge did not capture provider revision: %+v, writes %d", got, writes.Load())
	}
	lost.Store(true)
	const secondTarget = "https://github.com/fixture/shipit/pull/8"
	got = f.call(t, "--json", "merge", secondTarget, "--force")
	if got.code != 4 || writes.Load() != 3 || !strings.Contains(got.out, `"status":"uncertain"`) {
		t.Fatalf("lost provider reply did not remain uncertain: %+v, writes %d", got, writes.Load())
	}
	stop()
	stop = start()
	got = f.call(t, "--json", "merge", target, "--force")
	if got.code != 0 || writes.Load() != 3 || !strings.Contains(got.out, mergedSHA) {
		t.Fatalf("restart lost confirmed receipt or duplicated PUT: %+v, writes %d", got, writes.Load())
	}
	got = f.call(t, "--json", "merge", secondTarget, "--force")
	if got.code != 4 || writes.Load() != 3 || !strings.Contains(got.out, `"status":"uncertain"`) {
		t.Fatalf("open pull authorized redispatch after lost reply: %+v, writes %d", got, writes.Load())
	}
	human := f.call(t, "merge", "--project-id", string(identity.ID), target)
	if human.code != 0 || !strings.Contains(human.out, "Provider merge response: "+mergedSHA) || writes.Load() != 3 {
		t.Fatalf("human result omitted confirmed provider merge: %+v", human)
	}
	mergedOther.Store(true)
	got = f.call(t, "merge", secondTarget, "--force")
	if got.code != 0 || writes.Load() != 3 || !strings.Contains(got.out, "Independently observed merge: "+mergedSHA) ||
		strings.Contains(got.out, "Provider merge response:") {
		t.Fatalf("external merge was not reported independently: %+v, writes %d", got, writes.Load())
	}
	stop()
	db, err = store.Open(filepath.Join(f.data, "shipit.db"))
	sessionOK(t, err)
	defer db.Close()
	tasks, err := tracking.NewLocal(db, nil).ListTasks(identity.ID, tracking.PageRequest{})
	sessionOK(t, err)
	if len(tasks.Items) != 0 {
		t.Fatalf("merge invented task history: %+v", tasks.Items)
	}
}

func TestMergeOutputDistinguishesConflictingEvidence(t *testing.T) {
	result := tracking.MergeReceipt{Status: tracking.MergeConfirmed, ResultRevision: strings.Repeat("a", 40),
		Observation: tracking.PRMergeReceipt{Revision: strings.Repeat("b", 40)}}
	output := formatMerge(result)
	if !strings.Contains(output, result.ResultRevision) || !strings.Contains(output, result.Observation.Revision) ||
		!strings.Contains(output, "disagree on the merged revision") {
		t.Fatalf("conflicting evidence was hidden: %s", output)
	}
}
