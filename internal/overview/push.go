package overview

import (
	"context"
	"errors"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

// changeWaiter is a daemon that holds a request until a project may have
// changed. Older daemons answer the wait with an unknown method.
type changeWaiter interface {
	WaitForChange(context.Context, project.ID, *uint64) (tracking.ChangeMark, error)
}

// push keeps one daemon change wait open for the open project, so that a
// change made by another client shows without waiting for the 5-second
// refresh. The refresh still runs and is all an older daemon gets.
type push struct {
	owner project.ID
	// gen identifies the latest wait; replies to earlier waits are dropped.
	gen    uint64
	cancel context.CancelFunc
	// held is set while a wait is outstanding.
	held bool
	// mark is the last watermark the daemon reported, nil until primed.
	mark *uint64
	// off is set when the daemon lacks the wait.
	off      bool
	failures int
	// dirty is a change not yet reloaded: at most one reload is queued.
	dirty bool
	// refreshing is the detail generation of a quiet detail reload in flight.
	refreshing uint64
}

// changed is the reply to one wait.
type changed struct {
	gen  uint64
	mark tracking.ChangeMark
	err  error
}

// rewait retries a failed wait after its backoff.
type rewait struct{ gen uint64 }

// due is the retry message once the backoff has passed.
func (r rewait) due(time.Time) tea.Msg { return r }

// watch keeps one wait open for the open project. A new project primes a
// new watermark; the picker holds no wait.
func (m *Model) watch() tea.Cmd {
	if owner := m.selection.owner; owner != m.push.owner {
		m.stopWatch()
		m.push.owner, m.push.mark, m.push.failures, m.push.off, m.push.dirty = owner, nil, 0, false, false
	}
	if _, ok := m.reader.(changeWaiter); !ok || m.push.owner == "" || m.push.off || m.push.held {
		return nil
	}
	return m.waitCmd()
}

// stopWatch cancels the outstanding wait and ignores its reply.
func (m *Model) stopWatch() {
	if m.push.cancel != nil {
		m.push.cancel()
	}
	m.push.gen++
	m.push.cancel, m.push.held = nil, false
}

func (m *Model) waitCmd() tea.Cmd {
	m.stopWatch()
	waiter := m.reader.(changeWaiter)
	gen, owner, after := m.push.gen, m.push.owner, m.push.mark
	ctx, cancel := context.WithCancel(m.ctx)
	m.push.cancel, m.push.held = cancel, true
	return func() tea.Msg {
		defer cancel()
		mark, err := waiter.WaitForChange(ctx, owner, after)
		return changed{gen, mark, err}
	}
}

// acceptChange records the daemon's watermark, queues a reload for a change
// and opens the next wait. A daemon without the wait leaves the 5-second
// refresh; any other failure retries with backoff.
func (m *Model) acceptChange(msg changed) tea.Cmd {
	if msg.gen != m.push.gen {
		return nil
	}
	m.push.held = false
	switch {
	case errors.Is(msg.err, daemon.ErrUnknownMethod), errors.Is(msg.err, daemon.ErrVersion):
		m.push.off = true
		return nil
	case msg.err != nil:
		m.push.failures++
		return tea.Tick(backoff(m.push.failures), rewait{m.push.gen}.due)
	}
	primed := m.push.mark != nil
	m.push.failures, m.push.mark = 0, &msg.mark.Watermark
	if primed && msg.mark.Changed {
		m.push.dirty = true
	}
	return m.waitCmd()
}

func (m *Model) acceptRewait(msg rewait) tea.Cmd {
	if msg.gen != m.push.gen || m.push.held {
		return nil
	}
	return m.waitCmd()
}

// backoff is the delay before the nth consecutive failed wait is retried:
// 5 seconds, doubling up to a minute.
func backoff(failures int) time.Duration {
	return min(time.Minute, 5*time.Second<<min(failures-1, 4))
}

// flush starts the queued reload: the board, and the open task view in
// place. It waits while a reload is in flight and while the person types
// or reviews an action, and starts once that input closes.
func (m *Model) flush() tea.Cmd {
	if !m.push.dirty || m.holding() || m.inFlight {
		return nil
	}
	if len(m.details) != 0 && (m.detail().loading || m.push.refreshing == m.generation) {
		return nil
	}
	m.push.dirty = false
	load := m.reload()
	if len(m.details) == 0 {
		return load
	}
	return tea.Batch(load, m.refreshDetail())
}

// holding reports open input: the search, the Move card picker, or an
// action being chosen, reviewed, typed or run.
func (m *Model) holding() bool {
	if m.searching || m.menu != nil || m.move != nil {
		return true
	}
	if len(m.details) == 0 {
		return false
	}
	d := m.detail()
	return d.confirmation != nil || d.busy
}
