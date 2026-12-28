package daemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

const decisionReleaseClaim = "decision.release_claim"
const phaseReleaseClaim = "flow.release_claim"

const lsofTimeout = 10 * time.Second

type claimReleaseParams struct {
	taskRevisionParams
	tracking.ClaimReleaseInput
}

// ClaimReleaseReceipt contains the recorded release and the task committed
// with it. Refused carries the automatic check that found live processes
// when the caller did not confirm releasing anyway. Nothing was written then.
type ClaimReleaseReceipt struct {
	Task    tracking.Task          `json:"task,omitzero"`
	Release tracking.ClaimRelease  `json:"release,omitzero"`
	Refused *tracking.ProcessCheck `json:"refused,omitempty"`
}

// workspaceProcesses lists every process whose working directory is inside dir.
// Tests replace it to model platforms and failures.
var workspaceProcesses = func(dir string) ([]tracking.LiveProcess, error) {
	return scanWorkspaceProcesses(runtime.GOOS, dir)
}

func releaseClaim(local *tracking.Local, p claimReleaseParams) (ClaimReleaseReceipt, error) {
	var check tracking.ProcessCheck
	task, release, err := local.ReleaseInterruptedClaim(p.ProjectID, p.TaskID, p.Revision, p.ClaimReleaseInput,
		func(bundle tracking.RunResources) tracking.ProcessCheck {
			check = inspectWorkspace(bundle)
			return check
		})
	if errors.Is(err, tracking.ErrClaimProcessLive) {
		return ClaimReleaseReceipt{Refused: &check}, nil
	}
	return ClaimReleaseReceipt{Task: task, Release: release}, err
}

// inspectWorkspace is the automatic precondition check. The run recorded no
// process group or start time, so Shipit cannot match a PID to the original
// launch. It looks for any process whose working directory is inside the
// run's Shipit-owned directory and never signals a process. The check holds
// a bounded part of what listWorkspaceProcesses found, for display and for
// the record.
func inspectWorkspace(bundle tracking.RunResources) tracking.ProcessCheck {
	dir, processes, err := listWorkspaceProcesses(bundle)
	check := tracking.ProcessCheck{Outcome: tracking.ProcessCheckClear, Directory: dir}
	switch {
	case err != nil:
		check.Outcome = tracking.ProcessCheckUnavailable
	case len(processes) != 0:
		check.Outcome, check.Processes = tracking.ProcessCheckLive, boundedProcesses(processes)
	}
	return check
}

// listWorkspaceProcesses lists every process that works in the run's
// directory. What depends on one of them, such as a harness, is decided on
// the whole list.
func listWorkspaceProcesses(bundle tracking.RunResources) (string, []tracking.LiveProcess, error) {
	dir := describeResources(bundle).Directory
	if bundle.Main != "" {
		dir = bundle.Main
	}
	processes, err := workspaceProcesses(dir)
	return dir, processes, err
}

// boundedProcesses is what a check shows and records of a list.
func boundedProcesses(processes []tracking.LiveProcess) []tracking.LiveProcess {
	shown := slices.Clone(processes[:min(len(processes), tracking.MaxLiveProcesses)])
	for i, process := range shown {
		shown[i].Command = strings.ToValidUTF8(process.Command[:min(len(process.Command), 512)], "")
	}
	return shown
}

func scanWorkspaceProcesses(goos, dir string) ([]tracking.LiveProcess, error) {
	// Process working directories are reported with symbolic links resolved.
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	if goos == "linux" {
		return procWorkspaceProcesses("/proc", dir)
	}
	return lsofWorkspaceProcesses(dir, runLsof, sessionhost.ProcessCommands)
}

func procWorkspaceProcesses(root, dir string) ([]tracking.LiveProcess, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var found []tracking.LiveProcess
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		// Processes of other users, zombies and processes that exited
		// meanwhile have no readable working directory.
		process := filepath.Join(root, strconv.Itoa(pid))
		cwd, err := os.Readlink(filepath.Join(process, "cwd"))
		if err != nil || !withinDirectory(cwd, dir) {
			continue
		}
		cmdline, _ := os.ReadFile(filepath.Clean(filepath.Join(process, "cmdline")))
		found = appendLiveProcess(found, pid, strings.ReplaceAll(string(cmdline), "\x00", " "))
	}
	return found, nil
}

// lsofWorkspaceProcesses parses `lsof -F pcn` field output for the cwd
// descriptors of all processes visible to this user. lsof names the file
// that runs, which for a Claude installed by version is only its version, so
// the command lines of the processes found are added to it.
func lsofWorkspaceProcesses(dir string, run func() ([]byte, error), commands func() map[int]string) ([]tracking.LiveProcess, error) {
	output, err := run()
	if err != nil {
		return nil, err
	}
	var found []tracking.LiveProcess
	pid, command := 0, ""
	for line := range strings.Lines(string(output)) {
		line = strings.TrimSuffix(line, "\n")
		if line == "" {
			continue
		}
		switch value := line[1:]; line[0] {
		case 'p':
			pid, _ = strconv.Atoi(value)
			command = ""
		case 'c':
			command = value
		case 'n':
			if pid > 0 && withinDirectory(value, dir) {
				found = appendLiveProcess(found, pid, command)
			}
		}
	}
	if len(found) == 0 {
		return nil, nil
	}
	lines := commands()
	for i, process := range found {
		if line := lines[process.PID]; strings.Contains(line, process.Command) {
			found[i].Command = line
		} else {
			found[i].Command = strings.TrimSpace(process.Command + " " + line)
		}
	}
	return found, nil
}

func runLsof() ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), lsofTimeout)
	defer cancel()
	return exec.CommandContext(ctx, "lsof", "-n", "-P", "-w", "-d", "cwd", "-F", "pcn").Output()
}

func withinDirectory(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, dir+string(filepath.Separator))
}

func appendLiveProcess(found []tracking.LiveProcess, pid int, command string) []tracking.LiveProcess {
	if pid == os.Getpid() {
		return found
	}
	return append(found, tracking.LiveProcess{PID: pid, Command: strings.TrimSpace(command)})
}

// ReleaseInterruptedClaim records an operator's release of the capacity claim
// held by the task's interrupted run. When the daemon finds live
// processes in the run's workspace and input.ConfirmLive is false, it records
// nothing and returns the observation with tracking.ErrClaimProcessLive.
func (c Client) ReleaseInterruptedClaim(ctx context.Context, owner project.ID, task tracking.TaskID, revision uint64,
	input tracking.ClaimReleaseInput) (ClaimReleaseReceipt, error) {
	scope := taskScope{projectScope{owner}, task}
	if !owner.Valid() || task == "" && revision != 0 || task != "" && (!scope.valid() || revision == 0) || !input.Valid() {
		return ClaimReleaseReceipt{}, tracking.ErrInvalid
	}
	valid := func(r ClaimReleaseReceipt) bool {
		if r.Refused != nil {
			return r.Task.ID == "" && r.Release.RunID == "" && r.Refused.Valid() && r.Refused.Outcome == tracking.ProcessCheckLive
		}
		release := r.Release
		return (task == "" && r.Task.ID == "" || scope.matches(r.Task)) && release.Valid() && release.ProjectID == owner && release.TaskID == task &&
			release.RunID == input.RunID && release.Actor == input.Actor && release.Note == input.Note &&
			release.ReviewedRevision == revision && r.Task.Revision >= release.TaskRevision
	}
	method := decisionReleaseClaim
	if task == "" {
		method = phaseReleaseClaim
	}
	receipt, err := callTracking(ctx, c, method, claimReleaseParams{taskRevisionParams{scope, revision}, input}, valid, true)
	if err == nil && receipt.Refused != nil {
		err = tracking.ErrClaimProcessLive
	}
	return receipt, err
}
