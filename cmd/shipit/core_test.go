package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

type cliFixture struct {
	binary   string
	root     string
	checkout string
	config   string
	data     string
	run      string
}

func newCLIFixture(t *testing.T) cliFixture {
	t.Helper()
	root := shortTempDir(t)
	f := cliFixture{
		binary: filepath.Join(root, "shipit"),
		root:   root,
		config: filepath.Join(root, "config"),
		data:   filepath.Join(root, "data"),
		run:    filepath.Join(root, "run"),
	}
	if prebuilt := os.Getenv("SHIPIT_TEST_CLI_BINARY"); prebuilt != "" {
		binary, err := os.ReadFile(prebuilt)
		if err != nil {
			t.Fatalf("read compiled Shipit: %v", err)
		}
		if err := os.WriteFile(f.binary, binary, 0700); err != nil {
			t.Fatalf("copy compiled Shipit: %v", err)
		}
		return f
	}
	args := []string{"build", "-buildvcs=false", "-o", f.binary}
	if os.Getenv("SHIPIT_COVERAGE_DIR") != "" {
		args = append(args, "-cover", "-covermode=atomic", "-coverpkg=./...")
	}
	build := exec.CommandContext(t.Context(), "go", append(args, "./cmd/shipit")...)
	build.Dir = filepath.Join("..", "..")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build Shipit: %v\n%s", err, output)
	}
	return f
}

func shortTempDir(t *testing.T) string {
	t.Helper()
	// The canonical macOS TMPDIR can be too long for the nested XDG socket.
	path, err := os.MkdirTemp("/tmp", "shipit-cli-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(path); err != nil {
			t.Error(err)
		}
	})
	root, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func (f cliFixture) command(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), f.binary, args...)
	cmd.Dir = f.root
	if f.checkout != "" {
		cmd.Dir = f.checkout
	}
	cmd.Env = append(cmd.Environ(),
		"SHIPIT_CONFIG_DIR="+f.config,
		"SHIPIT_DATA_DIR="+f.data,
		"SHIPIT_RUNTIME_DIR="+f.run,
		// The overview finds conversations in these stores, never in the
		// person's own.
		"SHIPIT_CLAUDE_CONFIG_DIR="+filepath.Join(f.root, "stores", "claude"),
		"SHIPIT_CODEX_HOME="+filepath.Join(f.root, "stores", "codex"),
	)
	if coverage := os.Getenv("SHIPIT_COVERAGE_DIR"); coverage != "" {
		cmd.Env = append(cmd.Env, "GOCOVERDIR="+coverage)
	}
	return cmd
}

type cliResult struct {
	code   int
	out    string
	errOut string
}

func runCommand(t *testing.T, cmd *exec.Cmd) cliResult {
	t.Helper()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	result := cliResult{out: string(out), errOut: stderr.String()}
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatal(err)
		}
		result.code = exit.ExitCode()
	}
	return result
}

func (f cliFixture) call(t *testing.T, args ...string) cliResult {
	t.Helper()
	cmd := f.command(t, args...)
	if flowControlArgs(args) {
		return runConfirmedCommand(t, cmd)
	}
	return runCommand(t, cmd)
}

func successJSON[T any](t *testing.T, f cliFixture, args ...string) T {
	t.Helper()
	got := f.call(t, append([]string{"--json"}, args...)...)
	var result T
	if got.code != 0 || got.errOut != "" || json.Unmarshal([]byte(got.out), &result) != nil {
		t.Fatalf("command %v did not return a JSON result: %#v", args, got)
	}
	return result
}

func jsonError(t *testing.T, got cliResult, exitCode int, errorCode string) {
	t.Helper()
	var envelope struct {
		Error struct {
			Code    string
			Message string
		}
	}
	if got.code != exitCode || got.out != "" ||
		json.Unmarshal([]byte(got.errOut), &envelope) != nil ||
		envelope.Error.Code != errorCode || envelope.Error.Message == "" {
		t.Fatalf("want %d/%s, got %#v", exitCode, errorCode, got)
	}
}

func gitFixture(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func (f cliFixture) startDaemon(t *testing.T, args ...string) func(os.Signal) cliResult {
	t.Helper()
	return startCLIDaemon(t, f.command(t, args...), f.run)
}

func startCLIDaemon(t *testing.T, cmd *exec.Cmd, runtimeDir string) func(os.Signal) cliResult {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		select {
		case <-done:
		default:
			_ = cmd.Process.Kill()
			<-done
		}
	})
	client := daemon.Client{RuntimeDir: runtimeDir}
	deadline := time.After(5 * time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if health, err := client.Health(t.Context()); err == nil && health.Status == "ready" {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("daemon exited before readiness: %v, stdout=%q stderr=%q", err, stdout.String(), stderr.String())
		case <-deadline:
			t.Fatal("daemon did not become ready")
		case <-ticker.C:
		}
	}
	return func(signal os.Signal) cliResult {
		t.Helper()
		if err := cmd.Process.Signal(signal); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if signal == syscall.SIGKILL {
				var exit *exec.ExitError
				if errors.As(err, &exit) {
					if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() && status.Signal() == syscall.SIGKILL {
						return cliResult{code: exit.ExitCode(), out: stdout.String(), errOut: stderr.String()}
					}
				}
				t.Fatalf("daemon did not exit from SIGKILL: %v", err)
			}
			if err != nil || stderr.Len() != 0 {
				t.Fatalf("daemon exit: %v, stdout=%q stderr=%q", err, stdout.String(), stderr.String())
			}
		case <-time.After(5 * time.Second):
			t.Fatal("daemon did not shut down")
		}
		if _, err := os.Lstat(filepath.Join(runtimeDir, "shipit.sock")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("socket still present: %v", err)
		}
		return cliResult{out: stdout.String(), errOut: stderr.String()}
	}
}

func TestCoreCLISmoke(t *testing.T) {
	f := newCLIFixture(t)
	repo := filepath.Join(f.root, "repo")
	tree := filepath.Join(f.root, "linked")
	gitFixture(t, f.root, "init", "-q", repo)
	gitFixture(t, repo, "-c", "user.name=Smoke", "-c", "user.email=smoke@example.invalid", "commit", "-qm", "fixture", "--allow-empty")
	gitFixture(t, repo, "worktree", "add", "-q", "--detach", tree)
	before := gitSnapshot(t, repo)

	jsonError(t, f.call(t, "--json", "health"), 3, "unavailable")
	jsonError(t, f.call(t, "--json", "project", "create", "--repo", repo, "--name", "Service absent"), 3, "unavailable")
	for _, path := range []string{f.config, f.data, f.run} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a normal client touched %s: %v", path, err)
		}
	}

	stop := f.startDaemon(t, "daemon")
	health := successJSON[daemon.Health](t, f, "health")
	if health.Version != 1 || health.Status != "ready" {
		t.Fatalf("health = %#v", health)
	}
	if got := f.call(t, "health"); got.code != 0 || !strings.Contains(got.out, "ready") || got.errOut != "" {
		t.Fatalf("human health = %#v", got)
	}

	want, err := project.Discover(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	name := "App\n\x1b[2J\u009b31m\u202e"
	p := successJSON[tracking.Project](t, f, "project", "create", "--repo", repo, "--name", name, "--description", "docs\n\x1b]52;test\x07")
	if p.ID != want.ID || p.Name != name || p.Revision != 1 {
		t.Fatalf("project = %#v", p)
	}
	cmd := f.command(t, "--json", "project", "get")
	cmd.Dir = tree
	got := runCommand(t, cmd)
	var linked tracking.Project
	if got.code != 0 || got.errOut != "" || json.Unmarshal([]byte(got.out), &linked) != nil || !reflect.DeepEqual(linked, p) {
		t.Fatalf("linked project = %#v, want %#v", got, p)
	}
	assertSafeText(t, got.out)
	assertSafeText(t, f.call(t, "project", "get", "--repo", tree).out)
	jsonError(t, f.call(t, "--json", "project", "create", "--repo", tree, "--name", "Duplicate"), 6, "conflict")

	updated := successJSON[tracking.Project](t, f, "project", "update", "--repo", tree, "--revision", "1", "--name", "Renamed")
	if updated.ID != p.ID || updated.Name != "Renamed" || updated.Description != p.Description || updated.Revision != 2 {
		t.Fatalf("updated project = %#v", updated)
	}
	jsonError(t, f.call(t, "--json", "project", "update", "--repo", repo, "--revision", "1", "--description=", "--name", "Stale"), 6, "conflict")
	updated = successJSON[tracking.Project](t, f, "project", "update", "--project-id", string(p.ID), "--revision", "2", "--description=")
	if updated.Description != "" || updated.Name != "Renamed" || updated.Revision != 3 {
		t.Fatalf("cleared project = %#v", updated)
	}

	second := strings.Repeat("f", 64)
	if second == string(p.ID) {
		t.Fatal("unexpected fixture ID collision")
	}
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", second, "--name", "Second")
	empty := successJSON[tracking.Page[tracking.Task]](t, f, "task", "list", "--project-id", second)
	if empty.Items == nil || len(empty.Items) != 0 || empty.NextCursor != "" {
		t.Fatalf("empty task page = %#v", empty)
	}
	firstPage := successJSON[tracking.Page[tracking.Project]](t, f, "project", "list", "--limit", "1")
	lastPage := successJSON[tracking.Page[tracking.Project]](t, f, "project", "list", "--cursor", firstPage.NextCursor)
	if firstPage.NextCursor == "" || len(firstPage.Items) != 1 || len(lastPage.Items) != 1 ||
		lastPage.Items[0].ID != project.ID(second) || lastPage.NextCursor != "" {
		t.Fatalf("project pages = %#v / %#v", firstPage, lastPage)
	}

	report := "First report\n\x1b]52;test\x07"
	task := successJSON[tracking.Task](t, f, "task", "create", "--repo", tree, "--title", name,
		"--original-report", report, "--priority", "2", "--label", "QA", "--label", "Core")
	if task.ID == "" || task.ProjectID != p.ID || task.Title != name || task.Description != report ||
		task.OriginalReport != report || task.Revision != 1 || task.Priority != tracking.P2 ||
		!reflect.DeepEqual(task.Labels, []string{"QA", "Core"}) {
		t.Fatalf("task = %#v", task)
	}
	text := f.call(t, "task", "get", "--repo", tree, "--task-id", string(task.ID))
	assertSafeText(t, text.out)
	if text.code != 0 || text.errOut != "" || !strings.Contains(text.out, string(task.ID)) || !strings.Contains(text.out, "First report") {
		t.Fatalf("human task = %#v", text)
	}
	updatedTask := successJSON[tracking.Task](t, f, "task", "update", "--repo", repo, "--task-id", string(task.ID), "--revision", "1", "--description=")
	if updatedTask.Description != "" || updatedTask.Title != name || updatedTask.OriginalReport != report ||
		updatedTask.Revision != 2 || updatedTask.Priority != task.Priority || !reflect.DeepEqual(updatedTask.Labels, task.Labels) {
		t.Fatalf("patched task = %#v", updatedTask)
	}
	stale := []string{"--json", "task", "update", "--repo", tree, "--task-id", string(task.ID), "--revision", "1", "--title", "Stale"}
	jsonError(t, f.call(t, stale...), 6, "conflict")
	updatedTask = successJSON[tracking.Task](t, f, "task", "update", "--repo", tree, "--task-id", string(task.ID),
		"--revision", "2", "--title", "Revised", "--priority", "4", "--clear-labels")
	if updatedTask.Title != "Revised" || updatedTask.Priority != tracking.P4 || len(updatedTask.Labels) != 0 ||
		updatedTask.Description != "" || updatedTask.OriginalReport != report || updatedTask.Revision != 3 {
		t.Fatalf("cleared task labels = %#v", updatedTask)
	}
	jsonError(t, f.call(t, "--json", "task", "get", "--project-id", second, "--task-id", string(task.ID)), 5, "not_found")
	another := successJSON[tracking.Task](t, f, "task", "create", "--repo", repo, "--title", "Another")
	if another.Priority != tracking.P4 || another.OriginalReport != "" || another.Description != "" {
		t.Fatalf("defaults = %#v", another)
	}
	taskPage := successJSON[tracking.Page[tracking.Task]](t, f, "task", "list", "--repo", tree, "--limit", "1")
	next := successJSON[tracking.Page[tracking.Task]](t, f, "task", "list", "--repo", repo, "--limit", "1", "--cursor", taskPage.NextCursor)
	if len(taskPage.Items) != 1 || taskPage.NextCursor == "" || len(next.Items) != 1 || next.NextCursor != "" ||
		taskPage.Items[0].ID >= next.Items[0].ID {
		t.Fatalf("task pages = %#v / %#v", taskPage, next)
	}
	jsonError(t, f.call(t, "--json", "task", "list", "--project-id", second, "--cursor", taskPage.NextCursor), 4, "invalid_input")
	jsonError(t, f.call(t, "--json", "project", "list", "--cursor", taskPage.NextCursor), 4, "invalid_input")

	if got := stop(syscall.SIGTERM); got.out != "Daemon stopped\n" {
		t.Fatalf("shutdown result = %#v", got)
	}
	jsonError(t, f.call(t, "--json", "health"), 3, "unavailable")
	stop = f.startDaemon(t, "--json", "daemon")
	persisted := successJSON[tracking.Task](t, f, "task", "get", "--repo", tree, "--task-id", string(task.ID))
	if !reflect.DeepEqual(persisted, updatedTask) {
		t.Fatalf("persisted = %#v, want %#v", persisted, updatedTask)
	}
	got = stop(os.Interrupt)
	var shutdown struct{ Status string }
	if json.Unmarshal([]byte(got.out), &shutdown) != nil || shutdown.Status != "stopped" {
		t.Fatalf("JSON shutdown = %#v", got)
	}
	if after := gitSnapshot(t, repo); after != before {
		t.Fatalf("repository snapshot changed: before %q, after %q", before, after)
	}
}

func gitSnapshot(t *testing.T, repo string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", "--no-optional-locks", "status", "--porcelain=v1", "--untracked-files=all")
	cmd.Dir = repo
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("read repo status: %v, %s", err, out)
	}
	info, err := os.Stat(filepath.Join(repo, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(filepath.Join(repo, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%s\n%s\n%s", out, contents, info.ModTime())
}

func assertSafeText(t *testing.T, output string) {
	t.Helper()
	for _, bad := range []rune{'\x1b', '\x07', '\u009b', '\u202e'} {
		if strings.ContainsRune(output, bad) {
			t.Fatalf("output contains terminal control %U: %q", bad, output)
		}
	}
}
