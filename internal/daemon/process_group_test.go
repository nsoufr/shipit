package daemon

import (
	"errors"
	"os"
	"os/exec"
	"reflect"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/tracking"
	"golang.org/x/sys/unix"
)

// TestMain shortens the descendant exit bound before any test goroutine
// starts. Occupied-group fixtures outlive it, and the production bound is
// checked separately.
var productionGroupWait = defaultGroupWait

func TestMain(m *testing.M) {
	defaultGroupWait.budget = 300 * time.Millisecond
	os.Exit(m.Run())
}

type fakeGroupProbe struct {
	results []error
	pids    []int
	slept   []time.Duration
}

func (f *fakeGroupProbe) wait(budget time.Duration) groupWait {
	return groupWait{
		probe: func(pid int) error {
			f.pids = append(f.pids, pid)
			err := f.results[0]
			if len(f.results) > 1 {
				f.results = f.results[1:]
			}
			return err
		},
		sleep:    func(d time.Duration) { f.slept = append(f.slept, d) },
		budget:   budget,
		interval: 10 * time.Millisecond,
	}
}

func TestGroupWaitConfirmsAnAbsentGroupWithoutSleeping(t *testing.T) {
	probe := &fakeGroupProbe{results: []error{unix.ESRCH}}
	if !probe.wait(50 * time.Millisecond).gone(41) {
		t.Fatal("absent group was not confirmed")
	}
	if !reflect.DeepEqual(probe.pids, []int{41}) || len(probe.slept) != 0 {
		t.Fatalf("pids=%v slept=%v", probe.pids, probe.slept)
	}
}

func TestGroupWaitConfirmsAGroupWhoseDescendantsFinishExiting(t *testing.T) {
	// Stdio MCP servers started by a harness can still be exiting when the
	// direct child is reaped. The group must be probed again, never signaled.
	probe := &fakeGroupProbe{results: []error{nil, unix.EPERM, unix.ESRCH}}
	if !probe.wait(50 * time.Millisecond).gone(42) {
		t.Fatal("group that emptied within the budget was not confirmed")
	}
	if !reflect.DeepEqual(probe.pids, []int{42, 42, 42}) {
		t.Fatalf("pids=%v", probe.pids)
	}
	if !reflect.DeepEqual(probe.slept, []time.Duration{10 * time.Millisecond, 10 * time.Millisecond}) {
		t.Fatalf("slept=%v", probe.slept)
	}
}

func TestGroupWaitLeavesAnOccupiedGroupUncertainAfterTheBudget(t *testing.T) {
	probe := &fakeGroupProbe{results: []error{nil}}
	if probe.wait(30 * time.Millisecond).gone(43) {
		t.Fatal("occupied group was confirmed")
	}
	if len(probe.pids) != 4 || len(probe.slept) != 3 {
		t.Fatalf("pids=%v slept=%v", probe.pids, probe.slept)
	}
}

func TestGroupWaitLeavesAnUnqueryableGroupUncertain(t *testing.T) {
	probe := &fakeGroupProbe{results: []error{errors.New("unqueryable")}}
	if probe.wait(0).gone(44) {
		t.Fatal("unqueryable group was confirmed")
	}
	if len(probe.pids) != 1 || len(probe.slept) != 0 {
		t.Fatalf("pids=%v slept=%v", probe.pids, probe.slept)
	}
}

func TestGroupWaitWithoutAPositiveIntervalProbesOnce(t *testing.T) {
	probe := &fakeGroupProbe{results: []error{nil}}
	wait := probe.wait(time.Second)
	wait.interval = 0
	if wait.gone(45) {
		t.Fatal("occupied group was confirmed")
	}
	if len(probe.pids) != 1 || len(probe.slept) != 0 {
		t.Fatalf("pids=%v slept=%v", probe.pids, probe.slept)
	}
}

func TestDefaultGroupWaitProbesARealExitedGroup(t *testing.T) {
	cmd := exec.Command("/bin/true")
	cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true}
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if !defaultGroupWait.gone(cmd.Process.Pid) {
		t.Fatal("exited private group was not confirmed")
	}
	if productionGroupWait.budget != 5*time.Second || productionGroupWait.interval != 50*time.Millisecond {
		t.Fatalf("production bounds changed: %+v", productionGroupWait)
	}
}

// Regression for the first native macOS run: the harness exits successfully
// while a same-group descendant (a stdio MCP server) is still shutting down.
func TestNativeWaitConfirmsADescendantThatExitsShortlyAfterTheChild(t *testing.T) {
	leader := exec.CommandContext(t.Context(), "/bin/cat")
	leader.SysProcAttr = &unix.SysProcAttr{Setpgid: true}
	leaderGate, err := leader.StdinPipe()
	resourceOK(t, err)
	resourceOK(t, leader.Start())
	leaderPID := leader.Process.Pid
	exited := make(chan bool, 1)
	go func() {
		state, code := waitNativeChild(leader)
		exited <- state == tracking.NativeExited && code != nil && *code == 0
	}()
	t.Cleanup(func() { _ = leaderGate.Close() })

	sibling := exec.CommandContext(t.Context(), "/bin/cat")
	sibling.SysProcAttr = &unix.SysProcAttr{Setpgid: true, Pgid: leaderPID}
	siblingGate, err := sibling.StdinPipe()
	resourceOK(t, err)
	resourceOK(t, sibling.Start())
	reaped := false
	defer func() {
		_ = siblingGate.Close()
		if !reaped {
			_ = sibling.Wait()
		}
	}()

	resourceOK(t, leaderGate.Close())
	deadline := time.NewTimer(200 * time.Millisecond)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for !errors.Is(unix.Kill(leaderPID, 0), unix.ESRCH) {
		select {
		case <-deadline.C:
			t.Fatal("private process leader was not reaped")
		case <-tick.C:
		}
	}
	resourceOK(t, unix.Kill(-leaderPID, 0))
	select {
	case <-exited:
		t.Fatal("private process group settled while a same-group process was alive")
	case <-time.After(30 * time.Millisecond):
	}
	resourceOK(t, siblingGate.Close())
	err = sibling.Wait()
	reaped = true
	resourceOK(t, err)
	if !<-exited {
		t.Fatal("briefly lingering same-group process left ownership uncertain")
	}
}
