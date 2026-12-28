package daemon

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const harnessPipeWait = 250 * time.Millisecond

// Runner owns subprocess execution for the same daemon that owns Resources
// and the database. It has no socket command or workflow transition authority.
type Runner struct {
	resources *Resources
	artifacts *tracking.Artifacts
	// Only the autopilot scan loop uses this map.
	autopilotFaults map[project.ID]bool
	// keptLogged are the runs whose kept workspace this daemon logged.
	keptLogged sync.Map
}

func NewRunner(resources *Resources) (*Runner, error) {
	if resources == nil {
		return nil, tracking.ErrInvalid
	}
	artifacts, err := tracking.OpenArtifacts(resources.local, resources.dataDir)
	if err != nil {
		return nil, err
	}
	return &Runner{resources: resources, artifacts: artifacts, autopilotFaults: make(map[project.ID]bool)}, nil
}

func (r *Runner) Get(owner project.ID, id tracking.RunID) (tracking.HarnessExecution, error) {
	return r.resources.local.GetHarnessExecution(owner, id)
}

// Execute runs one exact prepared attempt synchronously. The caller supplies
// the daemon's cancellation context and must let Execute finish before
// closing the store. A committed outcome is returned as data. A failed,
// interrupted or lost call never authorizes another invocation.
func (r *Runner) Execute(ctx context.Context, owner project.ID, id tracking.RunID, revision uint64, invocation harness.Invocation, proofs tracking.DependencyProofReader) (tracking.HarnessExecution, error) {
	return r.execute(ctx, owner, id, revision, invocation, proofs, nil)
}

func (r *Runner) execute(ctx context.Context, owner project.ID, id tracking.RunID, revision uint64,
	invocation harness.Invocation, proofs tracking.DependencyProofReader, before func(context.Context) error) (tracking.HarnessExecution, error) {
	if !owner.Valid() || !id.Valid() || revision == 0 || !invocation.Valid() {
		return tracking.HarnessExecution{}, tracking.ErrInvalid
	}
	m := r.resources
	var process *harnessProcess
	var pipes harnessPipes
	defer pipes.close()
	var run tracking.Run
	var bundle tracking.RunResources
	var grant tracking.HarnessLaunch
	var started bool
	_, err := m.operate(ctx, func() (OwnedResources, error) {
		var err error
		bundle, err = m.local.GetRunResources(owner, id)
		if err != nil {
			return OwnedResources{}, err
		}
		if bundle.State != tracking.ResourcesReady {
			return OwnedResources{}, tracking.ErrConflict
		}
		launch := func(ctx context.Context, owned OwnedResources, workspaceErr error) (OwnedResources, error) {
			if workspaceErr == nil && before != nil {
				workspaceErr = before(ctx)
			}
			if err := errors.Join(workspaceErr, pipes.open(), ctx.Err()); err != nil {
				return owned, err
			}
			process = newHarnessProcess(ctx, owned.Worktree, invocation, &pipes)
			var err error
			run, grant, err = m.local.RecordHarnessLaunch(owner, id, revision, bundle.Revision, invocation.Adapter, proofs)
			if err != nil {
				return owned, err
			}
			started = process.start()
			return owned, nil
		}
		if bundle.Main != "" {
			owned := describeResources(bundle)
			_, err := verifyAutopilotMain(ctx, bundle)
			return launch(ctx, owned, err)
		}
		return m.withWorkspace(ctx, bundle, func(ctx context.Context, w workspace) (OwnedResources, error) {
			if _, err := m.prepareWorkspace(ctx, w); err != nil {
				return w.owned, err
			}
			return launch(ctx, w.owned, w.pinned(bundle.Worktree))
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
		if run.Skill != "" && run.TaskID != "" && completion.Outcome != tracking.HarnessUncertain &&
			completion.Result != nil && harness.NativeSessionID(completion.Result.Continuation.SessionID) != "" {
			verify, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			err := m.verifyContinuationWorkspace(verify, bundle)
			cancel()
			completion.NativeWorkspaceUnavailable = err != nil
		}
	}
	return m.local.FinishHarnessExecution(grant, completion)
}

type harnessProcess struct {
	cmd         *exec.Cmd
	cancel      context.CancelFunc
	interrupted error
	pipes       *harnessPipes
}

func newHarnessProcess(parent context.Context, dir string, invocation harness.Invocation, pipes *harnessPipes) *harnessProcess {
	ctx, cancel := context.WithTimeout(parent, invocation.Timeout)
	cmd := invocation.Command(ctx)
	process := &harnessProcess{cmd: cmd, cancel: cancel, pipes: pipes}
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = pipes.stdout.writer, pipes.stderr.writer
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

func (p *harnessProcess) start() bool {
	err := p.cmd.Start()
	// Only inherited writers should be able to keep a stream open after Start.
	_ = p.pipes.stdout.writer.Close()
	_ = p.pipes.stderr.writer.Close()
	return err == nil
}

func (p *harnessProcess) wait() (harnessCapture, harnessCapture, error) {
	stdout := captureHarnessOutput(p.pipes.stdout.reader)
	stderr := captureHarnessOutput(p.pipes.stderr.reader)
	err := p.cmd.Wait()
	// A retained writer can outlive the direct child. Give both readers the
	// same budget to reach EOF, then unblock any reads still in progress.
	drain := time.AfterFunc(harnessPipeWait, func() {
		_ = p.pipes.stdout.reader.Close()
		_ = p.pipes.stderr.reader.Close()
	})
	defer drain.Stop()
	return <-stdout, <-stderr, err
}

type harnessPipe struct {
	reader, writer *os.File
}

type harnessPipes struct {
	stdout, stderr harnessPipe
}

func (p *harnessPipes) open() error {
	for _, pipe := range []*harnessPipe{&p.stdout, &p.stderr} {
		reader, writer, err := os.Pipe()
		if err != nil {
			return err
		}
		pipe.reader, pipe.writer = reader, writer
	}
	return nil
}

func (p *harnessPipes) close() {
	// Start and drain may already have closed either end.
	for _, pipe := range []*harnessPipe{&p.stdout, &p.stderr} {
		if pipe.reader != nil {
			_ = pipe.reader.Close()
			_ = pipe.writer.Close()
		}
	}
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

func captureHarnessOutput(reader *os.File) <-chan harnessCapture {
	done := make(chan harnessCapture, 1)
	go func() {
		var capture harnessCapture
		// io.Copy succeeds at EOF. A forced close or other read error leaves
		// this stream incomplete, independently of the child's exit status.
		_, err := io.Copy(&capture, reader)
		capture.truncated = capture.truncated || err != nil
		done <- capture
	}()
	return done
}

func (r *Runner) wait(run tracking.Run, process *harnessProcess, invocation harness.Invocation) tracking.HarnessCompletion {
	stdout, stderr, waitErr := process.wait()
	completion := harnessCompletion(process, invocation, stdout, waitErr)
	completion.Stdout = r.recordOutput(run, "Harness stdout", stdout, invocation.SensitiveValues)
	completion.Stderr = r.recordOutput(run, "Harness stderr", stderr, invocation.SensitiveValues)
	return completion
}

// harnessCompletion normalizes one exact native execution without retaining its
// raw output. Task callers may separately publish their own output artifacts.
func harnessCompletion(process *harnessProcess, invocation harness.Invocation, stdout harnessCapture, waitErr error) tracking.HarnessCompletion {
	state := process.cmd.ProcessState
	// Wait establishes the direct child's termination. During this same
	// execution, ESRCH for its original private group, probed until a short
	// bound while descendants finish exiting, also establishes that
	// no same-group descendants remain. A live or unqueryable group remains
	// uncertain. Never send a signal to a numeric group after Wait.
	confirmed := state != nil && defaultGroupWait.gone(process.cmd.Process.Pid)
	completion := tracking.HarnessCompletion{}
	if state != nil {
		code := state.ExitCode()
		completion.ExitCode = &code
	}
	observations, result, invalid := harnessObservations(stdout.data, invocation)
	if stdout.truncated {
		result, invalid = nil, true
	}
	if !invalid && invocation.Finalize != nil {
		final, complete := invocation.Finalize()
		switch {
		case !complete || result != nil || final != nil && !final.Valid():
			result, invalid = nil, true
		case final != nil && len(observations) == harness.MaxObservations:
			observations = append(observations, harness.EventLimit)
			invalid = true
		case final != nil:
			copy := *final
			result = &copy
			observations = append(observations, harness.EventResult)
		}
	}
	if result != nil {
		for _, value := range invocation.SensitiveValues {
			if strings.Contains(result.Continuation.SessionID, value) || strings.Contains(result.Continuation.Context, value) {
				result.Continuation = harness.Continuation{}
				break
			}
		}
	}
	completion.Observations, completion.Result = observations, result
	completion.Outcome = harnessOutcome(confirmed, process.interrupted, waitErr, completion, invalid)
	return completion
}

func harnessObservations(data []byte, invocation harness.Invocation) ([]harness.EventKind, *harness.Result, bool) {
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
			event = decodeOversized(line, complete, invocation)
		case complete:
			event = invocation.Decode(line)
		}
		switch event.Kind {
		case harness.EventResult:
			if event.Result == nil || !event.Result.Valid() || result != nil {
				invalid = true
			} else {
				copy := *event.Result
				result = &copy
			}
		case harness.EventProgress, harness.EventUnknown, harness.EventOversizedProgress:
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

// decodeOversized admits a complete record above the ordinary line bound only
// when the adapter classifies its bounded prefix as non-result progress and it
// stays within the absolute ceiling. The adapter's decoder then validates the
// whole record, so lifecycle state such as pending items stays balanced.
// Anything else, including a record the decoder reports as a result, remains
// oversized and invalidates the stream. The capture already holds the record,
// so this adds no unbounded buffering.
func decodeOversized(line []byte, complete bool, invocation harness.Invocation) harness.Event {
	if !complete || len(line) > harness.MaxProgressLineBytes || invocation.OversizedProgress == nil ||
		!invocation.OversizedProgress(line[:harness.MaxClassifyPrefixBytes]) {
		return harness.Event{Kind: harness.EventOversized}
	}
	switch event := invocation.Decode(line); event.Kind {
	case harness.EventProgress:
		return harness.Event{Kind: harness.EventOversizedProgress}
	case harness.EventMalformed:
		return event
	default:
		return harness.Event{Kind: harness.EventOversized}
	}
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
