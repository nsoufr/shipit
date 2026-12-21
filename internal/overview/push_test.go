package overview

import (
	"context"
	"errors"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

type waitCall struct {
	owner project.ID
	after *uint64
	ctx   context.Context
}

// waiter holds every wait until it is canceled. Tests deliver the daemon's
// replies as messages.
type waiter struct {
	mu    sync.Mutex
	calls []waitCall
}

func (w *waiter) WaitForChange(ctx context.Context, owner project.ID, after *uint64) (tracking.ChangeMark, error) {
	w.mu.Lock()
	w.calls = append(w.calls, waitCall{owner, after, ctx})
	w.mu.Unlock()
	<-ctx.Done()
	return tracking.ChangeMark{}, ctx.Err()
}

// call returns the nth wait the model opened.
func (w *waiter) call(t *testing.T, n int) waitCall {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		w.mu.Lock()
		if len(w.calls) > n {
			call := w.calls[n]
			w.mu.Unlock()
			return call
		}
		w.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("wait %d was never opened", n)
		}
		time.Sleep(time.Millisecond)
	}
}

func (w *waiter) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.calls)
}

type pushReader struct {
	fakeReader
	*waiter
}

// settle runs cmd and returns the messages that arrive promptly. Held waits
// and ticks are left pending.
func settle(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	select {
	case msg := <-done:
		if batch, ok := msg.(tea.BatchMsg); ok {
			var msgs []tea.Msg
			for _, c := range batch {
				msgs = append(msgs, settle(c)...)
			}
			return msgs
		}
		return []tea.Msg{msg}
	case <-time.After(50 * time.Millisecond):
		return nil
	}
}

// feed applies every message and returns the commands they produced.
func feed(m *Model, msgs []tea.Msg) tea.Cmd {
	var cmds []tea.Cmd
	for _, msg := range msgs {
		_, cmd := m.Update(msg)
		cmds = append(cmds, cmd)
	}
	return tea.Batch(cmds...)
}

func deliver(m *Model, mark tracking.ChangeMark, err error) tea.Cmd {
	_, cmd := m.Update(changed{m.push.gen, mark, err})
	return cmd
}

func count[T any](msgs []tea.Msg) int {
	n := 0
	for _, msg := range msgs {
		if _, ok := msg.(T); ok {
			n++
		}
	}
	return n
}

func boardFixture(title *string, loads *int) fakeReader {
	// The Overview tab of a flowless reader reads every phase at once.
	var mu sync.Mutex
	return fakeReader{
		board: func(_ context.Context, q tracking.OverviewRequest) (tracking.OverviewSnapshot, error) {
			mu.Lock()
			defer mu.Unlock()
			*loads++
			return tracking.OverviewSnapshot{OverviewRequest: q, Name: "Fixture",
				Cards: []tracking.OverviewCard{{TaskID: "one", Title: *title, Status: tracking.StatusQueued}}}, nil
		},
		projects: func(context.Context, tracking.PageRequest) (tracking.Page[tracking.Project], error) {
			return tracking.Page[tracking.Project]{Items: []tracking.Project{{ID: owner, Name: "Fixture"}, {ID: another, Name: "Another"}}}, nil
		},
	}
}

// primed opens a board model and answers its first wait with watermark 7.
func primed(t *testing.T, reader Reader, w *waiter) *Model {
	t.Helper()
	m := New(t.Context(), reader, owner, false)
	m.selection.phase = 1
	feed(m, settle(m.Init()))
	if call := w.call(t, 0); call.owner != owner || call.after != nil {
		t.Fatalf("first wait %+v did not ask for the current watermark", call)
	}
	settle(deliver(m, tracking.ChangeMark{Watermark: 7}, nil))
	if call := w.call(t, 1); call.after == nil || *call.after != 7 {
		t.Fatalf("second wait %+v did not continue from the primed watermark", call)
	}
	return m
}

func TestPushReloadsTheBoardOnAChange(t *testing.T) {
	title, loads := "Before", 0
	w := &waiter{}
	m := primed(t, pushReader{boardFixture(&title, &loads), w}, w)
	// Priming reloads nothing.
	equal(t, loads, 1)
	title = "After"
	msgs := settle(deliver(m, tracking.ChangeMark{Watermark: 9, Changed: true}, nil))
	equal(t, count[loaded](msgs), 1)
	feed(m, msgs)
	contains(t, plainView(m), "After")
	if call := w.call(t, 2); *call.after != 9 {
		t.Fatalf("wait after a change = %d", *call.after)
	}
	if w.call(t, 1).ctx.Err() == nil {
		t.Fatal("an answered wait was left open")
	}
	// A wait that ended without a change only moves the watermark.
	msgs = settle(deliver(m, tracking.ChangeMark{Watermark: 12}, nil))
	equal(t, count[loaded](msgs), 0)
	if call := w.call(t, 3); *call.after != 12 {
		t.Fatalf("wait after a timeout = %d", *call.after)
	}
	// A reply to an earlier wait is ignored.
	_, cmd := m.Update(changed{m.push.gen - 1, tracking.ChangeMark{Watermark: 20, Changed: true}, nil})
	if cmd != nil || m.push.dirty || w.count() != 4 {
		t.Fatal("a stale wait reply was used")
	}
	equal(t, loads, 2)
}

func TestPushCoalescesBursts(t *testing.T) {
	title, loads := "One", 0
	w := &waiter{}
	m := primed(t, pushReader{boardFixture(&title, &loads), w}, w)
	first := settle(deliver(m, tracking.ChangeMark{Watermark: 8, Changed: true}, nil))
	equal(t, count[loaded](first), 1)
	// More changes while that reload is in flight queue one more reload.
	for mark := uint64(9); mark < 12; mark++ {
		if msgs := settle(deliver(m, tracking.ChangeMark{Watermark: mark, Changed: true}, nil)); count[loaded](msgs) != 0 {
			t.Fatal("a reload started while another was in flight")
		}
	}
	title = "Latest"
	queued := settle(feed(m, first))
	equal(t, count[loaded](queued), 1)
	if rest := settle(feed(m, queued)); count[loaded](rest) != 0 {
		t.Fatal("a burst reloaded more than once after the reload in flight")
	}
	contains(t, plainView(m), "Latest")
	equal(t, loads, 3)
}

type pushDetails struct {
	*interactionFixture
	*waiter
	loads int
}

func (p *pushDetails) Overview(_ context.Context, q tracking.OverviewRequest) (tracking.OverviewSnapshot, error) {
	p.loads++
	return tracking.OverviewSnapshot{OverviewRequest: q, Name: "Fixture project",
		Cards: []tracking.OverviewCard{{TaskID: p.value.ID, Title: p.value.Title, Status: p.value.Status}}}, nil
}

func (p *pushDetails) Flow(context.Context, project.ID, string) (tracking.FlowView, error) {
	return tracking.FlowView{ProjectID: owner, Definition: flow.Default()}, nil
}

// openPushDetails opens the fixture task's Summary with a primed wait.
func openPushDetails(t *testing.T) (*Model, *pushDetails) {
	t.Helper()
	p := &pushDetails{interactionFixture: newInteractionFixture(t), waiter: &waiter{}}
	m := New(t.Context(), p, owner, false)
	m.width, m.height = 120, 24
	feed(m, settle(m.Init()))
	feed(m, settle(m.openDetail(detailLocation{owner: owner, task: p.value.ID})))
	fixedClock(m)
	w := p.waiter
	w.call(t, 0)
	settle(deliver(m, tracking.ChangeMark{Watermark: 3}, nil))
	w.call(t, 1)
	return m, p
}

func TestPushReloadsOpenDetailsInPlace(t *testing.T) {
	m, p := openPushDetails(t)
	contains(t, visible(m), "Original task")
	// Collapse one section, move to the next and scroll.
	key(m, tea.KeySpace, 0)
	key(m, tea.KeyDown, 0)
	d := m.detail()
	d.scroll, d.free = 1, true
	index, folds := d.index, maps.Clone(m.folds)
	if len(folds) == 0 || index != 1 {
		t.Fatalf("fixture state: index %d folds %v", index, folds)
	}
	p.value.Title, p.value.Revision = "Renamed by another client", 5
	cmd := deliver(m, tracking.ChangeMark{Watermark: 4, Changed: true}, nil)
	// The view keeps the loaded records while the reload runs.
	if d.loading || strings.Contains(visible(m), "Loading current evidence") {
		t.Fatal("a push reload blanked the task view")
	}
	msgs := settle(cmd)
	equal(t, count[detailLoaded](msgs), 1)
	equal(t, count[loaded](msgs), 1)
	feed(m, msgs)
	d = m.detail()
	contains(t, visible(m), "Renamed by another client")
	if d.panel != summary || d.index != index || d.scroll != 1 || !d.free || !maps.Equal(m.folds, folds) || m.push.refreshing != 0 {
		t.Fatalf("reload lost the view: panel %d index %d scroll %d folds %v", d.panel, d.index, d.scroll, m.folds)
	}
	// Another tab reloads in place too.
	feed(m, settle(key(m, tea.KeyTab, 0)))
	equal(t, m.detail().panel, comments)
	requests := len(p.requests)
	feed(m, settle(deliver(m, tracking.ChangeMark{Watermark: 5, Changed: true}, nil)))
	if m.detail().panel != comments || len(p.requests) != requests+1 {
		t.Fatalf("comments were not reloaded in place: panel %d requests %d", m.detail().panel, len(p.requests))
	}
}

func TestPushQueuesReloadWhileTaskTabIsLoading(t *testing.T) {
	m, p := openPushDetails(t)
	tab := key(m, tea.KeyTab, 0)
	if !m.detail().loading {
		t.Fatal("the tab read did not start")
	}
	p.value.Title = "Changed while tab was loading"
	msgs := settle(deliver(m, tracking.ChangeMark{Watermark: 4, Changed: true}, nil))
	if !m.push.dirty || count[loaded](msgs) != 0 || count[detailLoaded](msgs) != 0 {
		t.Fatalf("push started a concurrent task reload: %v", msgs)
	}
	queued := feed(m, settle(tab))
	msgs = settle(queued)
	equal(t, count[loaded](msgs), 1)
	equal(t, count[detailLoaded](msgs), 1)
	feed(m, msgs)
	equal(t, m.detail().panel, comments)
	contains(t, visible(m), "Changed while tab was loading")
}

func TestPushWaitsForInputToClose(t *testing.T) {
	title, loads := "Typed", 0
	w := &waiter{}
	m := primed(t, pushReader{boardFixture(&title, &loads), w}, w)
	shiftF(m)
	if msgs := settle(deliver(m, tracking.ChangeMark{Watermark: 8, Changed: true}, nil)); count[loaded](msgs) != 0 {
		t.Fatal("a change reloaded the board during a search")
	}
	if _, cmd := m.Update(tea.KeyPressMsg{Code: 'z', Text: "z"}); count[loaded](settle(cmd)) != 0 {
		t.Fatal("typing started the deferred reload")
	}
	msgs := settle(key(m, tea.KeyEnter, 0))
	equal(t, count[loaded](msgs), 1)
	equal(t, m.query, "z")

	// An action under review holds the task view's reload until it closes.
	m, p := openPushDetails(t)
	key(m, 'a', 0)
	if m.detail().confirmation == nil {
		t.Fatal("fixture action list did not open")
	}
	loads = p.loads
	if msgs := settle(deliver(m, tracking.ChangeMark{Watermark: 4, Changed: true}, nil)); len(msgs) != 0 {
		t.Fatalf("a change reloaded during an action review: %v", msgs)
	}
	msgs = settle(key(m, tea.KeyEscape, 0))
	equal(t, count[detailLoaded](msgs), 1)
	equal(t, count[loaded](msgs), 1)
	equal(t, p.loads, loads+1)
}

func TestPushFollowsTheOpenProject(t *testing.T) {
	title, loads := "Mine", 0
	w := &waiter{}
	m := primed(t, pushReader{boardFixture(&title, &loads), w}, w)
	held := w.call(t, 1)
	stale := m.push.gen
	// The picker holds no wait.
	feed(m, settle(key(m, 'p', 0)))
	if held.ctx.Err() == nil || w.count() != 2 {
		t.Fatal("choosing a project kept the wait open")
	}
	if _, cmd := m.Update(changed{stale, tracking.ChangeMark{Watermark: 9, Changed: true}, nil}); cmd != nil {
		t.Fatal("a reply for the previous project was used")
	}
	key(m, tea.KeyDown, 0)
	feed(m, settle(key(m, tea.KeyEnter, 0)))
	if call := w.call(t, 2); call.owner != another || call.after != nil {
		t.Fatalf("the next project's wait = %+v", call)
	}
	// A resumed overview opens a fresh wait from the same watermark.
	settle(deliver(m, tracking.ChangeMark{Watermark: 30}, nil))
	m.resume = func() tea.Msg { return nil }
	settle(m.Init())
	if call := w.call(t, 4); call.owner != another || *call.after != 30 || w.call(t, 3).ctx.Err() == nil {
		t.Fatalf("resumed wait = %+v", call)
	}
}

func TestPushFallsBackToPolling(t *testing.T) {
	title, loads := "Polled", 0
	// A reader that cannot wait only polls.
	m := New(t.Context(), boardFixture(&title, &loads), owner, false)
	m.selection.phase = 1
	feed(m, settle(m.Init()))
	if m.push.held {
		t.Fatal("a reader without waits held one")
	}
	// An older daemon answers with an unknown method.
	for _, old := range []error{daemon.ErrUnknownMethod, daemon.ErrVersion} {
		w := &waiter{}
		m = primed(t, pushReader{boardFixture(&title, &loads), w}, w)
		if cmd := deliver(m, tracking.ChangeMark{}, old); cmd != nil || !m.push.off || m.watch() != nil {
			t.Fatalf("%v did not leave polling", old)
		}
		_, cmd := m.Update(refreshTick{})
		if count[loaded](settle(cmd)) != 1 {
			t.Fatal("the 5-second refresh stopped")
		}
	}
	// A failed wait retries after a backoff.
	w := &waiter{}
	m = primed(t, pushReader{boardFixture(&title, &loads), w}, w)
	if msgs := settle(deliver(m, tracking.ChangeMark{}, daemon.ErrUnavailable)); len(msgs) != 0 || m.push.failures != 1 || m.push.held {
		t.Fatalf("failed wait: %v failures %d", msgs, m.push.failures)
	}
	if due := (rewait{m.push.gen}).due(time.Time{}); due != (rewait{m.push.gen}) {
		t.Fatalf("backoff delivers %v", due)
	}
	if _, cmd := m.Update(rewait{m.push.gen - 1}); cmd != nil {
		t.Fatal("a stale retry opened a wait")
	}
	_, cmd := m.Update(rewait{m.push.gen})
	settle(cmd)
	if call := w.call(t, 2); *call.after != 7 {
		t.Fatalf("retry = %+v", call)
	}
	if _, cmd := m.Update(rewait{m.push.gen}); cmd != nil {
		t.Fatal("a retry opened a second wait")
	}
	settle(deliver(m, tracking.ChangeMark{}, errors.New("timeout")))
	equal(t, m.push.failures, 2)
	settle(deliver(m, tracking.ChangeMark{}, nil))
	if m.push.failures != 0 {
		t.Fatal("a successful wait kept the backoff")
	}
	for failures, want := range map[int]time.Duration{1: 5 * time.Second, 2: 10 * time.Second, 3: 20 * time.Second,
		4: 40 * time.Second, 5: time.Minute, 50: time.Minute} {
		equal(t, backoff(failures), want)
	}
}

func TestPushShowsDaemonRunStartAndFinishInOpenTask(t *testing.T) {
	m, p := openPushDetails(t)
	m.height = 36
	active := tracking.RunID("run_fixture")
	p.status.History = []tracking.RunID{active}
	p.status.CandidateDetails = map[tracking.RunID]tracking.NativeCandidateDetails{
		active: {Adapter: "codex", Phase: p.value.Phase, StartedAt: fakeNow.Add(-2 * time.Minute), State: tracking.DaemonRunRunning},
	}
	feed(m, settle(deliver(m, tracking.ChangeMark{Watermark: 4, Changed: true}, nil)))
	screen := visible(m)
	contains(t, screen, "1 daemon run running")
	contains(t, screen, "● Codex · running · 2m ago")
	drain(m, m.showTab(m.detail(), talks))
	contains(t, visible(m), "Codex · running · run run_fixture")
	equal(t, m.detail().itemCount(), 0)

	p.status.CandidateDetails[active] = tracking.NativeCandidateDetails{
		Adapter: "codex", Phase: p.value.Phase, StartedAt: fakeNow.Add(-2 * time.Minute),
		State: tracking.DaemonRunUnavailable, Outcome: tracking.RunFailed,
	}
	p.status.MoreHistory = true
	feed(m, settle(deliver(m, tracking.ChangeMark{Watermark: 5, Changed: true}, nil)))
	screen = visible(m)
	contains(t, screen, "Codex · continuation unavailable · run run_fixture")
	contains(t, screen, "More daemon runs are recorded.")
	equal(t, m.detail().itemCount(), 0)

	p.status.CandidateDetails[active] = tracking.NativeCandidateDetails{Adapter: "codex", State: tracking.DaemonRunUncertain}
	feed(m, settle(deliver(m, tracking.ChangeMark{Watermark: 6, Changed: true}, nil)))
	contains(t, visible(m), "Codex · process status uncertain · run run_fixture")
	equal(t, m.detail().itemCount(), 0)
}
