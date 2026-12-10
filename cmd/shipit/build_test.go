package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm/publication"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestBuildCLIMissingRoute(t *testing.T) {
	f, task, repo, commit, _, stop := investigationCLIFixture(t)
	defer stop(syscall.SIGTERM)
	scope := handoffScope(repo, task.ID)
	plan := uploadHandoffPlan(t, f, scope, "Implement only the reviewed change")
	graph := handoffGraph(t, f, scope)
	args := append(releaseHandoffArgs(task, plan, scope), "--source-commit", commit, "--graph-revision", graph.GraphRevision)
	released := successJSON[daemon.DecisionReceipt](t, f, args...)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	client := daemon.Client{RuntimeDir: f.run}
	for ctx.Err() == nil {
		entries, err := client.ListInboxEntries(ctx, task.ProjectID, tracking.InboxFilter{}, tracking.PageRequest{})
		if ctx.Err() != nil {
			break
		}
		sessionOK(t, err)
		for _, entry := range entries.Items {
			if entry.Kind == tracking.InboxIntegrationFailure && strings.Contains(entry.ActionHint, "roles.build") {
				current := successJSON[tracking.Task](t, f, scopedHandoff(scope, "task", "get")...)
				if current.Phase != tracking.PhaseBuild || current.Status != tracking.StatusQueued ||
					current.BuildDecisionVersion != released.Decision.Version || current.PR != (tracking.PRRevision{}) {
					t.Fatalf("missing route changed the released task: %+v", current)
				}
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("released Build without a route did not surface an actionable inbox entry")
}

const buildFixtureToken = "fixture-github-token-no-real-credentials"

func TestReleasedBuildCLISmoke(t *testing.T) {
	t.Run("codex repair", func(t *testing.T) {
		testReleasedBuild(t, buildFixtureOptions{adapter: "codex", repair: true})
	})
	t.Run("claude restart", func(t *testing.T) {
		testReleasedBuild(t, buildFixtureOptions{adapter: "claude-code", dropResponse: true, restartDuringPost: true})
	})
	t.Run("codex response loss with retained cache", func(t *testing.T) {
		testReleasedBuild(t, buildFixtureOptions{adapter: "codex", dropResponse: true})
	})
}

func TestReleasedBuildPreservesStagingAfterInterruptedCleanup(t *testing.T) {
	testReleasedBuild(t, buildFixtureOptions{adapter: "codex", dropResponse: true, interruptCleanup: true})
}

type buildFixtureOptions struct {
	adapter                                                   string
	repair, dropResponse, restartDuringPost, interruptCleanup bool
}

func testReleasedBuild(t *testing.T, options buildFixtureOptions) {
	f := newCLIFixture(t)
	repo, linked := prepareOnboardingRepo(t, f)
	source := buildFixtureGit(t, repo, "rev-parse", "HEAD")
	remote := filepath.Join(f.root, "bare")
	gitFixture(t, repo, "init", "--bare", "--template=", remote)
	gitFixture(t, repo, "push", remote, source+":refs/heads/main", source+":refs/heads/contributor")
	identity, err := project.Discover(t.Context(), linked)
	sessionOK(t, err)
	for _, dir := range []string{f.data, f.config} {
		sessionOK(t, os.Mkdir(dir, 0700))
	}
	dbPath := filepath.Join(f.data, "shipit.db")
	db, err := store.Open(dbPath)
	sessionOK(t, err)
	local := tracking.NewLocal(db, nil)
	_, err = local.CreateProject(identity.ID, tracking.ProjectDraft{Name: "Released Build fixture"})
	sessionOK(t, err)
	_, err = local.EnsureProjectRepository(identity)
	sessionOK(t, err)
	task, err := local.CreateTask(identity.ID, tracking.NewTask{Title: "Add payload", OriginalReport: "ORIGINAL_BUILD_SCOPE"})
	sessionOK(t, err)
	for _, step := range []tracking.WorkflowStep{tracking.QueueShaping, tracking.StartShaping, tracking.AwaitShapingDecision} {
		task, err = local.TransitionTask(identity.ID, task.ID, task.Revision, step, tracking.PRRevision{})
		sessionOK(t, err)
	}
	sessionOK(t, db.Close())

	configFile := filepath.Join(f.config, "config.json")
	settings := fmt.Sprintf(`{"version":1,"roles":{"build":{"harness":"claude-code","model":"wrong-global-model"}},"projects":{%q:{"roles":{"build":{"harness":%q,"model":"models-fixture"}},"build_scm":{"repository":{"owner":"fixture","name":"shipit","id":6},"base_branch":"main","author_id":17,"token_env":"SHIPIT_BUILD_TOKEN_FIXTURE"}}}}`, identity.ID, options.adapter)
	sessionOK(t, os.WriteFile(configFile, []byte(settings), 0600))
	t.Setenv("SHIPIT_BUILD_TOKEN_FIXTURE", buildFixtureToken)
	bin := filepath.Join(f.root, "providers")
	sessionOK(t, os.Mkdir(bin, 0700))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	marker := filepath.Join(f.root, "build-launches")
	promptFile := filepath.Join(f.root, "provider-prompt")
	priorFixture := filepath.Join(f.root, "prior-head")
	retainCache := options.dropResponse && !options.restartDuringPost
	var checkoutMarker string
	var before, staged buildFixtureIndex
	if retainCache {
		checkoutMarker = filepath.Join(f.root, "cleanup-index-boundary")
		watchBuildFixtureIndex(t, bin, checkoutMarker, options.interruptCleanup)
		common := buildFixtureGit(t, repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
		sessionOK(t, os.WriteFile(filepath.Join(common, "info", "exclude"), []byte("fixture-cache\n"), 0600))
	}
	writeBuildFixtureProvider(t, bin, options.adapter, source, marker, promptFile, priorFixture, retainCache)
	api := &buildFixtureAPI{t: t, remote: remote, dropResponse: options.dropResponse}
	if options.restartDuringPost {
		api.posted = make(chan struct{})
		api.disconnect = make(chan struct{})
	}
	server := httptest.NewServer(api)
	defer server.Close()
	if api.disconnect != nil {
		defer closeBuildChannel(api.disconnect)
	}
	start := func() func() {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		ready := make(chan struct{})
		go func() {
			done <- daemon.Run(ctx, daemon.Config{DataDir: f.data, RuntimeDir: f.run, ConfigFile: configFile,
				BuildTransport: daemon.BuildTransport{API: server.URL, BareRepository: remote},
				OnReady:        func(context.Context) error { close(ready); return nil }})
		}()
		stop := sync.OnceFunc(func() { cancel(); sessionOK(t, <-done) })
		t.Cleanup(stop)
		select {
		case <-ready:
		case err := <-done:
			cancel()
			done <- err
			t.Fatalf("daemon did not start: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("daemon readiness timed out")
		}
		return stop
	}
	stop := start()
	scope := handoffScope(linked, task.ID)
	plan := uploadHandoffPlan(t, f, scope, "EXACT_RELEASE_PLAN")
	graph := handoffGraph(t, f, scope)
	args := append(releaseHandoffArgs(task, plan, scope), "--source-commit", source, "--graph-revision", graph.GraphRevision)
	release := successJSON[daemon.DecisionReceipt](t, f, args...)
	if release.Task.Status != tracking.StatusQueued {
		t.Fatalf("release state: %+v", release)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("disabled project started a Build: %v", err)
	}
	gitFixture(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "After release", "--allow-empty")
	_ = successJSON[tracking.ExecutionControl](t, f, "project", "execution", "enable",
		"--repo", linked, "--revision", "0", "--actor", "Fixture operator")
	client := daemon.Client{RuntimeDir: f.run}
	wait := func() tracking.Task {
		deadline := time.Now().Add(10 * time.Second)
		for {
			current, err := client.GetTask(t.Context(), identity.ID, task.ID)
			sessionOK(t, err)
			if current.Phase == tracking.PhaseQA {
				return current
			}
			if current.Status == tracking.StatusFailed || time.Now().After(deadline) {
				inbox := successJSON[tracking.Page[tracking.InboxEntry]](t, f, "inbox", "list", "--repo", linked)
				t.Fatalf("Build did not reach QA: %+v inbox=%+v", current, inbox)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	readBuilds := func(checkCleanup bool) []tracking.Build {
		db, err := store.Open(dbPath)
		sessionOK(t, err)
		defer db.Close()
		local := tracking.NewLocal(db, nil)
		page, err := local.ListBuilds(tracking.PageRequest{})
		sessionOK(t, err)
		for _, row := range page.Items {
			if checkCleanup && row.Outcome == tracking.BuildReady {
				resources, err := local.GetRunResources(row.ProjectID, row.RunID)
				sessionOK(t, err)
				if retainCache {
					cache := filepath.Join(f.data, "workspaces", string(row.ProjectID), string(row.RunID), "checkout-"+string(row.RunID), "fixture-cache")
					content, err := os.ReadFile(cache)
					sessionOK(t, err)
					if resources.State != tracking.ResourcesReady || string(content) != "retained worktree cache\n" {
						t.Fatalf("Build cleanup removed dirty resource: %+v, cache %q", resources, content)
					}
					if actual := snapshotBuildFixtureIndex(t, filepath.Dir(cache)); actual != staged {
						t.Fatalf("restart changed the exact staged Git state: before %+v after %+v", staged, actual)
					}
					t.Logf("restart preserved HEAD %s, index tree %s, staged status %q and the retained cache", staged.Head, staged.Tree, staged.Status)
					continue
				}
				if resources.State != tracking.ResourcesReleased {
					manager, err := daemon.NewResources(local, f.data)
					sessionOK(t, err)
					_, cleanupErr := manager.Release(t.Context(), row.ProjectID, row.RunID)
					t.Errorf("published Build did not clean its verified workspace: state %s, retry %v", resources.State, cleanupErr)
				}
			}
		}
		return page.Items
	}
	if api.posted != nil {
		select {
		case <-api.posted:
		case <-time.After(8 * time.Second):
			t.Fatal("Build did not submit the draft before the restart")
		}
		stop()
		rows := readBuilds(false)
		if len(rows) != 1 || rows[0].Outcome != "" || !rows[0].DraftFenced || rows[0].Candidate.Head == "" {
			t.Fatalf("daemon restart did not preserve the fenced unfinished Build: %+v", rows)
		}
		closeBuildChannel(api.disconnect)
		stop = start()
	}
	current := wait()
	if current.Status != tracking.StatusQueued || current.DecisionVersion != release.Decision.Version || current.BuildDecisionVersion != 0 ||
		current.PR.Identity != "fixture/shipit#7" || !tracking.ValidResourceCommit(current.PR.Revision) {
		t.Fatalf("ready Build has wrong task/PR subject: %+v", current)
	}
	if result := buildFixtureGit(t, remote, "show", current.PR.Revision+":build.txt"); result != "tested workspace" {
		t.Fatalf("published file = %q", result)
	}
	if result := buildFixtureGit(t, remote, "rev-parse", current.PR.Revision+"^"); result != source {
		t.Fatalf("published commit did not use the released source: %q", result)
	}
	if result := buildFixtureGit(t, remote, "rev-parse", "refs/heads/contributor"); result != source {
		t.Fatalf("contributor branch changed: %q", result)
	}
	prompt, err := os.ReadFile(promptFile)
	sessionOK(t, err)
	for _, text := range []string{"EXACT_RELEASE_PLAN", "ORIGINAL_BUILD_SCOPE", source, graph.GraphRevision} {
		if !strings.Contains(string(prompt), text) {
			t.Fatalf("provider input omitted %q", text)
		}
	}
	if strings.Contains(string(prompt), buildFixtureToken) {
		t.Fatal("credential reached provider input")
	}
	wantLaunches := "launch\n"
	if options.repair {
		subject := []string{"--plan-artifact-id", string(plan.ID), "--plan-version", "1", "--pr-id", current.PR.Identity, "--pr-head", current.PR.Revision}
		step := func(task tracking.Task, step tracking.WorkflowStep) tracking.Task {
			args := scopedHandoff(scope, "task", "workflow", "step", "--revision", strconv.FormatUint(task.Revision, 10), "--step", string(step))
			return successJSON[tracking.Task](t, f, append(args, subject...)...)
		}
		failed := step(step(current, tracking.StartQA), tracking.ReportQAIncomplete)
		sessionOK(t, os.WriteFile(priorFixture, []byte(current.PR.Revision+"\n"), 0600))
		args := scopedHandoff(scope, "task", "decision", "repair", "--revision", strconv.FormatUint(failed.Revision, 10), "--actor", "Human reviewer")
		repair := successJSON[daemon.DecisionReceipt](t, f, append(args, subject...)...)
		previous := current.PR.Revision
		current = wait()
		if repair.Decision.Handoff == nil || repair.Decision.Handoff.SourceCommit != source ||
			current.DecisionVersion != repair.Decision.Version || current.PR.Identity != failed.PR.Identity ||
			buildFixtureGit(t, remote, "rev-parse", current.PR.Revision+"^") != previous ||
			buildFixtureGit(t, remote, "show", current.PR.Revision+":build.txt") != "tested workspace repaired" {
			t.Fatalf("repair did not update the same owned PR with exact ancestry: %+v", current)
		}
		wantLaunches += "launch\n"
	}
	// The draft publication receipt ends one opening sample; a repair of the
	// same PR adds none.
	type interval struct {
		Samples uint64   `json:"samples"`
		Unknown uint64   `json:"unknown"`
		Avg     *float64 `json:"avg_seconds"`
	}
	throughput := successJSON[struct {
		Throughput struct {
			Implementation struct {
				Open   interval `json:"ready_to_pr_open"`
				Merged interval `json:"pr_open_to_merged"`
			} `json:"implementation"`
		} `json:"throughput"`
	}](t, f, "metrics", "--repo", linked, "--from", time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano),
		"--to", time.Now().UTC().Format(time.RFC3339Nano)).Throughput.Implementation
	if throughput.Open.Samples != 1 || throughput.Open.Unknown != 0 || throughput.Open.Avg == nil || *throughput.Open.Avg < 0 ||
		throughput.Merged != (interval{}) {
		t.Fatalf("Build publication throughput = %+v", throughput)
	}
	var workspace string
	if retainCache {
		workspace = waitBuildFixtureIndex(t, checkoutMarker)
		publishedTree := buildFixtureGit(t, workspace, "rev-parse", current.PR.Revision+"^{tree}")
		before = snapshotBuildFixtureIndex(t, workspace)
		if before.Head != current.PR.Revision {
			t.Fatalf("cleanup did not reach the exact published private HEAD: %+v", before)
		}
		if options.interruptCleanup {
			if before.Tree == publishedTree || before.Names != "build.txt" || before.Status != "D\tbuild.txt" {
				t.Fatalf("cleanup did not pause before resetting the private index: %+v", before)
			}
		} else if before.Tree != publishedTree || before.Names != "" || before.Status != "" {
			t.Fatalf("ordinary cleanup did not normalize the index to the published tree: %+v", before)
		}
	}
	stop()
	rows := readBuilds(false)
	wantRows := 1
	if options.repair {
		wantRows = 2
	}
	if len(rows) != wantRows {
		t.Fatalf("Build receipts = %+v, want %d", rows, wantRows)
	}
	for _, row := range rows {
		if row.Outcome != tracking.BuildReady || row.BranchHead != row.Candidate.Head || row.CurrentPull.Head != row.Candidate.Head {
			t.Fatalf("durable Build subjects disagree: %+v", row)
		}
		if options.dropResponse && row.Publication.Status != publication.Observed {
			t.Fatalf("lost creation response mislabeled as confirmation: %+v", row.Publication)
		}
		if !options.dropResponse && row.Prior == (tracking.BuildPull{}) && row.Publication.Status != publication.Confirmed {
			t.Fatalf("draft creation receipt = %+v", row.Publication)
		}
	}
	if retainCache {
		row := rows[0]
		checkout := filepath.Join(f.data, "workspaces", string(row.ProjectID), string(row.RunID), "checkout-"+string(row.RunID))
		if workspace != checkout {
			t.Fatalf("cleanup indexed %q, want the owned checkout %q", workspace, checkout)
		}
		if stopped := snapshotBuildFixtureIndex(t, checkout); stopped != before {
			t.Fatalf("cleanup cancellation changed index before staging: before %+v after %+v", before, stopped)
		}
		sessionOK(t, os.WriteFile(filepath.Join(checkout, "fixture-stage"), []byte("staged separately\n"), 0600))
		buildFixtureGit(t, checkout, "add", "--", "fixture-stage")
		staged = snapshotBuildFixtureIndex(t, checkout)
		wantNames, wantStatus := "fixture-stage", "A\tfixture-stage"
		if options.interruptCleanup {
			wantNames, wantStatus = "build.txt\nfixture-stage", "D\tbuild.txt\nA\tfixture-stage"
		}
		if staged.Head != row.Candidate.Head || staged.Tree == before.Tree || staged.Names != wantNames || staged.Status != wantStatus {
			t.Fatalf("unexpected staged Git state before restart: %+v", staged)
		}
	}
	stop = start()
	if again := wait(); again.Revision != current.Revision || again.PR != current.PR {
		t.Fatalf("restart republished a task outcome: %+v", again)
	}
	artifacts := successJSON[tracking.Page[tracking.ArtifactVersion]](t, f, scopedHandoff(scope, "task", "artifact", "list")...)
	receiptFound := false
	for _, item := range artifacts.Items {
		if item.Title != "Build publication receipt" {
			continue
		}
		path := filepath.Join(t.TempDir(), "build-receipt.json")
		_ = successJSON[exportedArtifact](t, f, scopedHandoff(scope, "task", "artifact", "export", "--artifact-id", string(item.ID),
			"--version", strconv.FormatUint(item.Version, 10), "--output", path)...)
		data, err := os.ReadFile(path)
		sessionOK(t, err)
		if strings.Contains(string(data), current.PR.Revision) {
			receiptFound = true
			if strings.Contains(string(data), buildFixtureToken) || options.dropResponse && !strings.Contains(string(data), "reconciled observation") {
				t.Fatalf("publication receipt did not preserve safe exact provenance: %s", data)
			}
		}
	}
	if !receiptFound {
		t.Fatal("CLI could not export the exact Build publication receipt")
	}
	stop()
	_ = readBuilds(true)
	launches, err := os.ReadFile(marker)
	sessionOK(t, err)
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.posts != 1 || string(launches) != wantLaunches {
		t.Fatalf("expected one model launch and one POST, saw %q and %d", launches, api.posts)
	}
}

type buildFixtureIndex struct {
	Head, Tree, Names, Status string
}

func snapshotBuildFixtureIndex(t *testing.T, checkout string) buildFixtureIndex {
	t.Helper()
	return buildFixtureIndex{
		Head:   buildFixtureGit(t, checkout, "rev-parse", "HEAD"),
		Tree:   buildFixtureGit(t, checkout, "write-tree"),
		Names:  buildFixtureGit(t, checkout, "diff", "--cached", "--name-only"),
		Status: buildFixtureGit(t, checkout, "diff", "--cached", "--name-status"),
	}
}

func watchBuildFixtureIndex(t *testing.T, bin, marker string, interrupt bool) {
	t.Helper()
	git, err := exec.LookPath("git")
	sessionOK(t, err)
	git = quoteBuildFixtureArg(git)
	publish := "printf '%s\n' \"$PWD\" > " + quoteBuildFixtureArg(marker+".tmp") +
		"\n/bin/mv " + quoteBuildFixtureArg(marker+".tmp") + " " + quoteBuildFixtureArg(marker)
	script := git + " \"$@\"\n" + publish + "\nexit 0"
	if interrupt {
		script = publish + "\nexec /bin/sleep 8"
	}
	wrapper := "#!/bin/sh\nset -eu\ncase \" $* \" in\n*' read-tree --reset '*)\n" +
		script + "\n;;\nesac\nexec " + git + " \"$@\"\n"
	sessionOK(t, os.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0700))
}

func waitBuildFixtureIndex(t *testing.T, marker string) string {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(marker)
		if err == nil {
			return strings.TrimSpace(string(data))
		}
		if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("cleanup did not reach the private index boundary")
	return ""
}

func buildFixtureGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = project.GitEnvironment(os.Environ())
	data, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("fixture git %v: %v: %s", args, err, data)
	}
	return strings.TrimSpace(string(data))
}

type buildFixtureAPI struct {
	dropResponse bool
	mu           sync.Mutex
	t            *testing.T
	remote       string
	posted       chan struct{}
	disconnect   chan struct{}
	posts        int
	branch       string
	title        string
	body         string
}

func (api *buildFixtureAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	api.mu.Lock()
	defer api.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+buildFixtureToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	const prefix = "/repos/fixture/shipit"
	repo := map[string]any{"id": 6, "full_name": "fixture/shipit"}
	revision := func(branch string) map[string]any {
		return map[string]any{"sha": buildFixtureGit(api.t, api.remote, "rev-parse", "refs/heads/"+branch), "ref": branch, "repo": repo}
	}
	draft := func() map[string]any {
		return map[string]any{"id": 73, "number": 7, "state": "open", "draft": true, "user": map[string]int{"id": 17},
			"title": api.title, "body": api.body, "head": revision(api.branch), "base": revision("main")}
	}
	write := func(value any) { _ = json.NewEncoder(w).Encode(value) }
	switch {
	case r.URL.Path == "/user":
		write(map[string]int{"id": 17})
	case r.URL.Path == prefix:
		write(repo)
	case strings.HasPrefix(r.URL.Path, prefix+"/git/ref/heads/"):
		branch := strings.TrimPrefix(r.URL.Path, prefix+"/git/ref/heads/")
		rev := revision(branch)
		write(map[string]any{"ref": "refs/heads/" + branch, "object": map[string]any{"sha": rev["sha"], "type": "commit"}})
	case r.Method == http.MethodPost && r.URL.Path == prefix+"/pulls":
		var request struct {
			Title, Body, Head, Base string
			Draft                   bool
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || !request.Draft || request.Base != "main" ||
			!strings.HasPrefix(request.Head, "shipit/run_") {
			api.t.Errorf("bad draft request: %+v, %v", request, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		api.posts++
		api.branch, api.title, api.body = request.Head, request.Title, request.Body
		if api.posted != nil {
			close(api.posted)
			<-api.disconnect
		}
		if api.dropResponse {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				api.t.Error(err)
				return
			}
			_ = conn.Close()
			return
		}
		w.WriteHeader(http.StatusCreated)
		write(draft())
	case r.URL.Path == prefix+"/pulls" && api.posts > 0:
		write([]any{draft()})
	case r.URL.Path == prefix+"/pulls/7" && api.posts > 0:
		write(draft())
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func quoteBuildFixtureArg(arg string) string {
	return "'" + strings.ReplaceAll(arg, "'", "'\"'\"'") + "'"
}

func writeBuildFixtureProvider(t *testing.T, bin, adapter, source, marker, promptFile, priorFixture string, retainCache bool) {
	t.Helper()
	quote := quoteBuildFixtureArg
	const model = "models-fixture"
	report := fmt.Sprintf(`{"status":"success","workspace_head":%q,"paths":["build.txt"],"summary":"Added tested file","checks":[{"command":"verify fixture contents","exit_code":0}],"gaps":[],"title":"Build fixture","body":"Verified in the assigned checkout"}`, source)
	encoded, err := json.Marshal(report)
	sessionOK(t, err)
	common := `
test -z "${SHIPIT_BUILD_TOKEN_FIXTURE-}"
test "$(git rev-parse HEAD)" = ` + quote(source) + `
/bin/cat > ` + quote(promptFile) + `
printf 'launch\n' >> ` + quote(marker) + `
if test -s ` + quote(priorFixture) + `; then
    prior="$(/bin/cat ` + quote(priorFixture) + `)"
    test "$(git show "$prior:build.txt")" = 'tested workspace'
    printf 'tested workspace repaired\n' > build.txt
else
    printf 'tested workspace\n' > build.txt
fi
`
	if retainCache {
		common += "printf 'retained worktree cache\\n' > fixture-cache\n"
	}
	provider := adapter
	var script string
	if adapter == "codex" {
		script = `
case "$*" in
--version) printf 'codex-cli 0.174.0\n'; exit ;;
"exec --help")
    printf '%s\n' 'Usage: codex exec [OPTIONS] [PROMPT]' '  [PROMPT] read from stdin' '  --json JSON output' '  --model <MODEL> Model' '  --sandbox <MODE>' '          [possible values: read-only, workspace-write]' '  --color <COLOR>' '          [possible values: never]'
    exit ;;
esac
test "$1" = exec
test "$4" = --sandbox=workspace-write
test "$5" = --model=` + model + "\n" + common + `
/bin/cat <<'JSONL'
{"type":"thread.started","thread_id":"` + cliNativeUUID + `"}
{"type":"turn.started"}
{"type":"item.completed","item":{"id":"answer","type":"agent_message","text":` + string(encoded) + `}}
{"type":"turn.completed","usage":{"input_tokens":1,"cached_input_tokens":0,"output_tokens":1,"reasoning_output_tokens":0}}
JSONL
`
	} else {
		provider = "claude"
		script = `
case "$1" in
--version) printf '2.1.337 (Claude Code)\n'; exit ;;
--help)
    /bin/cat <<'HELP'
Usage: claude [options] [command] [prompt]
  --input-format <format>        Input (choices: "text", "stream-json")
  --output-format <format>       Output (choices: "text", "json", "stream-json")
  --permission-mode <mode>        Permission mode (choices: "acceptEdits", "dontAsk", "plan")
  --permission-prompts <target>   Who answers prompts (choices: "host", "none", default: "host")
  --model <model>                Model for this session
  --settings <file-or-json>      Additional settings
  -p, --print                    Print and exit
  --verbose                      Verbose output
HELP
    exit ;;
esac
test "$5" = --permission-mode=acceptEdits
test "$7" = --model=` + model + "\n" + common + `
printf '{"type":"system","subtype":"init","cwd":"%s","model":"` + model + `","permissionMode":"acceptEdits","claude_code_version":"2.1.337","uuid":"32a0d090-e86c-4dce-aebb-000000000001","session_id":"` + cliNativeUUID + `"}\n' "$(pwd -P)"
/bin/cat <<'JSONL'
{"type":"assistant","parent_tool_use_id":null,"message":{"id":"msg_fixture","type":"message","role":"assistant","model":"` + model + `","content":[{"type":"text","text":"fixture evidence"}]},"uuid":"32a0d090-e86c-4dce-aebb-000000000002","session_id":"` + cliNativeUUID + `"}
{"type":"result","subtype":"success","is_error":false,"result_index":0,"num_turns":1,"stop_reason":"end_turn","terminal_reason":"completed","permission_denials":[],"result":` + string(encoded) + `,"uuid":"32a0d090-e86c-4dce-aebb-000000000003","session_id":"` + cliNativeUUID + `"}
JSONL
`
	}
	sessionOK(t, os.WriteFile(filepath.Join(bin, provider), []byte("#!/bin/sh\nset -eu\n"+script), 0700))
}

func closeBuildChannel(ch chan struct{}) {
	select {
	case <-ch:
	default:
		close(ch)
	}
}
