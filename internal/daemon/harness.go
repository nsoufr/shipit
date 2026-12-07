package daemon

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"syscall"
	"time"

	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
	"golang.org/x/sys/unix"
)

const harnessPipeWait = 250 * time.Millisecond

// Runner owns subprocess execution for the same daemon that owns Resources
// and the database. It has no socket command or workflow transition authority.
type Runner struct {
	resources *Resources
	artifacts *tracking.Artifacts
}

func NewRunner(resources *Resources) (*Runner, error) {
	if resources == nil {
		return nil, tracking.ErrInvalid
	}
	artifacts, err := tracking.OpenArtifacts(resources.local, resources.dataDir)
	if err != nil {
		return nil, err
	}
	return &Runner{resources: resources, artifacts: artifacts}, nil
}

func (r *Runner) Get(owner project.ID, id tracking.RunID) (tracking.HarnessExecution, error) {
	return r.resources.local.GetHarnessExecution(owner, id)
}

// Execute runs one exact prepared attempt synchronously. The caller supplies
// the daemon's cancellation context and must let Execute finish before
// closing the store. A committed outcome is returned as data. A failed,
// interrupted or lost call never authorizes another invocation.
func (r *Runner) Execute(ctx context.Context, owner project.ID, id tracking.RunID, revision uint64, invocation harness.Invocation, proofs tracking.DependencyProofReader) (tracking.HarnessExecution, error) {
	if !owner.Valid() || !id.Valid() || revision == 0 || !invocation.Valid() {
		return tracking.HarnessExecution{}, tracking.ErrInvalid
	}
	m := r.resources
	var process *harnessProcess
	var run tracking.Run
	var grant tracking.HarnessLaunch
	var started bool
	_, err := m.operate(ctx, func() (OwnedResources, error) {
		bundle, err := m.local.GetRunResources(owner, id)
		if err != nil {
			return OwnedResources{}, err
		}
		if bundle.State != tracking.ResourcesReady {
			return OwnedResources{}, tracking.ErrConflict
		}
		return m.withWorkspace(ctx, bundle, func(ctx context.Context, w workspace) (OwnedResources, error) {
			if _, err := m.prepareWorkspace(ctx, w); err != nil {
				return w.owned, err
			}
			if err := errors.Join(w.pinned(bundle.Worktree), ctx.Err()); err != nil {
				return w.owned, err
			}
			process = newHarnessProcess(ctx, w.owned.Worktree, invocation)
			var err error
			run, grant, err = m.local.RecordHarnessLaunch(owner, id, revision, bundle.Revision, invocation.Adapter, proofs)
			if err != nil {
				return w.owned, err
			}
			started = process.cmd.Start() == nil
			return w.owned, nil
		})
	})
	if process != nil {
		defer process.cancel()
	}
	if err != nil {
		return tracking.HarnessExecution{}, err
	}
	completion := tracking.HarnessCompletion{Outcome: tracking.HarnessStartFailed}
	if started {
		completion = r.wait(run, process, invocation)
	}
	return m.local.FinishHarnessExecution(grant, completion)
}

type harnessProcess struct {
	cmd         *exec.Cmd
	cancel      context.CancelFunc
	interrupted error
	stdout      harnessCapture
	stderr      harnessCapture
}

func newHarnessProcess(parent context.Context, dir string, invocation harness.Invocation) *harnessProcess {
	ctx, cancel := context.WithTimeout(parent, invocation.Timeout)
	// #nosec G204 -- This single launch site accepts only a trusted local adapter's validated absolute executable and literal argv.
	cmd := exec.CommandContext(ctx, invocation.Executable, invocation.Args...)
	process := &harnessProcess{cmd: cmd, cancel: cancel}
	cmd.Dir = dir
	cmd.Env = append([]string{}, invocation.Env...)
	cmd.Stdout, cmd.Stderr = &process.stdout, &process.stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = harnessPipeWait
	cmd.Cancel = func() error {
		// Signal only the live direct child through its os.Process handle.
		// Descendants that outlive it keep the execution uncertain.
		err := cmd.Process.Kill()
		if err == nil {
			process.interrupted = ctx.Err()
		}
		return err
	}
	return process
}

type harnessCapture struct {
	data      []byte
	truncated bool
}

func (c *harnessCapture) Write(data []byte) (int, error) {
	n := min(harness.MaxCaptureBytes-len(c.data), len(data))
	c.data = append(c.data, data[:n]...)
	c.truncated = c.truncated || n != len(data)
	return len(data), nil
}

func (r *Runner) wait(run tracking.Run, process *harnessProcess, invocation harness.Invocation) tracking.HarnessCompletion {
	waitErr := process.cmd.Wait()
	state := process.cmd.ProcessState
	// Wait establishes the direct child's termination. During this same
	// execution, ESRCH for its original private group also establishes that
	// no same-group descendants remain. A live or unqueryable group remains
	// uncertain. Never send a signal to a numeric group after Wait.
	confirmed := state != nil && errors.Is(unix.Kill(-process.cmd.Process.Pid, 0), unix.ESRCH)
	completion := tracking.HarnessCompletion{}
	if state != nil {
		code := state.ExitCode()
		completion.ExitCode = &code
	}
	if errors.Is(waitErr, exec.ErrWaitDelay) {
		process.stdout.truncated, process.stderr.truncated = true, true
	}
	observations, result, invalid := harnessObservations(process.stdout.data, invocation.Decode)
	if process.stdout.truncated {
		result, invalid = nil, true
	}
	if result != nil {
		_, sessionSensitive := harness.Scrub([]byte(result.Continuation.SessionID), invocation.SensitiveValues)
		_, contextSensitive := harness.Scrub([]byte(result.Continuation.Context), invocation.SensitiveValues)
		if sessionSensitive || contextSensitive {
			result.Continuation = harness.Continuation{}
		}
	}
	completion.Observations, completion.Result = observations, result
	completion.Outcome = harnessOutcome(confirmed, process.interrupted, waitErr, completion, invalid)
	completion.Stdout = r.recordOutput(run, "Harness stdout", process.stdout, invocation.SensitiveValues)
	completion.Stderr = r.recordOutput(run, "Harness stderr", process.stderr, invocation.SensitiveValues)
	return completion
}

func harnessObservations(data []byte, decode func([]byte) harness.Event) ([]harness.EventKind, *harness.Result, bool) {
	var observations []harness.EventKind
	var result *harness.Result
	var invalid bool
	for len(data) != 0 {
		if len(observations) == harness.MaxObservations {
			observations = append(observations, harness.EventLimit)
			invalid = true
			break
		}
		line, rest, complete := bytes.Cut(data, []byte{'\n'})
		data = rest
		event := harness.Event{Kind: harness.EventPartial}
		switch {
		case len(line) > harness.MaxLineBytes:
			event.Kind = harness.EventOversized
		case complete:
			event = decode(line)
		}
		switch event.Kind {
		case harness.EventResult:
			if event.Result == nil || !event.Result.Valid() || result != nil {
				invalid = true
			} else {
				copy := *event.Result
				result = &copy
			}
		case harness.EventProgress, harness.EventUnknown:
		case harness.EventPartial, harness.EventOversized:
			invalid = true
		default:
			event.Kind, invalid = harness.EventMalformed, true
		}
		observations = append(observations, event.Kind)
	}
	if invalid {
		result = nil
	}
	return observations, result, invalid
}

func harnessOutcome(confirmed bool, interrupted, waitErr error, completion tracking.HarnessCompletion, invalid bool) tracking.HarnessOutcome {
	switch {
	case !confirmed:
		return tracking.HarnessUncertain
	case errors.Is(interrupted, context.DeadlineExceeded):
		return tracking.HarnessTimedOut
	case interrupted != nil:
		return tracking.HarnessCanceled
	case *completion.ExitCode != 0:
		return tracking.HarnessExitFailed
	case waitErr != nil || invalid:
		return tracking.HarnessInvalidOutput
	case completion.Result == nil:
		return tracking.HarnessMissingResult
	case completion.Result.Status == harness.ResultFailure:
		return tracking.HarnessReportedFailure
	default:
		return tracking.HarnessSucceeded
	}
}

func (r *Runner) recordOutput(run tracking.Run, title string, capture harnessCapture, sensitive []string) tracking.HarnessOutput {
	data, redacted := harness.Scrub(capture.data, sensitive)
	draft := tracking.ArtifactDraft{Title: title, Provenance: tracking.Provenance{
		Source: tracking.SourceHarness, Author: run.HarnessAdapter, Reference: string(run.ID),
	}}
	artifact, err := r.artifacts.CreateArtifact(run.ProjectID, run.TaskID, draft, bytes.NewReader(data))
	output := tracking.HarnessOutput{Truncated: capture.truncated, Redacted: redacted, Unavailable: err != nil}
	if err == nil {
		output.Artifact = &artifact
	}
	return output
}
