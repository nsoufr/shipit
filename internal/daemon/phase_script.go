package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
	"golang.org/x/sys/unix"
)

const (
	PhaseScriptHelper = "__phase-script"
	scriptLogLimit    = 64 << 10
	maxScriptBackoff  = time.Minute
)

type phaseScriptKey struct {
	project project.ID
	phase   string
}

type phaseScript struct {
	key     phaseScriptKey
	dir     string
	source  string
	content []byte
}

type scriptGeneration struct {
	digest   [32]byte
	revision uint64
	control  uint64
	path     string
	worktree string
	source   string
}

type scriptAttempt struct {
	generation scriptGeneration
	cancel     context.CancelFunc
	done       <-chan struct{}
	started    time.Time
}

type scriptState struct {
	attempt *scriptAttempt
	delay   time.Duration
	next    time.Time
}

func (w autopilotWorker) loopScripts(ctx context.Context, host scriptHost, restarts <-chan scriptRestartRequest) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var processes sync.WaitGroup
	defer processes.Wait()
	states := make(map[phaseScriptKey]scriptState)
	var desired map[phaseScriptKey]desiredScript
	start := func(key phaseScriptKey, spec desiredScript, now time.Time) {
		child, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		state := states[key]
		state.attempt = &scriptAttempt{spec.generation, cancel, done, now}
		states[key] = state
		processes.Go(func() {
			defer close(done)
			defer cancel()
			_ = w.runScript(child, spec.phaseScript, host)
			if child.Err() == nil {
				log.Printf("shipit: phase script exited for project %s phase %s", key.project, key.phase)
			}
		})
	}
	for ctx.Err() == nil {
		desired = w.desiredScripts(ctx, desired)
		now := time.Now()
		reconcileScripts(now, states, desired)
		for key, spec := range desired {
			state := states[key]
			if state.attempt != nil || now.Before(state.next) {
				continue
			}
			start(key, spec, now)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case req := <-restarts:
			// Restart against the current desired state, not the last tick.
			desired = w.desiredScripts(ctx, desired)
			reconcileScripts(time.Now(), states, desired)
			stopped, err := restartScript(ctx, req.key, states, desired)
			if err == nil {
				start(req.key, desired[req.key], time.Now())
			}
			req.reply <- scriptRestartResult{stopped, err}
		}
	}
}

func reconcileScripts(now time.Time, states map[phaseScriptKey]scriptState, desired map[phaseScriptKey]desiredScript) {
	for key, state := range states {
		spec, wanted := desired[key]
		if state.attempt == nil {
			if !wanted {
				delete(states, key)
			}
			continue
		}
		stale := !wanted || state.attempt.generation != spec.generation
		if stale {
			state.attempt.cancel()
		}
		select {
		case <-state.attempt.done:
			switch {
			case !wanted:
				delete(states, key)
			case stale:
				states[key] = scriptState{}
			default:
				if now.Sub(state.attempt.started) >= maxScriptBackoff {
					state.delay = 0
				}
				state.delay = min(maxScriptBackoff, max(time.Second, 2*state.delay))
				state.next = now.Add(state.delay)
				state.attempt = nil
				states[key] = state
			}
		default:
		}
	}
}

type desiredScript struct {
	phaseScript
	generation scriptGeneration
}

func (w autopilotWorker) desiredScripts(ctx context.Context, prior ...map[phaseScriptKey]desiredScript) map[phaseScriptKey]desiredScript {
	local := w.runner.resources.local
	var previous map[phaseScriptKey]desiredScript
	if len(prior) != 0 {
		previous = prior[0]
	}
	result := make(map[phaseScriptKey]desiredScript)
	settings, err := config.Load(w.cfg.ConfigFile)
	if err != nil {
		return previous
	}
	keepProject := func(owner project.ID) {
		for key, spec := range previous {
			if key.project == owner {
				result[key] = spec
			}
		}
	}
	for page := (tracking.PageRequest{}); ctx.Err() == nil; {
		projects, err := local.ListProjects(page)
		if err != nil {
			return previous
		}
		for _, p := range projects.Items {
			control, err := local.GetProjectExecution(p.ID)
			if err != nil {
				keepProject(p.ID)
				continue
			}
			if control.State != tracking.ExecutionEnabled {
				continue
			}
			name, definition := settings.Flow(p.ID)
			current, err := local.CurrentFlow(tracking.FlowView{ProjectID: p.ID, Name: name, Definition: definition})
			if err != nil {
				keepProject(p.ID)
				continue
			}
			declaresWorker := func(phase flow.Phase) bool {
				return phase.Autopilot != nil && phase.Autopilot.Script != ""
			}
			if !slices.ContainsFunc(current.Definition.Phases, declaresWorker) &&
				!slices.ContainsFunc(definition.Phases, declaresWorker) {
				continue
			}
			view, err := resolveFlow(ctx, local, w.cfg.ConfigFile, p.ID, "")
			if err != nil || view.ObservationUnavailable {
				keepProject(p.ID)
				continue
			}
			for _, phase := range view.Definition.Phases {
				if phase.Autopilot == nil || phase.Autopilot.Script == "" || !view.PhaseTrusted(phase.Name) ||
					!view.Autopilots[phase.Name].Enabled {
					continue
				}
				key := phaseScriptKey{p.ID, phase.Name}
				spec, err := w.readScript(ctx, key, view, phase)
				if err == nil {
					spec.generation.control = control.Revision
					result[key] = spec
				} else if spec, found := previous[key]; found {
					result[key] = spec
				}
			}
		}
		if projects.NextCursor == "" {
			break
		}
		page.Cursor = projects.NextCursor
	}
	return result
}

func (w autopilotWorker) readScript(ctx context.Context, key phaseScriptKey, view tracking.FlowView, phase flow.Phase) (desiredScript, error) {
	repo, err := w.runner.resources.local.GetProjectRepository(key.project)
	if err != nil {
		return desiredScript{}, err
	}
	tree, err := project.MainWorktree(ctx, project.Identity{ID: key.project, CommonDir: repo.CommonDir})
	if err != nil {
		return desiredScript{}, err
	}
	source, content, err := w.readPhaseExecutable(view, phase.Autopilot.Script)
	if err != nil {
		return desiredScript{}, err
	}
	return desiredScript{
		phaseScript{key, tree.Root, source, content},
		scriptGeneration{digest: sha256.Sum256(content), revision: view.Autopilots[key.phase].Revision,
			path: phase.Autopilot.Script, worktree: tree.Root, source: source},
	}, nil
}

func (w autopilotWorker) readPhaseExecutable(view tracking.FlowView, path string) (string, []byte, error) {
	source := filepath.Dir(w.cfg.ConfigFile)
	var expected string
	if view.Source == "repository" {
		if view.AcceptedRepository == nil {
			return "", nil, tracking.ErrConflict
		}
		source = view.RepositoryRoot
		expected = view.AcceptedRepository.Files[strings.TrimPrefix(path, "./")]
		if !flow.ValidDigest(expected) {
			return "", nil, tracking.ErrConflict
		}
	}
	content, err := flow.ReadScript(source, path, expected)
	return source, content, err
}

type scriptHost struct {
	openRoot   func(string) (*os.Root, error)
	executable func() (string, error)
	pipe       func() (*os.File, *os.File, error)
	snapshot   func(*os.File, []byte) error
}

var localScriptHost = scriptHost{os.OpenRoot, os.Executable, os.Pipe, writePhaseSnapshot}

// A private inherited lock keeps a successor daemon from opening the same
// script's files or starting another copy while the old helper shuts down.
func (w autopilotWorker) runScript(ctx context.Context, spec phaseScript, host scriptHost) error {
	dir := filepath.Join(w.runner.resources.dataDir, "phase-scripts", string(spec.key.project), spec.key.phase)
	return w.runPhaseProcess(ctx, spec, host, dir, "", nil, nil)
}

func (w autopilotWorker) runPhaseProcess(ctx context.Context, spec phaseScript, host scriptHost, dir string, task tracking.TaskID, args []string, capture io.Writer) error {
	if err := ownedDirectory(dir, true, true); err != nil {
		return err
	}
	root, err := host.openRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	lock, err := root.OpenFile("lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return err
	}
	snapshot, err := root.OpenFile("script", os.O_CREATE|os.O_TRUNC|os.O_WRONLY|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer root.Remove("script")
	writeErr := host.snapshot(snapshot, spec.content)
	if err := errors.Join(writeErr, snapshot.Close()); err != nil {
		return err
	}
	// Launch from the exact bytes read under the flow fence. The working
	// directory remains the verified main worktree.
	binary, err := host.executable()
	if err != nil {
		return err
	}
	reader, writer, err := host.pipe()
	if err != nil {
		return err
	}
	defer reader.Close()
	defer writer.Close()
	result, receipt, err := host.pipe()
	if err != nil {
		return err
	}
	defer result.Close()
	defer receipt.Close()
	output, err := root.OpenFile("latest.log", os.O_CREATE|os.O_TRUNC|os.O_WRONLY|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer output.Close()
	// #nosec G204 -- Re-exec the daemon binary with a fixed helper, private snapshot and separate argument operands.
	cmd := exec.Command(binary, append([]string{PhaseScriptHelper, filepath.Join(dir, "script")}, args...)...)
	cmd.Dir = spec.dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.ExtraFiles = []*os.File{reader, lock, receipt}
	cmd.Env = phaseScriptEnv(os.Environ(), w.cfg, w.runner.resources.dataDir, binary, spec)
	role := flowScript
	if task != "" {
		role = flowWatcher
	}
	credential, revoke := w.runner.resources.flowCredentials.issue(flowGrant{role: role, owner: spec.key.project, phase: spec.key.phase, task: task})
	defer revoke()
	cmd.Env = append(cmd.Env, FlowLeaseEnv+"="+credential)
	if task != "" {
		cmd.Env = append(cmd.Env, "SHIPIT_TASK_ID="+string(task))
	}
	var sink io.Writer = output
	if capture != nil {
		sink = io.MultiWriter(output, capture)
	}
	bounded := &scriptLog{sink, scriptLogLimit}
	cmd.Stdout, cmd.Stderr = bounded, bounded
	cmd.WaitDelay = harnessPipeWait
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = receipt.Close()
	stop := context.AfterFunc(ctx, func() { _ = writer.Close() })
	defer stop()
	waitErr := cmd.Wait()
	var status [1]byte
	// The helper kills its own process group even after a successful script.
	// Only its private close-on-exec receipt proves a successful child exit.
	if _, err := io.ReadFull(result, status[:]); err != nil {
		return errors.Join(waitErr, err)
	}
	return nil
}

func writePhaseSnapshot(file *os.File, content []byte) error {
	_, err := io.Copy(file, bytes.NewReader(content))
	return errors.Join(err, file.Chmod(0700))
}

func phaseScriptEnv(environ []string, cfg Config, data, binary string, spec phaseScript) []string {
	env := make([]string, 0, len(environ)+7)
	for _, entry := range environ {
		if !strings.HasPrefix(entry, "SHIPIT_") {
			env = append(env, entry)
		}
	}
	return append(env, "SHIPIT_PROJECT_ID="+string(spec.key.project), "SHIPIT_PHASE="+spec.key.phase,
		"SHIPIT_FLOW_DIR="+spec.source, "SHIPIT_CONFIG_DIR="+filepath.Dir(cfg.ConfigFile), "SHIPIT_DATA_DIR="+data,
		"SHIPIT_RUNTIME_DIR="+cfg.RuntimeDir, "SHIPIT_BIN="+binary)
}

type scriptLog struct {
	dst  io.Writer
	left int
}

func (l *scriptLog) Write(p []byte) (int, error) {
	n := min(l.left, len(p))
	written, err := l.dst.Write(p[:n])
	l.left -= written
	return len(p), err
}

// RunPhaseScriptHelper is entered only by the real CLI subprocess. The
// control pipe closes on either requested stop or daemon death. The helper
// keeps the group ID live while signaling its own group, including children.
func RunPhaseScriptHelper(path string, args ...string) int {
	var controlStat, receiptStat unix.Stat_t
	if unix.Fstat(3, &controlStat) != nil || controlStat.Mode&unix.S_IFMT != unix.S_IFIFO ||
		unix.Fstat(5, &receiptStat) != nil || receiptStat.Mode&unix.S_IFMT != unix.S_IFIFO {
		return 2
	}
	control := os.NewFile(3, "phase-script-control")
	defer control.Close()
	unix.CloseOnExec(3)
	unix.CloseOnExec(4)
	receipt := os.NewFile(5, "phase-script-result")
	defer receipt.Close()
	unix.CloseOnExec(5)
	group := unix.Getpid()
	if !filepath.IsAbs(path) || unix.Getpgrp() != group {
		return 2
	}
	return superviseScript(path, args, control, receipt, group, stopScriptGroup)
}

func superviseScript(path string, args []string, control io.Reader, result io.Writer, group int, stop func(int)) int {
	// #nosec G204 -- Execute a private verified snapshot and pass each configured argument as a separate operand.
	cmd := exec.Command(path, args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "phase script did not start: %v\n", err)
		return 1
	}
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()
	stopping := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, control)
		close(stopping)
	}()
	select {
	case err := <-done:
		if err == nil {
			_, _ = result.Write([]byte{1})
		}
	case <-stopping:
	}
	stop(group)
	return 1
}

func stopScriptGroup(group int) {
	// The private group includes the helper, so it cannot be recycled
	// before the signal. Never signal a PID remembered from a prior daemon.
	_ = unix.Kill(-group, unix.SIGKILL)
}
