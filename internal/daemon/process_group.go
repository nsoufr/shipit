package daemon

import (
	"errors"
	"time"

	"golang.org/x/sys/unix"
)

// groupWait establishes that a reaped child's original private process group
// is absent. Descendants such as stdio MCP servers started by a harness can
// still be exiting when the direct child is reaped, so the group is probed
// again within a short bound. It only probes with signal 0 and never signals
// the numeric group after Wait. ESRCH is the only proof of absence: a group
// that stays occupied, cannot be queried, or is reused by an unrelated process
// remains uncertain.
type groupWait struct {
	probe    func(pid int) error
	sleep    func(time.Duration)
	budget   time.Duration
	interval time.Duration
}

const (
	groupExitBudget   = 5 * time.Second
	groupPollInterval = 50 * time.Millisecond
)

var defaultGroupWait = groupWait{
	probe:    func(pid int) error { return unix.Kill(-pid, 0) },
	sleep:    time.Sleep,
	budget:   groupExitBudget,
	interval: groupPollInterval,
}

func (g groupWait) gone(pid int) bool {
	for waited := time.Duration(0); ; waited += g.interval {
		err := g.probe(pid)
		switch {
		case errors.Is(err, unix.ESRCH):
			return true
		case err != nil && !errors.Is(err, unix.EPERM), waited >= g.budget, g.interval <= 0:
			return false
		}
		g.sleep(g.interval)
	}
}
