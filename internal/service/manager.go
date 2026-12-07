package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	queryTimeout = 3 * time.Second
	jobTimeout   = 20 * time.Second
	drainTimeout = 250 * time.Millisecond
	outputLimit  = 32 << 10
	// Linux PID_MAX_LIMIT is an exclusive allocation limit. Use its largest
	// possible value since an existing PID can outlive a sysctl reduction.
	linuxPIDLimit = 4 * 1024 * 1024
)

type manager struct {
	unitPath string
}

type managerCommand uint8

const (
	showUnit managerCommand = iota
	showManager
	reloadManager
	startUnit
	stopUnit
)

func systemctl(ctx context.Context, op managerCommand) *exec.Cmd {
	// Keep each command closed over its allowed operations and unit name.
	switch op {
	case showManager:
		return exec.CommandContext(ctx, "systemctl", "--user", "--no-pager", "--no-ask-password", "show", "--property=Version")
	case reloadManager:
		return exec.CommandContext(ctx, "systemctl", "--user", "--no-pager", "--no-ask-password", "daemon-reload")
	case startUnit:
		return exec.CommandContext(ctx, "systemctl", "--user", "--no-pager", "--no-ask-password", "start", "--job-mode=fail", unitName)
	case stopUnit:
		return exec.CommandContext(ctx, "systemctl", "--user", "--no-pager", "--no-ask-password", "stop", "--job-mode=fail", unitName)
	default:
		return exec.CommandContext(ctx, "systemctl", "--user", "--no-pager", "--no-ask-password", "show", "--all", "--property="+stateFields, unitName)
	}
}

type limitedOutput struct {
	buffer   bytes.Buffer
	overflow bool
	limit    int
}

func (b *limitedOutput) Write(p []byte) (int, error) {
	// Drain excess output without retaining it or sending SIGPIPE to the manager.
	keep := min(len(p), b.limit-b.buffer.Len())
	b.overflow = b.overflow || keep < len(p)
	b.buffer.Write(p[:keep])
	return len(p), nil
}

type managerRun struct {
	stdout     string
	dispatched bool
	exited     bool
	err        error
}

type managerStream struct {
	reader, writer *os.File
	output         limitedOutput
	done           chan error
}

func runManager(ctx context.Context, timeout time.Duration, op managerCommand, openPipe func() (*os.File, *os.File, error)) managerRun {
	return runManagerCommand(ctx, timeout, outputLimit, func(call context.Context) *exec.Cmd { return systemctl(call, op) }, openPipe)
}

func runManagerCommand(ctx context.Context, timeout time.Duration, stdoutLimit int, makeCommand func(context.Context) *exec.Cmd, openPipe func() (*os.File, *os.File, error)) managerRun {
	if err := ctx.Err(); err != nil {
		return managerRun{err: err}
	}
	call, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := makeCommand(call)
	if !filepath.IsAbs(cmd.Path) {
		return managerRun{err: ErrManagerUnavailable}
	}
	// Collect the streams independently. Cmd.Wait can hide a pipe drain
	// deadline behind a nonzero subprocess exit.
	var streams [2]managerStream
	for i, limit := range [2]int{stdoutLimit, outputLimit} {
		reader, writer, err := openPipe()
		if err != nil {
			return managerRun{err: managerError(ctx, call, errors.Join(ErrManagerUnavailable, err))}
		}
		defer reader.Close()
		defer writer.Close()
		streams[i] = managerStream{reader: reader, writer: writer, output: limitedOutput{limit: limit}, done: make(chan error, 1)}
	}
	cmd.Stdout, cmd.Stderr = streams[0].writer, streams[1].writer
	if err := cmd.Start(); err != nil {
		return managerRun{err: managerError(ctx, call, errors.Join(ErrManagerUnavailable, err))}
	}
	for i := range streams {
		stream := &streams[i]
		_ = stream.writer.Close()
		go func() {
			_, err := io.Copy(&stream.output, stream.reader)
			stream.done <- err
		}()
	}
	waitErr := cmd.Wait()
	outputErr := waitManagerStreams(call, &streams)
	return managerRun{
		stdout:     streams[0].output.buffer.String(),
		dispatched: true,
		exited:     cmd.ProcessState != nil && cmd.ProcessState.Exited(),
		err:        managerError(ctx, call, errors.Join(outputErr, waitErr)),
	}
}

func waitManagerStreams(call context.Context, streams *[2]managerStream) error {
	drain, cancel := context.WithTimeout(call, drainTimeout)
	defer cancel()
	stop := context.AfterFunc(drain, func() {
		for i := range streams {
			_ = streams[i].reader.Close()
		}
	})
	defer stop()
	var err error
	for i := range streams {
		stream := &streams[i]
		readErr := <-stream.done
		if errors.Is(readErr, os.ErrClosed) {
			// Only the drain handler can close a reader while it is in use.
			err = errors.Join(err, ErrManagerTimeout)
			readErr = nil
		}
		if readErr != nil || stream.output.overflow {
			err = errors.Join(err, ErrManagerOutput, readErr)
		}
	}
	return err
}

func managerError(parent, call context.Context, err error) error {
	switch {
	case parent.Err() != nil:
		return parent.Err()
	case call.Err() != nil:
		return errors.Join(ErrManagerTimeout, err)
	case commandTerminated(err):
		return errors.Join(ErrManagerCommand, err)
	case errors.Is(err, ErrManagerTimeout):
		return errors.Join(ErrManagerTimeout, err)
	default:
		return err
	}
}

func commandTerminated(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() < 0
}

func commandRejected(err error) bool {
	var exit *exec.ExitError
	var failure Failure
	return !errors.As(err, &failure) && errors.As(err, &exit) && exit.ExitCode() > 0
}

func (m manager) change(ctx context.Context, op managerCommand) (bool, error) {
	return managerChangeResult(runManager(ctx, jobTimeout, op, os.Pipe))
}

func managerChangeResult(result managerRun) (bool, error) {
	if !result.dispatched {
		return false, result.err
	}
	if !result.exited {
		return true, errors.Join(ErrUncertain, result.err)
	}
	return true, afterChange(result.err)
}

const requiredStateFields = "Id,LoadState,ActiveState,SubState,FragmentPath,DropInPaths,NeedDaemonReload,Type,NotifyAccess,MainPID,Job"
const stopFailureModeField = "TimeoutStopFailureMode"
const stateFields = requiredStateFields + "," + stopFailureModeField

func (m manager) observe(ctx context.Context) (unitState, error) {
	result := runManager(ctx, queryTimeout, showUnit, os.Pipe)
	switch {
	case result.err == nil:
		return parseState(result.stdout)
	case commandRejected(result.err):
		// Probe the manager without interpreting localized stderr or treating
		// an arbitrary systemctl exit code as a missing unit.
		probe := runManager(ctx, queryTimeout, showManager, os.Pipe)
		switch {
		case commandRejected(probe.err):
			return unitState{}, ErrManagerUnavailable
		case probe.err != nil:
			return unitState{}, probe.err
		case !validManagerVersion(probe.stdout):
			return unitState{}, ErrManagerOutput
		default:
			return unitState{}, ErrManagerCommand
		}
	default:
		return unitState{}, result.err
	}
}

func validManagerVersion(out string) bool {
	version, ok := strings.CutPrefix(strings.TrimSuffix(out, "\n"), "Version=")
	return ok && version != "" && utf8.ValidString(version) && !strings.ContainsFunc(version, asciiControl)
}

type unitState struct {
	load, active, sub, fragment, dropIns, kind, notifyAccess string
	stopFailureMode                                          string
	stale                                                    bool
	pid, job                                                 uint64
}

func parseState(out string) (unitState, error) {
	if !utf8.ValidString(out) || strings.ContainsRune(out, '\x00') {
		return unitState{}, ErrManagerOutput
	}
	fields := strings.Split(requiredStateFields, ",")
	values := make(map[string]string, len(fields)+1)
	for keyValue := range strings.SplitSeq(strings.TrimSuffix(out, "\n"), "\n") {
		key, value, ok := strings.Cut(keyValue, "=")
		_, duplicate := values[key]
		if !ok || duplicate {
			return unitState{}, ErrManagerOutput
		}
		values[key] = value
	}
	stopFailureMode := values[stopFailureModeField]
	delete(values, stopFailureModeField)
	if len(values) != len(fields) {
		return unitState{}, ErrManagerOutput
	}
	for _, key := range fields {
		if _, ok := values[key]; !ok {
			return unitState{}, ErrManagerOutput
		}
	}
	stale := values["NeedDaemonReload"]
	pid, pidErr := strconv.ParseUint(values["MainPID"], 10, 32)
	var job uint64
	var jobErr error
	if values["Job"] != "" {
		job, jobErr = strconv.ParseUint(values["Job"], 10, 32)
	}
	// Systemd excludes PID 1 and uses zero when the service has no main PID.
	if values["Id"] != unitName || stale != "yes" && stale != "no" || pidErr != nil || pid == 1 || pid >= linuxPIDLimit || jobErr != nil ||
		values["SubState"] == "" || strings.ContainsFunc(values["SubState"], asciiControl) {
		return unitState{}, ErrManagerOutput
	}
	state := unitState{
		load: values["LoadState"], active: values["ActiveState"], sub: values["SubState"],
		fragment: values["FragmentPath"], dropIns: values["DropInPaths"], kind: values["Type"],
		notifyAccess: values["NotifyAccess"], stopFailureMode: stopFailureMode, stale: stale == "yes", pid: pid, job: job,
	}
	switch state.load {
	case "loaded", "not-found", "masked", "error", "bad-setting":
	default:
		return unitState{}, ErrManagerOutput
	}
	switch state.active {
	case "active", "inactive", "failed", "activating", "deactivating", "reloading", "maintenance", "refreshing":
	default:
		return unitState{}, ErrManagerOutput
	}
	if state.kind == "notify" && !state.validNotifyActivity() {
		return unitState{}, ErrManagerOutput
	}
	return state, nil
}

// systemd's service state translation tables define these pairs for
// Type=notify. The manager drops its main PID reference in terminal states.
func (s unitState) validNotifyActivity() bool {
	switch s.sub {
	case "running":
		return s.active == "active" && s.pid != 0
	case "running-revalidating":
		return s.active == "active"
	case "exited":
		return s.active == "active" && s.pid == 0
	case "dead", "dead-before-auto-restart", "dead-resources-pinned":
		return s.active == "inactive" && s.pid == 0
	case "failed", "failed-before-auto-restart":
		return s.active == "failed" && s.pid == 0
	case "condition", "start-pre", "auto-restart", "auto-restart-queued":
		return s.active == "activating" && s.pid == 0
	case "start", "start-post":
		return s.active == "activating"
	case "stop", "stop-watchdog", "stop-sigterm", "stop-sigkill", "stop-post", "final-watchdog", "final-sigterm", "final-sigkill":
		return s.active == "deactivating"
	case "reload", "reload-signal", "reload-notify", "reload-post":
		return s.active == "reloading"
	case "refresh-extensions", "refresh-credentials", "mounting":
		return s.active == "refreshing"
	case "cleaning":
		return s.active == "maintenance" && s.pid == 0
	default:
		return false
	}
}

func (s unitState) absent() bool {
	return s.load == "not-found" && s.active == "inactive" && s.sub == "dead" &&
		s.fragment == "" && s.dropIns == "" && s.pid == 0 && s.job == 0
}

func (s unitState) owned(path string) bool {
	return s.load == "loaded" && s.fragment == path && s.kind == "notify" && s.notifyAccess == "main" &&
		(s.dropIns == "" || s.dropIns == fedoraTimeoutPolicy && s.stopFailureMode == "abort" && trustedTimeoutPolicy(fedoraTimeoutPolicy))
}

func (s unitState) status() (string, error) {
	switch {
	case s.job != 0:
		return "pending", ErrPending
	case s.sub == "failed":
		return "failed", ErrFailed
	case s.sub == "running":
		return "running", nil
	case s.sub == "dead":
		return "stopped", nil
	case s.sub == "exited", s.sub == "dead-resources-pinned":
		return "", ErrManagerOutput
	default:
		return "pending", ErrPending
	}
}
