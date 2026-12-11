package daemon

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
	"golang.org/x/sys/unix"
)

func TestHarnessProcessSmoke(t *testing.T) {
	t.Setenv("SHIPIT_TEST_UNINHERITED", "host fixture")
	f := newResourceFixture(t)
	run := f.run(t, "synthetic harness execution")
	bundle, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, []string{"db:harness"})
	resourceOK(t, err)
	before, err := f.local.GetTask(f.owner, run.TaskID)
	resourceOK(t, err)
	runner, err := NewRunner(f.resources)
	resourceOK(t, err)
	counter := filepath.Join(t.TempDir(), "process invocations")
	invocation := harnessFixtureInvocation(t, "success", counter, bundle.Worktree, "literal ; $(unexecuted)")
	got, err := runner.Execute(t.Context(), f.owner, run.ID, run.Revision, invocation, nil)
	resourceOK(t, err)
	if got.RunID != run.ID || got.ClaimID != run.ClaimID || got.TaskID != run.TaskID || got.ProjectID != f.owner ||
		got.Completion == nil || got.Completion.Outcome != tracking.HarnessSucceeded ||
		got.Completion.Result == nil || got.Completion.Result.Continuation.SessionID != "fixture/session" {
		t.Fatalf("unexpected durable execution: %+v (%+v)", got, got.Completion)
	}
	_, err = runner.Execute(t.Context(), f.owner, run.ID, run.Revision, invocation, nil)
	resourceError(t, err, tracking.ErrConflict)
	_, err = runner.Execute(t.Context(), f.owner, run.ID, run.Revision+1, invocation, nil)
	resourceError(t, err, tracking.ErrConflict)
	calls, err := os.ReadFile(counter)
	resourceOK(t, err)
	if string(calls) != "launch\n" {
		t.Fatalf("expected exactly one process invocation, got %q", calls)
	}

	f.reopen(t)
	resourceOK(t, f.local.RecoverInterruptedExecutions(t.Context()))
	_, err = f.local.GetRecoveryReceipt(f.owner, run.ClaimID)
	resourceError(t, err, tracking.ErrNotFound)
	runner, err = NewRunner(f.resources)
	resourceOK(t, err)
	stored, err := runner.Get(f.owner, run.ID)
	resourceOK(t, err)
	if !reflect.DeepEqual(stored, got) {
		t.Fatalf("durable execution changed after reopen: %+v, want %+v", stored, got)
	}
	artifacts, err := tracking.OpenArtifacts(f.local, f.data)
	resourceOK(t, err)
	stdout := readHarnessArtifact(t, artifacts, run, got.Completion.Stdout.Artifact)
	stderr := readHarnessArtifact(t, artifacts, run, got.Completion.Stderr.Artifact)
	if stdout != harnessFixtureOutput || stderr != "synthetic diagnostic\n" {
		t.Fatalf("unexpected artifact data, stdout=%q stderr=%q", stdout, stderr)
	}
	_, err = f.local.Reservations(f.settings).ActiveForTask(f.owner, run.TaskID)
	resourceError(t, err, tracking.ErrNotFound)
	after, err := f.local.GetTask(f.owner, run.TaskID)
	resourceOK(t, err)
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("process changed task workflow: %+v, want %+v", after, before)
	}
	owned, err := f.resources.Get(f.owner, run.ID)
	resourceOK(t, err)
	if owned.State != tracking.ResourcesReady {
		t.Fatalf("process result unexpectedly modified resource state: %+v", owned)
	}
	released, err := f.resources.Release(t.Context(), f.owner, run.ID)
	resourceOK(t, err)
	if released.State != tracking.ResourcesReleased {
		t.Fatalf("worktree did not reach released state: %+v", released)
	}
	stored, err = runner.Get(f.owner, run.ID)
	resourceOK(t, err)
	if !reflect.DeepEqual(stored, got) {
		t.Fatal("workspace cleanup changed durable harness execution")
	}

	t.Log("one real synthetic subprocess used its exact Git worktree, retained output artifacts after bbolt reopen, released its capacity and allowed separate owned cleanup")
}

func readHarnessArtifact(t *testing.T, artifacts *tracking.Artifacts, run tracking.Run, ref *tracking.ArtifactVersion) string {
	t.Helper()
	if ref == nil {
		t.Fatal("missing harness output artifact")
	}
	body, err := artifacts.OpenArtifactContent(run.ProjectID, run.TaskID, ref.ID, ref.Version)
	resourceOK(t, err)
	defer body.Close()
	raw, err := io.ReadAll(body)
	resourceOK(t, err)
	return string(raw)
}

const harnessFixtureOutput = "{\"type\":\"progress\"}\n" +
	"{\"type\":\"result\",\"status\":\"success\",\"continuation\":{\"session_id\":\"fixture/session\",\"context\":\"opaque fixture context\"}}\n"

func harnessFixtureInvocation(t *testing.T, mode string, args ...string) harness.Invocation {
	t.Helper()
	executable, err := os.Executable()
	resourceOK(t, err)
	return harness.Invocation{
		Adapter: "synthetic", Executable: executable,
		Args:    append([]string{"-test.run=^TestHarnessFixtureProcess$", "--", mode}, args...),
		Env:     []string{"SHIPIT_TEST_HARNESS=1", "GORACE=atexit_sleep_ms=0", "GOCOVERDIR=" + t.TempDir()},
		Timeout: 10 * time.Second, Decode: harness.DecodeJSONEvent,
	}
}

func TestHarnessFixtureProcess(t *testing.T) {
	if os.Getenv("SHIPIT_TEST_HARNESS") != "1" {
		return
	}
	args := os.Args[3:]
	switch args[0] {
	case "success":
		file, err := os.OpenFile(args[1], os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0600)
		resourceOK(t, err)
		_, err = io.WriteString(file, "launch\n")
		resourceOK(t, err)
		resourceOK(t, file.Close())
		cwd, err := os.Getwd()
		resourceOK(t, err)
		if cwd != args[2] || args[3] != "literal ; $(unexecuted)" || os.Getenv("SHIPIT_TEST_UNINHERITED") != "" {
			os.Exit(11)
		}
		fmt.Fprint(os.Stdout, harnessFixtureOutput)
		fmt.Fprint(os.Stderr, "synthetic diagnostic\n")
	case "emit":
		fmt.Fprint(os.Stdout, args[1])
		fmt.Fprint(os.Stderr, args[2])
		status, err := strconv.Atoi(args[3])
		resourceOK(t, err)
		os.Exit(status)
	case "flood":
		fmt.Fprint(os.Stdout, strings.Repeat("x", harness.MaxCaptureBytes-6), args[1])
		fmt.Fprint(os.Stderr, args[1])
	case "pass-pipe":
		fmt.Fprint(os.Stdout, harnessFixtureOutput)
		fmt.Fprint(os.Stderr, "synthetic diagnostic\n")
		fd, err := strconv.Atoi(args[2])
		resourceOK(t, err)
		status, err := strconv.Atoi(args[3])
		resourceOK(t, err)
		socket := &net.UnixAddr{Name: args[1], Net: "unix"}
		conn, err := net.DialUnix("unix", nil, socket)
		resourceOK(t, err)
		_, _, err = conn.WriteMsgUnix([]byte{1}, unix.UnixRights(fd), nil)
		resourceOK(t, err)
		resourceOK(t, conn.Close())
		os.Exit(status)
	case "wait":
		fmt.Fprint(os.Stdout, args[1])
		fmt.Fprint(os.Stderr, args[2])
		marker := args[3]
		staged := marker + ".tmp"
		resourceOK(t, os.WriteFile(staged, []byte(strconv.Itoa(os.Getpid())), 0600))
		resourceOK(t, os.Rename(staged, marker))
		time.Sleep(30 * time.Second)
	default:
		os.Exit(12)
	}
	os.Exit(0)
}

func waitHarnessFixture(t *testing.T, path string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("synthetic subprocess did not create marker %s", path)
}

func TestHarnessReportsObservedFailuresAndRetainsOutput(t *testing.T) {
	f := newResourceFixture(t)
	cases := []struct {
		name, body, code string
		outcome          tracking.HarnessOutcome
		kinds            []harness.EventKind
	}{
		{"reported", "{\"type\":\"result\",\"status\":\"failure\"}\n", "0", tracking.HarnessReportedFailure, []harness.EventKind{harness.EventResult}},
		{"exit overrides report", harnessFixtureOutput, "7", tracking.HarnessExitFailed, []harness.EventKind{harness.EventProgress, harness.EventResult}},
		{"missing", "{\"type\":\"progress\"}\n", "0", tracking.HarnessMissingResult, []harness.EventKind{harness.EventProgress}},
		{"unknown then result", "{\"type\":\"extension\",\"payload\":[true]}\n" + harnessFixtureOutput, "0", tracking.HarnessSucceeded, []harness.EventKind{harness.EventUnknown, harness.EventProgress, harness.EventResult}},
		{"malformed then partial", "{oops}\n{\"type\":\"extension\"}\n{\"type\":\"progress\"}", "0", tracking.HarnessInvalidOutput, []harness.EventKind{harness.EventMalformed, harness.EventUnknown, harness.EventPartial}},
		{"duplicate result", harnessFixtureOutput + harnessFixtureOutput, "0", tracking.HarnessInvalidOutput, []harness.EventKind{harness.EventProgress, harness.EventResult, harness.EventProgress, harness.EventResult}},
	}
	runner, err := NewRunner(f.resources)
	resourceOK(t, err)
	artifacts, err := tracking.OpenArtifacts(f.local, f.data)
	resourceOK(t, err)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := f.run(t, tc.name)
			_, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, nil)
			resourceOK(t, err)
			invocation := harnessFixtureInvocation(t, "emit", tc.body, "fixture stderr\n", tc.code)
			got, err := runner.Execute(t.Context(), f.owner, run.ID, run.Revision, invocation, nil)
			resourceOK(t, err)
			if got.Completion == nil || got.Completion.Outcome != tc.outcome || !reflect.DeepEqual(got.Completion.Observations, tc.kinds) {
				t.Fatalf("got %+v, want %s and %v", got.Completion, tc.outcome, tc.kinds)
			}
			stdout := readHarnessArtifact(t, artifacts, run, got.Completion.Stdout.Artifact)
			stderr := readHarnessArtifact(t, artifacts, run, got.Completion.Stderr.Artifact)
			if stdout != tc.body || stderr != "fixture stderr\n" {
				t.Fatalf("unexpected captured streams %q and %q", stdout, stderr)
			}
			_, err = f.local.Reservations(f.settings).ActiveForTask(f.owner, run.TaskID)
			resourceError(t, err, tracking.ErrNotFound)
		})
	}
}

func TestHarnessCancellationKeepsPartialOutputAndBlocksConcurrentLaunch(t *testing.T) {
	f := newResourceFixture(t)
	run := f.run(t, "cancel executing harness")
	_, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, []string{"db:cancel"})
	resourceOK(t, err)
	runner, err := NewRunner(f.resources)
	resourceOK(t, err)
	const stdout = "{\"type\":\"progress\"}\n{\"type\":"
	const stderr = "started only\n"
	marker := filepath.Join(t.TempDir(), "process ready")
	invocation := harnessFixtureInvocation(t, "wait", stdout, stderr, marker)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	type response struct {
		execution tracking.HarnessExecution
		err       error
	}
	result := make(chan response, 1)
	go func() {
		execution, err := runner.Execute(ctx, f.owner, run.ID, run.Revision, invocation, nil)
		result <- response{execution, err}
	}()
	waitHarnessFixture(t, marker)
	snapshot, err := runner.Get(f.owner, run.ID)
	resourceOK(t, err)
	if snapshot.Completion != nil || snapshot.ClaimID != run.ClaimID {
		t.Fatalf("unexpected in-flight record %+v", snapshot)
	}
	_, err = runner.Execute(t.Context(), f.owner, run.ID, run.Revision, invocation, nil)
	resourceError(t, err, tracking.ErrConflict)
	_, err = f.resources.Release(t.Context(), f.owner, run.ID)
	resourceError(t, err, tracking.ErrConflict)
	_, err = f.local.Reservations(f.settings).Release(f.owner, run.ClaimID, 1, "claimed stopped")
	resourceError(t, err, tracking.ErrConflict)
	cancel()
	got := <-result
	resourceOK(t, got.err)
	completion := got.execution.Completion
	if completion == nil || completion.Outcome != tracking.HarnessCanceled ||
		!reflect.DeepEqual(completion.Observations, []harness.EventKind{harness.EventProgress, harness.EventPartial}) {
		t.Fatalf("unexpected canceled execution: %+v", completion)
	}
	artifacts, err := tracking.OpenArtifacts(f.local, f.data)
	resourceOK(t, err)
	if readHarnessArtifact(t, artifacts, run, completion.Stdout.Artifact) != stdout ||
		readHarnessArtifact(t, artifacts, run, completion.Stderr.Artifact) != stderr {
		t.Fatal("canceled process lost captured prefix")
	}
	_, err = f.local.Reservations(f.settings).ActiveForTask(f.owner, run.TaskID)
	resourceError(t, err, tracking.ErrNotFound)
}

func TestHarnessStartFailureAndTimeout(t *testing.T) {
	f := newResourceFixture(t)
	runner, err := NewRunner(f.resources)
	resourceOK(t, err)
	for _, outcome := range []tracking.HarnessOutcome{tracking.HarnessStartFailed, tracking.HarnessTimedOut} {
		t.Run(string(outcome), func(t *testing.T) {
			run := f.run(t, string(outcome))
			_, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, nil)
			resourceOK(t, err)
			invocation := harnessFixtureInvocation(t, "wait", harnessFixtureOutput, "", filepath.Join(t.TempDir(), "process ready"))
			if outcome == tracking.HarnessStartFailed {
				invocation.Executable = filepath.Join(t.TempDir(), "executable is absent")
			} else {
				invocation.Timeout = 300 * time.Millisecond
			}
			got, err := runner.Execute(t.Context(), f.owner, run.ID, run.Revision, invocation, nil)
			resourceOK(t, err)
			if got.Completion == nil || got.Completion.Outcome != outcome {
				t.Fatalf("got %+v, want %s", got.Completion, outcome)
			}
			_, err = f.local.Reservations(f.settings).ActiveForTask(f.owner, run.TaskID)
			resourceError(t, err, tracking.ErrNotFound)
			_, err = f.resources.Release(t.Context(), f.owner, run.ID)
			resourceOK(t, err)
		})
	}
}

func TestHarnessOversizedClassificationNeverAdmitsResults(t *testing.T) {
	// A permissive classifier cannot turn an oversized result or an
	// unrecognized record into skipped progress.
	invocation := harness.Invocation{Decode: harness.DecodeJSONEvent, OversizedProgress: func([]byte) bool { return true }}
	pad := strings.Repeat(" ", harness.MaxLineBytes)
	stream := `{"type":"result",` + pad + `"status":"success"}` + "\n" + `{"type":"new",` + pad + `"x":1}` + "\n" + `{"type":"progress"` + pad + "}\n"
	observations, result, invalid := harnessObservations([]byte(stream), invocation)
	want := []harness.EventKind{harness.EventOversized, harness.EventOversized, harness.EventOversizedProgress}
	if !reflect.DeepEqual(observations, want) || result != nil || !invalid {
		t.Fatalf("got %v %+v %t", observations, result, invalid)
	}
}

func TestHarnessBoundsOutputAndRedactsKnownSecrets(t *testing.T) {
	f := newResourceFixture(t)
	runner, err := NewRunner(f.resources)
	resourceOK(t, err)
	artifacts, err := tracking.OpenArtifacts(f.local, f.data)
	resourceOK(t, err)
	const secret = "synthetic-sensitive-value"
	cases := []struct {
		name          string
		invocation    harness.Invocation
		outcome       tracking.HarnessOutcome
		observations  int
		last          harness.EventKind
		truncated     bool
		checkRedacted bool
	}{
		{"malformed and unsuccessful", harnessFixtureInvocation(t, "emit", "{"+secret+"\n", secret, "2"),
			tracking.HarnessExitFailed, 1, harness.EventMalformed, false, true},
		{"truncated stdout", harnessFixtureInvocation(t, "flood", secret),
			tracking.HarnessInvalidOutput, 1, harness.EventOversized, true, true},
		{"too many observations", harnessFixtureInvocation(t, "emit", strings.Repeat("{\"type\":\"progress\"}\n", harness.MaxObservations)+harnessFixtureOutput, "", "0"),
			tracking.HarnessInvalidOutput, harness.MaxObservations + 1, harness.EventLimit, false, false},
		{"opaque secret", harnessFixtureInvocation(t, "emit", "{\"type\":\"result\",\"status\":\"success\",\"continuation\":{\"context\":\""+secret+"\"}}\n", secret, "0"),
			tracking.HarnessSucceeded, 1, harness.EventResult, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := f.run(t, tc.name)
			_, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, nil)
			resourceOK(t, err)
			tc.invocation.SensitiveValues = []string{secret}
			if tc.truncated {
				// The shorter value occurs inside the longer cut-off prefix.
				tc.invocation.SensitiveValues = []string{"the", secret}
			}
			got, err := runner.Execute(t.Context(), f.owner, run.ID, run.Revision, tc.invocation, nil)
			resourceOK(t, err)
			c := got.Completion
			if c == nil || c.Outcome != tc.outcome || len(c.Observations) != tc.observations || c.Observations[len(c.Observations)-1] != tc.last ||
				c.Stdout.Truncated != tc.truncated || c.Stdout.Redacted != tc.checkRedacted || c.Stderr.Redacted != tc.checkRedacted {
				t.Fatalf("unexpected bounded result: %+v", c)
			}
			stdout := readHarnessArtifact(t, artifacts, run, c.Stdout.Artifact)
			stderr := readHarnessArtifact(t, artifacts, run, c.Stderr.Artifact)
			if len(stdout) > harness.MaxCaptureBytes || strings.Contains(stdout+stderr, secret) ||
				tc.truncated && (len(stdout) != harness.MaxCaptureBytes || !strings.HasSuffix(stdout, strings.Repeat("\x00", 6)) ||
					stderr != strings.Repeat("\x00", len(secret))) ||
				c.Result != nil && c.Result.Continuation != (harness.Continuation{}) {
				t.Fatal("process capture or normalized result exposed sensitive bytes")
			}
		})
	}
}

func TestHarnessUncertainGroupOrUnrecordedStopSurvivesRecovery(t *testing.T) {
	for _, scenario := range []string{"occupied group", "closed database"} {
		t.Run(scenario, func(t *testing.T) {
			f := newResourceFixture(t)
			run := f.run(t, scenario)
			bundle, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, []string{"db:uncertain"})
			resourceOK(t, err)
			runner, err := NewRunner(f.resources)
			resourceOK(t, err)
			marker := filepath.Join(t.TempDir(), "process ready")
			invocation := harnessFixtureInvocation(t, "wait", harnessFixtureOutput, "", marker)
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			type response struct {
				row tracking.HarnessExecution
				err error
			}
			done := make(chan response, 1)
			go func() {
				row, err := runner.Execute(ctx, f.owner, run.ID, run.Revision, invocation, nil)
				done <- response{row, err}
			}()
			waitHarnessFixture(t, marker)

			if scenario == "occupied group" {
				pidBytes, err := os.ReadFile(marker)
				resourceOK(t, err)
				group, err := strconv.Atoi(string(pidBytes))
				resourceOK(t, err)
				siblingMarker := filepath.Join(t.TempDir(), "sibling ready")
				siblingInvocation := harnessFixtureInvocation(t, "wait", "", "", siblingMarker)
				// Put a test-owned process in the private group, with separate
				// output descriptors, and keep the handle so it is reaped.
				sibling := exec.Command(siblingInvocation.Executable, siblingInvocation.Args...)
				sibling.Env = siblingInvocation.Env
				sibling.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: group}
				resourceOK(t, sibling.Start())
				t.Cleanup(func() {
					_ = sibling.Process.Kill()
					_ = sibling.Wait()
				})
				waitHarnessFixture(t, siblingMarker)
			} else {
				resourceOK(t, f.db.Close())
				f.db = nil
			}

			stop()
			result := <-done
			if scenario == "occupied group" {
				resourceOK(t, result.err)
				if result.row.Completion == nil || result.row.Completion.Outcome != tracking.HarnessUncertain || result.row.CapacityReleased {
					t.Fatalf("live group was treated as terminated: %+v", result.row)
				}
			} else {
				resourceError(t, result.err, store.ErrClosed)
			}
			f.reopen(t)
			resourceOK(t, f.local.RecoverInterruptedExecutions(t.Context()))
			receipt, err := f.local.GetRecoveryReceipt(f.owner, run.ClaimID)
			resourceOK(t, err)
			if receipt.Disposition != tracking.RecoveryUncertain || receipt.RunID != run.ID {
				t.Fatalf("unexpected recovery receipt: %+v", receipt)
			}
			_, err = f.local.AcknowledgeInboxEntry(f.owner, receipt.InboxID, 1, "operator")
			resourceOK(t, err)
			resourceOK(t, f.local.RecoverInterruptedExecutions(t.Context()))
			rows, err := f.local.ListInboxEntries(f.owner, tracking.InboxFilter{}, tracking.PageRequest{})
			resourceOK(t, err)
			if len(rows.Items) != 1 || rows.Items[0].ID != receipt.InboxID {
				t.Fatalf("expected one interrupted-run item: %+v", rows)
			}
			runner, err = NewRunner(f.resources)
			resourceOK(t, err)
			stored, err := runner.Get(f.owner, run.ID)
			resourceOK(t, err)
			if stored.CapacityReleased || scenario == "closed database" && stored.Completion != nil {
				t.Fatalf("recovery manufactured process proof: %+v", stored)
			}
			_, err = runner.Execute(t.Context(), f.owner, run.ID, run.Revision+1, invocation, nil)
			resourceError(t, err, tracking.ErrConflict)
			claim, err := f.local.Reservations(f.settings).ActiveForTask(f.owner, run.TaskID)
			resourceOK(t, err)
			if claim.ID != run.ClaimID {
				t.Fatalf("recovery transferred uncertain capacity: %+v", claim)
			}
			_, err = f.resources.Release(t.Context(), f.owner, run.ID)
			resourceError(t, err, tracking.ErrConflict)
			_, err = os.Stat(bundle.Worktree)
			resourceOK(t, err)
		})
	}
}

func TestHarnessDrainsInheritedOutputForBoundedTime(t *testing.T) {
	for _, tc := range []struct {
		name       string
		fd, status int
		outcome    tracking.HarnessOutcome
	}{
		{"held stdout", 1, 0, tracking.HarnessInvalidOutput},
		{"held stderr", 2, 0, tracking.HarnessSucceeded},
		{"held stdout with failed exit", 1, 7, tracking.HarnessExitFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testHarnessHeldPipe(t, tc.fd, tc.status, tc.outcome)
		})
	}
}

func testHarnessHeldPipe(t *testing.T, fd, status int, outcome tracking.HarnessOutcome) {
	t.Helper()
	f := newResourceFixture(t)
	run := f.run(t, "pipes outlive process")
	_, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, nil)
	resourceOK(t, err)
	runner, err := NewRunner(f.resources)
	resourceOK(t, err)
	socketDir, err := os.MkdirTemp("", "shipit-pipe-")
	resourceOK(t, err)
	defer os.RemoveAll(socketDir)
	path := filepath.Join(socketDir, "fd.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	resourceOK(t, err)
	defer listener.Close()
	resourceOK(t, listener.SetDeadline(time.Now().Add(5*time.Second)))
	invocation := harnessFixtureInvocation(t, "pass-pipe", path, strconv.Itoa(fd), strconv.Itoa(status))
	type response struct {
		row tracking.HarnessExecution
		err error
	}
	done := make(chan response, 1)
	go func() {
		row, err := runner.Execute(t.Context(), f.owner, run.ID, run.Revision, invocation, nil)
		done <- response{row, err}
	}()
	conn, err := listener.AcceptUnix()
	resourceOK(t, err)
	defer conn.Close()
	resourceOK(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	msg, control := make([]byte, 1), make([]byte, unix.CmsgSpace(4))
	_, n, _, _, err := conn.ReadMsgUnix(msg, control)
	resourceOK(t, err)
	headers, err := unix.ParseSocketControlMessage(control[:n])
	resourceOK(t, err)
	if len(headers) != 1 {
		t.Fatalf("unexpected descriptor message: %v", headers)
	}
	fds, err := unix.ParseUnixRights(&headers[0])
	resourceOK(t, err)
	if len(fds) != 1 {
		t.Fatalf("unexpected descriptor transfer: %v", fds)
	}
	defer unix.Close(fds[0])
	select {
	case got := <-done:
		resourceOK(t, got.err)
		c := got.row.Completion
		if c == nil || c.ExitCode == nil || *c.ExitCode != status || !got.row.CapacityReleased {
			t.Fatalf("drain affected process proof: %+v", c)
		}
		_, err := f.local.Reservations(f.settings).ActiveForTask(f.owner, run.TaskID)
		resourceError(t, err, tracking.ErrNotFound)
		if c.Outcome != outcome || c.Stdout.Truncated != (fd == 1) || c.Stderr.Truncated != (fd == 2) || (c.Result != nil) != (fd == 2) {
			t.Errorf("held fd %d: %+v, want outcome %s and only held stream truncated", fd, c, outcome)
		}
		artifacts, err := tracking.OpenArtifacts(f.local, f.data)
		resourceOK(t, err)
		if readHarnessArtifact(t, artifacts, run, c.Stdout.Artifact) != harnessFixtureOutput ||
			readHarnessArtifact(t, artifacts, run, c.Stderr.Artifact) != "synthetic diagnostic\n" {
			t.Fatal("drain lost an available output prefix")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runner did not time-bound pipe draining")
	}
}

func TestHarnessPersistsCompletePublicContinuation(t *testing.T) {
	f := newResourceFixture(t)
	run := f.run(t, "public continuation with matching suffix")
	_, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, nil)
	resourceOK(t, err)
	runner, err := NewRunner(f.resources)
	resourceOK(t, err)
	invocation := harnessFixtureInvocation(t, "emit", harnessFixtureOutput, "", "0")
	invocation.SensitiveValues = []string{"never-printed-placeholder", "contextual-fixture-placeholder"}
	_, err = runner.Execute(t.Context(), f.owner, run.ID, run.Revision, invocation, nil)
	resourceOK(t, err)
	f.reopen(t)
	runner, err = NewRunner(f.resources)
	resourceOK(t, err)
	stored, err := runner.Get(f.owner, run.ID)
	resourceOK(t, err)
	want := harness.Continuation{SessionID: "fixture/session", Context: "opaque fixture context"}
	c := stored.Completion
	if c == nil || c.Outcome != tracking.HarnessSucceeded || c.Stdout.Redacted || c.Result == nil || c.Result.Continuation != want {
		t.Fatalf("complete public continuation did not survive reopen: %+v, want %+v", c, want)
	}
}

func TestHarnessClosesPartiallyOpenedPipes(t *testing.T) {
	// Exhaust descriptors only in this test process, with two slots for the
	// first pipe. The second allocation must fail without leaking either end.
	var original unix.Rlimit
	resourceOK(t, unix.Getrlimit(unix.RLIMIT_NOFILE, &original))
	limit := original
	limit.Cur = min(limit.Cur, 64)
	resourceOK(t, unix.Setrlimit(unix.RLIMIT_NOFILE, &limit))
	defer func() { resourceOK(t, unix.Setrlimit(unix.RLIMIT_NOFILE, &original)) }()

	var held []*os.File
	defer func() {
		for _, file := range held {
			file.Close()
		}
	}()
	for {
		file, err := os.Open(os.DevNull)
		if err != nil {
			resourceError(t, err, unix.EMFILE)
			break
		}
		held = append(held, file)
	}
	if len(held) < 2 {
		t.Fatal("descriptor limit left fewer than two slots for setup")
	}
	for _, file := range held[len(held)-2:] {
		resourceOK(t, file.Close())
	}
	held = held[:len(held)-2]

	var pipes harnessPipes
	defer pipes.close()
	resourceError(t, pipes.open(), unix.EMFILE)
	if pipes.stdout.reader == nil || pipes.stdout.writer == nil || pipes.stderr.reader != nil {
		t.Fatal("expected only stdout to be set up")
	}
	pipes.close()
	read, write, err := os.Pipe()
	resourceOK(t, err)
	resourceOK(t, read.Close())
	resourceOK(t, write.Close())
}

func TestHarnessPreservesProcessEvidenceWhenOutputAndCleanupFail(t *testing.T) {
	f := newResourceFixture(t)
	run := f.run(t, "independent outcome and resource cleanup")
	bundle, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, []string{"db:dirty"})
	resourceOK(t, err)
	runner, err := NewRunner(f.resources)
	resourceOK(t, err)
	marker := filepath.Join(t.TempDir(), "ready")
	invocation := harnessFixtureInvocation(t, "wait", harnessFixtureOutput, "started", marker)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	type response struct {
		row tracking.HarnessExecution
		err error
	}
	done := make(chan response, 1)
	go func() {
		row, err := runner.Execute(ctx, f.owner, run.ID, run.Revision, invocation, nil)
		done <- response{row, err}
	}()
	waitHarnessFixture(t, marker)
	const dirty = "synthetic untracked user work"
	userFile := filepath.Join(bundle.Worktree, "preserve me")
	resourceOK(t, os.WriteFile(userFile, []byte(dirty), 0600))
	artifactDir := filepath.Join(f.data, "artifacts")
	resourceOK(t, os.Rename(artifactDir, artifactDir+"-fixture"))
	resourceOK(t, os.WriteFile(artifactDir, nil, 0600))
	stop()
	result := <-done
	resourceOK(t, result.err)
	c := result.row.Completion
	if c == nil || c.Outcome != tracking.HarnessCanceled || !result.row.CapacityReleased ||
		!c.Stdout.Unavailable || !c.Stderr.Unavailable || c.Stdout.Artifact != nil || c.Stderr.Artifact != nil {
		t.Fatalf("output failure interfered with process proof: %+v", c)
	}
	_, err = f.local.Reservations(f.settings).ActiveForTask(f.owner, run.TaskID)
	resourceError(t, err, tracking.ErrNotFound)
	stored, err := f.resources.Release(t.Context(), f.owner, run.ID)
	resourceError(t, err, ErrWorkspaceDirty)
	if stored.State != tracking.ResourcesReady {
		t.Fatalf("dirty resource journal was advanced: %+v", stored)
	}
	got, err := os.ReadFile(userFile)
	resourceOK(t, err)
	if string(got) != dirty {
		t.Fatalf("cleanup altered preserved data: %q", got)
	}
	execution, err := runner.Get(f.owner, run.ID)
	resourceOK(t, err)
	if !reflect.DeepEqual(execution, result.row) {
		t.Fatalf("cleanup changed process outcome: %+v", execution)
	}
}

func TestHarnessRejectsInvalidOrUnverifiedLaunchWithoutIntent(t *testing.T) {
	f := newResourceFixture(t)
	run := f.run(t, "verified worktree expected")
	_, err := NewRunner(nil)
	resourceError(t, err, tracking.ErrInvalid)

	artifactDir := filepath.Join(f.data, "artifacts")
	resourceOK(t, os.WriteFile(artifactDir, nil, 0600))
	_, err = NewRunner(f.resources)
	resourceError(t, err, tracking.ErrUnsafeArtifact)
	resourceOK(t, os.Remove(artifactDir))
	runner, err := NewRunner(f.resources)
	resourceOK(t, err)

	invocation := harnessFixtureInvocation(t, "emit", "", "", "0")
	_, err = runner.Execute(t.Context(), f.owner, run.ID, 0, invocation, nil)
	resourceError(t, err, tracking.ErrInvalid)
	_, err = runner.Execute(t.Context(), f.owner, run.ID, run.Revision, invocation, nil)
	resourceError(t, err, tracking.ErrNotFound)
	bundle, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, nil)
	resourceOK(t, err)
	outside := filepath.Join(t.TempDir(), "moved worktree")
	resourceOK(t, os.Rename(bundle.Worktree, outside))
	_, err = runner.Execute(t.Context(), f.owner, run.ID, run.Revision, invocation, nil)
	resourceError(t, err, ErrWorkspaceOwnership)
	resourceOK(t, os.Rename(outside, bundle.Worktree))
	fixtureGit(t, bundle.Worktree, "switch", "-c", "fixture-unpinned")
	_, err = runner.Execute(t.Context(), f.owner, run.ID, run.Revision, invocation, nil)
	resourceError(t, err, ErrWorkspaceDirty)
	fixtureGit(t, bundle.Worktree, "switch", "--detach", f.commit)
	_, err = f.resources.Release(t.Context(), f.owner, run.ID)
	resourceOK(t, err)
	_, err = runner.Execute(t.Context(), f.owner, run.ID, run.Revision, invocation, nil)
	resourceError(t, err, tracking.ErrConflict)
	stored, err := f.local.GetRun(f.owner, run.ID)
	resourceOK(t, err)
	if stored != run {
		t.Fatalf("invalid launch changed prepared metadata: %+v", stored)
	}
}
