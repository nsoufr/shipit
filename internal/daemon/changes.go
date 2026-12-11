package daemon

import (
	"bufio"
	"context"
	"errors"
	"net"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const (
	// changeWaitMethod holds a request until the project may have changed.
	changeWaitMethod = "project.changes.wait"
	// changeWaitTimeout is how long the daemon holds a wait without a change.
	changeWaitTimeout = 25 * time.Second
	// maxChangeWaiters bounds the waits held across every connection. A
	// connection carries one request, so it holds at most one wait.
	maxChangeWaiters = 8

	codeWaitLimit errorCode = "wait_limit"
)

// ErrWaitLimit means the daemon already holds its maximum number of waits.
var ErrWaitLimit = errors.New("daemon change waits at limit")

// changeWaits admits a bounded number of waits. Each wakes on a store commit
// rather than polling the store.
type changeWaits struct {
	slots   chan struct{}
	timeout time.Duration
}

func newChangeWaits(timeout time.Duration) *changeWaits {
	return &changeWaits{slots: make(chan struct{}, maxChangeWaiters), timeout: timeout}
}

// WaitForChange holds the request until a committed event after after may
// concern owner, or until the daemon ends the wait about 25 seconds later.
// A nil after returns the current watermark at once.
func (c Client) WaitForChange(ctx context.Context, owner project.ID, after *uint64) (tracking.ChangeMark, error) {
	q := tracking.ChangeWait{ProjectID: owner, After: after}
	if !q.Valid() {
		return tracking.ChangeMark{}, tracking.ErrInvalid
	}
	return callTracking(ctx, c, changeWaitMethod, q, func(m tracking.ChangeMark) bool {
		if after == nil {
			return !m.Changed
		}
		return m.Changed || m.Watermark >= *after
	}, false)
}

// serveChangeWait holds one wait. It gives the connection's request slot
// back while it waits, so held waits never delay other calls, and ends when
// the client closes the connection or the daemon stops.
func serveChangeWait(ctx context.Context, conn *net.UnixConn, reader *bufio.Reader, resources *Resources, r request, release func()) {
	reply := response{Version: protocolVersion}
	reply.Result, reply.Error = resources.changes.serve(ctx, conn, reader, resources.local, r, release)
	_ = conn.SetWriteDeadline(time.Now().Add(ioTimeout))
	_ = writeTrackingReply(conn, reply, maxFrame)
}

func (w *changeWaits) serve(ctx context.Context, conn *net.UnixConn, reader *bufio.Reader, local *tracking.Local, r request, release func()) (any, errorCode) {
	var params tracking.ChangeWait
	if !decodeParams(r.Params, &params) {
		return nil, codeInvalidRequest
	}
	if !params.Valid() {
		return nil, codeInvalidInput
	}
	select {
	case w.slots <- struct{}{}:
		defer func() { <-w.slots }()
	default:
		return nil, codeWaitLimit
	}
	release()
	_ = conn.SetDeadline(time.Now().Add(w.timeout + ioTimeout))
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		// The client sends a single request. Anything more, or a closed
		// connection, ends the wait.
		_, _ = reader.ReadByte()
		cancel()
	}()
	return resultOrError(w.wait(ctx, local, params))
}

func (w *changeWaits) wait(ctx context.Context, local *tracking.Local, q tracking.ChangeWait) (tracking.ChangeMark, error) {
	if q.After == nil {
		head, err := local.EventWatermark()
		return tracking.ChangeMark{Watermark: head}, err
	}
	timer := time.NewTimer(w.timeout)
	defer timer.Stop()
	from := *q.After
	for {
		committed := local.Committed()
		mark, err := local.ProjectChanges(q.ProjectID, from)
		if err != nil || mark.Changed {
			return mark, err
		}
		// Later checks read only the events committed since this one.
		from = mark.Watermark
		select {
		case <-committed:
		case <-timer.C:
			return mark, nil
		case <-ctx.Done():
			return tracking.ChangeMark{}, ctx.Err()
		}
	}
}
