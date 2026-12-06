package service

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// The limit is exclusive in XNU's BSD PID allocator.
	macPIDLimit         = 99999
	launchdListingLimit = 256 << 10
)

type launchdManager struct {
	launchctl func(context.Context) *exec.Cmd
	domain    string
	agentPath string
}

func (m launchdManager) call(ctx context.Context, timeout time.Duration, args ...string) managerRun {
	limit := outputLimit
	if len(args) == 1 && args[0] == "list" {
		limit = launchdListingLimit
	}
	return runManagerCommand(ctx, timeout, limit, func(call context.Context) *exec.Cmd {
		cmd := m.launchctl(call)
		cmd.Args = append(cmd.Args, args...)
		return cmd
	}, os.Pipe)
}

func (m launchdManager) session(ctx context.Context, uid int) error {
	user := m.call(ctx, queryTimeout, "manageruid")
	if err := launchdQueryError(user.err); err != nil {
		return err
	}
	raw := strings.TrimSuffix(user.stdout, "\n")
	observed, err := strconv.ParseUint(raw, 10, 32)
	if err != nil || strconv.FormatUint(observed, 10) != raw {
		return ErrManagerOutput
	}
	if raw != strconv.Itoa(uid) {
		return ErrManagerUnavailable
	}
	session := m.call(ctx, queryTimeout, "managername")
	if err := launchdQueryError(session.err); err != nil {
		return err
	}
	name := strings.TrimSuffix(session.stdout, "\n")
	if name == "" || !utf8.ValidString(name) || strings.ContainsFunc(name, asciiControl) {
		return ErrManagerOutput
	}
	if name != "Aqua" {
		return ErrManagerUnavailable
	}
	return nil
}

func launchdQueryError(err error) error {
	if commandRejected(err) {
		return ErrManagerUnavailable
	}
	return err
}

func (m launchdManager) observe(ctx context.Context, agent launchAgent) (launchdJob, error) {
	result := m.call(ctx, queryTimeout, "list", launchdLabel)
	switch {
	case result.err == nil:
		return parseLaunchdJob(result.stdout, agent)
	case commandRejected(result.err):
		// A targeted legacy query can fail for multiple reasons. Only a
		// successful, valid listing can establish that the label is absent.
		all := m.call(ctx, queryTimeout, "list")
		if err := launchdQueryError(all.err); err != nil {
			return launchdJob{}, err
		}
		return launchdJob{}, absentFromLaunchd(all.stdout)
	default:
		return launchdJob{}, result.err
	}
}

func (m launchdManager) change(ctx context.Context, args ...string) (bool, error) {
	run := m.call(ctx, jobTimeout, args...)
	dispatched, err := managerChangeResult(run)
	if commandRejected(err) {
		err = ErrManagerCommand
	}
	return dispatched, err
}

func absentFromLaunchd(out string) error {
	if !utf8.ValidString(out) {
		return ErrManagerOutput
	}
	header, lines, _ := strings.Cut(strings.TrimSuffix(out, "\n"), "\n")
	if !slices.Equal(strings.Fields(header), []string{"PID", "Status", "Label"}) {
		return ErrManagerOutput
	}
	found := false
	for line := range strings.SplitSeq(lines, "\n") {
		if lines == "" {
			break
		}
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[0] != "-" && !validLaunchdPID(fields[0]) ||
			fields[1] != "-" && !validLaunchdNumber(fields[1]) || strings.ContainsFunc(fields[2], asciiControl) {
			return ErrManagerOutput
		}
		if fields[2] == launchdLabel {
			if found {
				return ErrManagerOutput
			}
			found = true
		}
	}
	if found {
		return ErrManagerCommand
	}
	return nil
}

type launchdJob struct {
	registered bool
	pid        int
	failed     bool
}

func (j launchdJob) inactiveStatus() (string, error) {
	if j.failed {
		return "failed", ErrFailed
	}
	return "stopped", nil
}

// Parse only the legacy single-job format. Reject malformed, duplicate and
// unexpected fields before attributing a live job to the managed definition.
func parseLaunchdJob(out string, agent launchAgent) (launchdJob, error) {
	if !utf8.ValidString(out) {
		return launchdJob{}, ErrManagerOutput
	}
	out, open := strings.CutPrefix(strings.TrimSpace(out), "{\n")
	out, close := strings.CutSuffix(out, "\n};")
	if !open || !close {
		return launchdJob{}, ErrManagerOutput
	}
	values := make(map[string]string)
	var args []string
	inArgs := false
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if inArgs {
			if line == ");" {
				inArgs = false
				continue
			}
			arg, ok := legacyArgument(line)
			if !ok {
				return launchdJob{}, ErrManagerOutput
			}
			args = append(args, arg)
			continue
		}
		key, val, ok := strings.Cut(line, " = ")
		_, duplicate := values[key]
		if !ok || duplicate {
			return launchdJob{}, ErrManagerOutput
		}
		values[key] = val
		switch key {
		case `"ProgramArguments"`:
			if val != "(" {
				return launchdJob{}, ErrManagerOutput
			}
			inArgs = true
		case `"Label"`, `"Program"`, `"LimitLoadToSessionType"`:
			if _, ok := legacyArgument(val); !ok {
				return launchdJob{}, ErrManagerOutput
			}
		case `"PID"`:
			if !strings.HasSuffix(val, ";") || !validLaunchdPID(strings.TrimSuffix(val, ";")) {
				return launchdJob{}, ErrManagerOutput
			}
		case `"LastExitStatus"`, `"TimeOut"`:
			if !strings.HasSuffix(val, ";") || !validLaunchdNumber(strings.TrimSuffix(val, ";")) {
				return launchdJob{}, ErrManagerOutput
			}
		case `"EnableTransactions"`, `"OnDemand"`:
			if val != "true;" && val != "false;" {
				return launchdJob{}, ErrManagerOutput
			}
		default:
			return launchdJob{}, ErrManagerOutput
		}
	}
	if inArgs || values[`"Label"`] != `"`+launchdLabel+`";` || values[`"LastExitStatus"`] == "" {
		return launchdJob{}, ErrManagerOutput
	}
	if agent.identity == "" || values[`"Program"`] != `"`+agent.arguments[0]+`";` || !slices.Equal(args, agent.arguments) ||
		values[`"LimitLoadToSessionType"`] != `"Aqua";` || values[`"OnDemand"`] == "false;" {
		return launchdJob{}, ErrConflict
	}
	pid, _ := strconv.Atoi(strings.TrimSuffix(values[`"PID"`], ";"))
	return launchdJob{registered: true, pid: pid, failed: pid == 0 && values[`"LastExitStatus"`] != "0;"}, nil
}

func legacyArgument(line string) (string, bool) {
	if len(line) < 3 || line[0] != '"' || !strings.HasSuffix(line, `";`) {
		return "", false
	}
	value := line[1 : len(line)-2]
	return value, !strings.ContainsAny(value, "\"\\") && !strings.ContainsFunc(value, asciiControl)
}

func validLaunchdPID(value string) bool {
	pid, err := strconv.Atoi(value)
	return err == nil && pid > 1 && pid < macPIDLimit && strconv.Itoa(pid) == value
}

func validLaunchdNumber(value string) bool {
	n, err := strconv.ParseInt(value, 10, 32)
	return err == nil && strconv.FormatInt(n, 10) == value
}
