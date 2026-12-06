package service

import (
	"bytes"
	"context"
	"errors"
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
	outputLimit  = 32 << 10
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
}

func (b *limitedOutput) Write(p []byte) (int, error) {
	if len(p) > outputLimit-b.buffer.Len() {
		b.overflow = true
		return 0, ErrManagerOutput
	}
	return b.buffer.Write(p)
}

func (m manager) run(ctx context.Context, timeout time.Duration, op managerCommand) (out string, dispatched bool, err error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	call, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := systemctl(call, op)
	if !filepath.IsAbs(cmd.Path) {
		return "", false, ErrManagerUnavailable
	}
	var stdout, stderr limitedOutput
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = 250 * time.Millisecond
	if err := cmd.Start(); err != nil {
		return "", false, managerError(ctx, call, errors.Join(ErrManagerUnavailable, err))
	}
	err = cmd.Wait()
	if stdout.overflow || stderr.overflow {
		err = ErrManagerOutput
	}
	return stdout.buffer.String(), true, managerError(ctx, call, err)
}

func managerError(parent, call context.Context, err error) error {
	switch {
	case parent.Err() != nil:
		return parent.Err()
	case call.Err() != nil, errors.Is(err, exec.ErrWaitDelay):
		return ErrManagerTimeout
	default:
		return err
	}
}

func (m manager) change(ctx context.Context, op managerCommand) (bool, error) {
	_, dispatched, err := m.run(ctx, jobTimeout, op)
	var exit *exec.ExitError
	if err != nil && dispatched && (!errors.As(err, &exit) || exit.ExitCode() < 0) {
		return true, errors.Join(ErrUncertain, err)
	}
	return dispatched, err
}

const stateFields = "Id,LoadState,ActiveState,SubState,FragmentPath,DropInPaths,NeedDaemonReload,Type,NotifyAccess,MainPID,Job"

func (m manager) observe(ctx context.Context) (unitState, error) {
	out, _, err := m.run(ctx, queryTimeout, showUnit)
	var exit *exec.ExitError
	switch {
	case err == nil:
		return parseState(out)
	case errors.As(err, &exit) && exit.ExitCode() > 0:
		// Probe the manager without interpreting localized stderr or treating
		// an arbitrary systemctl exit code as a missing unit.
		version, _, probeErr := m.run(ctx, queryTimeout, showManager)
		switch {
		case errors.As(probeErr, &exit) && exit.ExitCode() > 0:
			return unitState{}, ErrManagerUnavailable
		case probeErr != nil:
			return unitState{}, probeErr
		case !validManagerVersion(version):
			return unitState{}, ErrManagerOutput
		default:
			return unitState{}, ErrManagerCommand
		}
	case errors.As(err, &exit):
		return unitState{}, ErrManagerCommand
	default:
		return unitState{}, err
	}
}

func validManagerVersion(out string) bool {
	version, ok := strings.CutPrefix(strings.TrimSuffix(out, "\n"), "Version=")
	return ok && version != "" && utf8.ValidString(version) && !strings.ContainsFunc(version, asciiControl)
}

type unitState struct {
	load, active, sub, fragment, dropIns, kind, notifyAccess string
	stale                                                    bool
	pid, job                                                 uint64
}

func parseState(out string) (unitState, error) {
	if !utf8.ValidString(out) || strings.ContainsRune(out, '\x00') {
		return unitState{}, ErrManagerOutput
	}
	fields := strings.Split(stateFields, ",")
	values := make(map[string]string, len(fields))
	for keyValue := range strings.SplitSeq(strings.TrimSuffix(out, "\n"), "\n") {
		key, value, ok := strings.Cut(keyValue, "=")
		_, duplicate := values[key]
		if !ok || duplicate {
			return unitState{}, ErrManagerOutput
		}
		values[key] = value
	}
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
	if values["Id"] != unitName || stale != "yes" && stale != "no" || pidErr != nil || jobErr != nil ||
		values["SubState"] == "" || strings.ContainsFunc(values["SubState"], asciiControl) {
		return unitState{}, ErrManagerOutput
	}
	state := unitState{
		load: values["LoadState"], active: values["ActiveState"], sub: values["SubState"],
		fragment: values["FragmentPath"], dropIns: values["DropInPaths"], kind: values["Type"],
		notifyAccess: values["NotifyAccess"], stale: stale == "yes", pid: pid, job: job,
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
	return state, nil
}

func (s unitState) absent() bool {
	return s.load == "not-found" && s.active == "inactive" && s.sub == "dead" &&
		s.fragment == "" && s.dropIns == "" && s.pid == 0 && s.job == 0
}

func (s unitState) owned(path string) bool {
	return s.load == "loaded" && s.fragment == path && s.dropIns == "" &&
		s.kind == "notify" && s.notifyAccess == "main"
}

func (s unitState) status() (string, error) {
	switch {
	case s.job != 0:
		return "pending", ErrPending
	case s.active == "failed":
		return "failed", ErrFailed
	case s.active == "active" && s.sub == "running" && s.pid != 0:
		return "running", nil
	case s.active == "inactive" && s.sub == "dead" && s.pid == 0:
		return "stopped", nil
	case s.active == "active", s.active == "inactive":
		return "", ErrManagerOutput
	default:
		return "pending", ErrPending
	}
}
