package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
	"golang.org/x/sys/unix"
)

func TestPhaseScriptBackoffAndCancellation(t *testing.T) {
	key := phaseScriptKey{phase: "intake"}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	spec := desiredScript{generation: scriptGeneration{revision: 1}}
	desired := map[phaseScriptKey]desiredScript{key: spec}
	states := make(map[phaseScriptKey]scriptState)
	for _, seconds := range []int{1, 2, 4, 8, 16, 32, 60, 60} {
		state := states[key]
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		state.attempt = &scriptAttempt{spec.generation, cancel, done, now}
		states[key] = state
		reconcileScripts(now, states, desired)
		if ctx.Err() != nil || states[key].attempt == nil {
			t.Fatal("healthy generation stopped")
		}
		close(done)
		reconcileScripts(now, states, desired)
		cancel()
		wait := time.Duration(seconds) * time.Second
		if state := states[key]; state.attempt != nil || state.delay != wait || !state.next.Equal(now.Add(wait)) {
			t.Fatalf("backoff at %d seconds: %+v", seconds, state)
		}
		now = now.Add(wait)
	}
	done := make(chan struct{})
	close(done)
	state := states[key]
	state.attempt = &scriptAttempt{spec.generation, func() {}, done, now.Add(-time.Minute)}
	states[key] = state
	reconcileScripts(now, states, desired)
	if states[key].delay != time.Second {
		t.Fatalf("stable script retained crash backoff: %+v", states[key])
	}
	reconcileScripts(now, states, nil)
	if len(states) != 0 {
		t.Fatal("off phase retained backoff")
	}

	for _, replacement := range []map[phaseScriptKey]desiredScript{nil, {key: {generation: scriptGeneration{revision: 2}}}} {
		ctx, cancel := context.WithCancel(t.Context())
		stopping := make(chan struct{})
		states[key] = scriptState{attempt: &scriptAttempt{spec.generation, cancel, stopping, now}}
		reconcileScripts(now, states, replacement)
		if ctx.Err() == nil || states[key].attempt == nil {
			t.Fatal("reconciliation did not stop and retain ownership of the old script")
		}
		close(stopping)
		reconcileScripts(now, states, replacement)
		if states[key].attempt != nil || len(states) != len(replacement) || !states[key].next.IsZero() {
			t.Fatalf("old generation interfered after stopping: %+v", states[key])
		}
	}
}

func TestPhaseScriptLogBound(t *testing.T) {
	var dst bytes.Buffer
	log := scriptLog{&dst, 3}
	for _, output := range []string{"AB", "CD", "EF"} {
		written, err := log.Write([]byte(output))
		if written != len(output) || err != nil {
			t.Fatalf("script log write: %d, %v", written, err)
		}
	}
	if dst.String() != "ABC" {
		t.Fatalf("script log: %q", dst.String())
	}
}

func TestPhaseScriptPreparationFailsClosed(t *testing.T) {
	fault := errors.New("synthetic script storage fault")
	for _, name := range []string{"data-directory", "open-root", "lock", "owned", "snapshot", "snapshot-write", "binary", "pipe", "receipt-pipe", "log", "canceled", "start"} {
		t.Run(name, func(t *testing.T) {
			data := t.TempDir()
			root := filepath.Join(data, "phase-scripts")
			spec := phaseScript{key: phaseScriptKey{phase: "intake"}, dir: data, source: data,
				content: []byte("#!/bin/sh\nexit 1\n")}
			dir := filepath.Join(root, "intake")
			resourceOK(t, os.MkdirAll(dir, 0700))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			host := localScriptHost
			switch name {
			case "data-directory":
				resourceOK(t, os.Remove(dir))
				resourceOK(t, os.WriteFile(dir, nil, 0600))
			case "open-root":
				host.openRoot = func(string) (*os.Root, error) { return nil, fault }
			case "lock", "snapshot", "log":
				filename := map[string]string{"lock": "lock", "snapshot": "script", "log": "latest.log"}[name]
				resourceOK(t, os.Symlink(filepath.Join(data, "unowned-target"), filepath.Join(dir, filename)))
			case "owned":
				lock, err := os.Create(filepath.Join(dir, "lock"))
				resourceOK(t, err)
				t.Cleanup(func() { resourceOK(t, lock.Close()) })
				resourceOK(t, unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB))
			case "snapshot-write":
				host.snapshot = func(*os.File, []byte) error { return fault }
			case "binary":
				host.executable = func() (string, error) { return "", fault }
			case "pipe":
				host.pipe = func() (*os.File, *os.File, error) { return nil, nil, fault }
			case "receipt-pipe":
				calls := 0
				host.pipe = func() (*os.File, *os.File, error) {
					calls++
					if calls == 2 {
						return nil, nil, fault
					}
					return os.Pipe()
				}
			case "canceled":
				cancel()
			case "start":
				host.executable = func() (string, error) { return filepath.Join(data, "missing-helper"), nil }
			}
			w := autopilotWorker{runner: &Runner{resources: &Resources{dataDir: data}}}
			if err := w.runScript(ctx, spec, host); err == nil {
				t.Fatal("unexpected launch after setup failure")
			}
			if _, err := os.Stat(filepath.Join(data, "unowned-target")); !os.IsNotExist(err) {
				t.Fatalf("launch followed symlink: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(dir, "script")); name != "snapshot" && !os.IsNotExist(err) && !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("prepared snapshot survived a failed attempt: %v", err)
			}
		})
	}
}

func TestPhaseScriptHelperStopsOwnedGroup(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	resourceOK(t, cmd.Start())
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	stopScriptGroup(cmd.Process.Pid)
	var stopped *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &stopped) || stopped.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("stop did not terminate the owned group: %v", err)
	}
	stops := 0
	var result bytes.Buffer
	stop := func(int) { stops++ }
	stderrReader, stderrWriter, err := os.Pipe()
	resourceOK(t, err)
	stderr := os.Stderr
	os.Stderr = stderrWriter
	missing := filepath.Join(t.TempDir(), "missing")
	code := superviseScript(missing, nil, strings.NewReader(""), &result, 1, stop)
	os.Stderr = stderr
	resourceOK(t, stderrWriter.Close())
	reported, err := io.ReadAll(stderrReader)
	resourceOK(t, err)
	resourceOK(t, stderrReader.Close())
	if code != 1 || stops != 0 {
		t.Fatalf("failed exec reported active process: %d, stops %d", code, stops)
	}
	if !strings.Contains(string(reported), missing) || !strings.Contains(string(reported), syscall.ENOENT.Error()) {
		t.Fatalf("a script that cannot start left no diagnosis: %q", reported)
	}
	reader, writer, err := os.Pipe()
	resourceOK(t, err)
	defer reader.Close()
	defer writer.Close()
	if code := superviseScript("/bin/true", nil, reader, &result, 1, stop); code != 1 || stops != 1 || result.String() != "\x01" {
		t.Fatalf("unexpected exit did not trigger group cleanup: %d, stops %d", code, stops)
	}
	if code := superviseScript("/bin/sleep", []string{"1"}, strings.NewReader(""), &result, 1, stop); code != 1 || stops != 2 {
		t.Fatalf("closed daemon pipe did not trigger cleanup: %d, stops %d", code, stops)
	}
	if code := superviseScript("/bin/false", nil, reader, &result, 1, stop); code != 1 || stops != 3 || result.String() != "\x01" {
		t.Fatalf("nonzero exit published success: %d, stops %d, result %q", code, stops, result.String())
	}
}

func TestPhaseScriptDiscoveryAndRetry(t *testing.T) {
	f := newResourceFixture(t)
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	w := autopilotWorker{Config{ConfigFile: cfg}, &Runner{resources: f.resources}}
	key := phaseScriptKey{f.owner, "intake"}
	phase := flow.Phase{Name: key.phase, Autopilot: &flow.Autopilot{Script: "discover"}}
	if _, err := w.readScript(t.Context(), key, tracking.FlowView{}, phase); !errors.Is(err, tracking.ErrNotFound) {
		t.Fatalf("script without a registered checkout: %v", err)
	}
	tree, err := project.DiscoverWorktree(t.Context(), f.repo)
	resourceOK(t, err)
	_, err = f.local.EnsureProjectRepository(tree.Identity)
	resourceOK(t, err)

	if _, err := w.readScript(t.Context(), key, tracking.FlowView{}, phase); err == nil {
		t.Fatal("accepted missing script")
	}
	for _, manifest := range []*flow.Manifest{nil, {}} {
		if _, err := w.readScript(t.Context(), key, tracking.FlowView{Source: "repository", Repository: manifest}, phase); !errors.Is(err, tracking.ErrConflict) {
			t.Fatalf("script without accepted digest: %v", err)
		}
	}
	if _, err := w.readScript(t.Context(), key, tracking.FlowView{Source: "repository", AcceptedRepository: &flow.Manifest{}}, phase); !errors.Is(err, tracking.ErrConflict) {
		t.Fatalf("script without exact accepted bytes: %v", err)
	}
	moved := f.repo + "-moved"
	resourceOK(t, os.Rename(f.repo, moved))
	if _, err := w.readScript(t.Context(), key, tracking.FlowView{}, phase); err == nil {
		t.Fatal("accepted missing main worktree")
	}
	resourceOK(t, os.Rename(moved, f.repo))

	resourceOK(t, os.WriteFile(cfg, []byte("invalid"), 0600))
	if desired := w.desiredScripts(t.Context()); len(desired) != 0 {
		t.Fatalf("invalid configuration desired scripts: %v", desired)
	}
	resourceOK(t, os.WriteFile(cfg, []byte(fmt.Sprintf(`{"version":1,"flows":{"fixture":{"phases":[{"name":"intake","skills":{"inspect":"SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","script":"discover","default":"on"}},{"name":"done"}],"done":"done"}},"projects":{%q:{"flow":"fixture"}}}`, f.owner)), 0600))
	resourceOK(t, os.WriteFile(filepath.Join(dir, "discover"), []byte("#!/bin/sh\nexit 1\n"), 0600))
	resourceOK(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("synthetic"), 0600))
	for i := range tracking.MaxPageSize + 1 {
		_, err := f.local.CreateProject(project.ID(fmt.Sprintf("%064x", i)), tracking.ProjectDraft{Name: "Paused fixture"})
		resourceOK(t, err)
	}

	for _, entry := range []struct{ space, key string }{
		{"project.flow.acceptance", string(f.owner)},
		{"execution.autopilot", string(f.owner) + "/intake"},
	} {
		write := func(remove bool) {
			t.Helper()
			change := store.Change{Namespace: entry.space, Key: entry.key, Delete: remove}
			if !remove {
				change.Value = []byte("broken")
			}
			resourceOK(t, f.db.Write([]store.Change{change}, []store.NewEvent{{Namespace: "fixture"}}))
		}
		write(false)
		if desired := w.desiredScripts(t.Context()); len(desired) != 0 {
			t.Fatalf("malformed %s kept active script: %v", entry.space, desired)
		}
		write(true)
	}
	if desired := w.desiredScripts(t.Context()); len(desired) != 1 || desired[key].dir != f.repo {
		t.Fatalf("registered active script missing: %v", desired)
	}

	started := make(chan struct{}, 2)
	ctx, cancel := context.WithCancel(t.Context())
	host := localScriptHost
	host.executable = func() (string, error) {
		started <- struct{}{}
		return "/bin/false", nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.loopScripts(ctx, host, nil)
	}()
	defer func() { cancel(); <-done }()
	timeout := time.After(8 * time.Second)
	for range 2 {
		select {
		case <-started:
		case <-timeout:
			t.Fatal("supervisor did not retry crashed process")
		}
	}

	change := store.Change{Namespace: "tracking.projects", Key: string(f.owner), Value: []byte("broken")}
	resourceOK(t, f.db.Write([]store.Change{change}, []store.NewEvent{{Namespace: "fixture"}}))
	if desired := w.desiredScripts(t.Context()); len(desired) != 0 {
		t.Fatalf("unreadable project did not fence its script: %v", desired)
	}
}
