package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

// The regressions of the Task 76 review: D1 a tmux that does not answer,
// D2 a start that fails or is abandoned, D3 and D4 a tmux that cannot be
// asked, D5 the prompt bound and what a refusal says.

// realDispatchTmux gives the fixture's owner a real tmux server on a
// private socket, with a launcher that removes its launch file and sleeps.
// It never runs a harness.
func realDispatchTmux(t *testing.T, f *dispatchFixture, tmux string) (socket string, names func() []string) {
	t.Helper()
	resourceOK(t, os.Symlink(tmux, filepath.Join(f.bin, "tmux")))
	runtime, err := os.MkdirTemp("/tmp", "sd76-")
	resourceOK(t, err)
	launcher := filepath.Join(runtime, "launch.sh")
	resourceOK(t, os.WriteFile(launcher, []byte("#!/bin/sh\n/bin/rm -f \"$1\"\nexec /bin/sleep 600\n"), 0o700))
	socket = filepath.Join(runtime, "tmux.sock")
	f.sessions.host = sessionhost.NewTmux(runtime, []string{launcher})
	t.Cleanup(func() {
		_ = exec.Command(tmux, "-S", socket, "kill-server").Run()
		_ = os.RemoveAll(runtime)
	})
	names = func() []string {
		out, _ := exec.Command(tmux, "-S", socket, "list-sessions", "-F", "#{session_name}").Output()
		return strings.Fields(string(out))
	}
	return socket, names
}

// tmuxPath finds tmux before a fixture narrows PATH. The devcontainer
// pins it.
func tmuxPath(t *testing.T) string {
	t.Helper()
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatalf("tmux must be on PATH for the dispatch session tests: %v", err)
	}
	return tmux
}

// eventually waits for a condition the watch or a process brings about.
func eventually(t *testing.T, what string, met func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !met() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// D1. A tmux that does not answer takes at most the few dispatch slots and
// a bounded time: the daemon keeps serving every other method, the
// requests that wait give up with their context, and nothing is concluded
// about the record.
func TestTask76ReviewHungTmuxNeverWedgesTheDaemon(t *testing.T) {
	f := newDispatchFixture(t, true)
	f.sessions.hostTimeout, f.sessions.startTimeout = 50*time.Millisecond, 50*time.Millisecond
	ctx := t.Context()
	record, err := f.client.StartDispatchSession(ctx, f.dispatch())
	resourceOK(t, err)
	f.host.hang(true)
	// The watch asks the hung tmux and gives the turn back in time.
	began := time.Now()
	f.sessions.reconcile(ctx)
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("a look at a hung tmux took %v", took)
	}

	// While the turn is taken, as many ends as the daemon has request
	// slots arrive. The first few wait; the rest are refused at once.
	f.sessions.turn <- struct{}{}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var refused []error
	end := func() {
		wg.Go(func() {
			_, err := f.client.EndDispatchSession(ctx, record.Session)
			mu.Lock()
			defer mu.Unlock()
			refused = append(refused, err)
		})
	}
	for range maxDispatchRequests {
		end()
	}
	eventually(t, "the dispatch slots to fill", func() bool { return len(f.sessions.slots) == maxDispatchRequests })
	for range maxClients - maxDispatchRequests {
		end()
	}
	eventually(t, "the other ends to be refused", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(refused) == maxClients-maxDispatchRequests
	})
	for _, err := range refused {
		if !errors.Is(err, ErrDispatchBusy) {
			t.Fatalf("an end beyond the slots: %v", err)
		}
	}
	_, err = f.client.StartDispatchSession(ctx, f.dispatch())
	resourceError(t, err, ErrDispatchBusy)
	// Every other method is served meanwhile.
	if _, err := f.client.Health(ctx); err != nil {
		t.Fatalf("health while tmux hangs: %v", err)
	}
	if _, err := f.client.GetTask(ctx, f.owner, f.task.ID); err != nil {
		t.Fatalf("a task read while tmux hangs: %v", err)
	}
	if listed, err := f.client.DispatchSessions(ctx, f.owner, f.task.ID); err != nil || len(listed.Sessions) != 1 {
		t.Fatalf("the records while tmux hangs: %+v, %v", listed, err)
	}
	// A request that waits for its turn gives up when its context ends.
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	_, err = f.sessions.end(short, record.Session)
	if !errors.Is(err, ErrDispatchHost) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("an end that waited for its turn: %v", err)
	}
	cancel()
	started, _, _ := f.host.count()
	abandoned, cancel := context.WithCancel(ctx)
	f.host.onReady = cancel
	_, err = f.sessions.start(abandoned, f.dispatch())
	f.host.onReady = nil
	if !errors.Is(err, ErrDispatchHost) || !errors.Is(err, context.Canceled) {
		t.Fatalf("a start that waited for its turn: %v", err)
	}
	f.sessions.reconcile(abandoned)
	// With the turn back the waiting ends each ask the hung tmux for a
	// bounded time and say that it could not be asked.
	<-f.sessions.turn
	wg.Wait()
	for _, err := range refused[maxClients-maxDispatchRequests:] {
		if !errors.Is(err, ErrDispatchHost) || errors.Is(err, ErrDispatchBusy) {
			t.Fatalf("an end on a hung tmux: %v", err)
		}
	}
	if len(f.sessions.slots) != 0 {
		t.Fatalf("%d slots were not given back", len(f.sessions.slots))
	}
	// A start reaches the hung tmux and is refused, in time.
	began = time.Now()
	_, err = f.client.StartDispatchSession(ctx, f.dispatch())
	resourceError(t, err, ErrDispatchHost)
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("a start on a hung tmux took %v", took)
	}
	if specs, _, killed := f.host.count(); specs != started || len(killed) != 0 {
		t.Fatalf("a hung tmux was told to act: %d started, killed %q", specs-started, killed)
	}
	// Nothing was concluded: the record is open, and once tmux answers
	// the session is ended as asked.
	if open := f.open(t); len(open) != 1 || open[0] != record {
		t.Fatalf("records after the hang: %+v", open)
	}
	f.host.hang(false)
	ended, err := f.client.EndDispatchSession(ctx, record.Session)
	resourceOK(t, err)
	if ended.Record == nil || ended.Record.End != tracking.DispatchEndOverview {
		t.Fatalf("ended after the hang: %+v", ended)
	}
}

// D1 with a real tmux server that is stopped: the daemon answers, the
// ends come back in time and nothing is concluded.
func TestTask76ReviewStoppedTmuxServer(t *testing.T) {
	tmux := tmuxPath(t)
	f := newDispatchFixture(t, true)
	f.sessions.hostTimeout = 300 * time.Millisecond
	_, names := realDispatchTmux(t, f, tmux)
	ctx := t.Context()
	record, err := f.client.StartDispatchSession(ctx, f.dispatch())
	resourceOK(t, err)
	if record.ServerPID <= 0 {
		t.Fatalf("the record does not name its tmux server: %+v", record)
	}
	resourceOK(t, syscall.Kill(record.ServerPID, syscall.SIGSTOP))
	stopped := true
	resume := func() {
		if stopped {
			stopped = false
			_ = syscall.Kill(record.ServerPID, syscall.SIGCONT)
		}
	}
	defer resume()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var errs []error
	began := time.Now()
	for range maxClients {
		wg.Go(func() {
			_, err := f.client.EndDispatchSession(ctx, record.Session)
			mu.Lock()
			defer mu.Unlock()
			errs = append(errs, err)
		})
	}
	for range 5 {
		if _, err := f.client.Health(ctx); err != nil {
			t.Fatalf("health while the tmux server is stopped: %v", err)
		}
		if _, err := f.client.GetTask(ctx, f.owner, f.task.ID); err != nil {
			t.Fatalf("a task read while the tmux server is stopped: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	wg.Wait()
	if took := time.Since(began); took > 20*time.Second {
		t.Fatalf("the ends took %v", took)
	}
	for _, err := range errs {
		if !errors.Is(err, ErrDispatchHost) && !errors.Is(err, ErrDispatchBusy) {
			t.Fatalf("an end against a stopped tmux server: %v", err)
		}
	}
	if open := f.open(t); len(open) != 1 || open[0] != record {
		t.Fatalf("a stopped tmux server closed records: %+v", open)
	}
	// Once the server continues it may still read the ends its killed
	// clients sent. Either way the session is ended as asked, and its
	// record closed on what tmux then says.
	resume()
	if _, err := f.client.EndDispatchSession(ctx, record.Session); err != nil && !errors.Is(err, tracking.ErrNotFound) {
		t.Fatalf("an end once the server continued: %v", err)
	}
	if records := f.records(t); len(f.open(t)) != 0 || len(names()) != 0 ||
		records[0].End != tracking.DispatchEndOverview && records[0].End != tracking.DispatchEndExited {
		t.Fatalf("after the server continued: live %q, records %+v", names(), records)
	}
}

// D2. A start that fails after tmux was asked for the session ends what
// tmux may have created, at once or as soon as tmux answers, and stops
// looking for a session that never appears.
func TestTask76ReviewAFailedStartLeavesNoSession(t *testing.T) {
	f := newDispatchFixture(t, false)
	ctx := t.Context()
	name := "shipit-" + string(f.task.ID)[:8] + "-claude-"
	// tmux created the session and its client failed: it is ended at once.
	f.host.uncertain = errors.New("tmux client failed")
	_, err := f.sessions.start(ctx, f.dispatch())
	resourceError(t, err, ErrDispatchHost)
	if _, _, killed := f.host.count(); !slices.Equal(killed, []string{name + "1"}) || len(f.host.live) != 0 || len(f.sessions.uncertain) != 0 ||
		len(f.records(t)) != 0 {
		t.Fatalf("after the failed start: killed %q, live %+v, pending %+v, records %+v", killed, f.host.live, f.sessions.uncertain, f.records(t))
	}
	// tmux cannot be asked afterwards: the session is ended by the watch
	// once tmux answers, although no record is open.
	f.host.lost = errors.New("tmux failed")
	_, err = f.sessions.start(ctx, f.dispatch())
	resourceError(t, err, ErrDispatchHost)
	if len(f.host.live) != 1 || len(f.sessions.uncertain) != 1 {
		t.Fatalf("an unanswered clean-up: live %+v, pending %+v", f.host.live, f.sessions.uncertain)
	}
	f.sessions.reconcile(ctx)
	if len(f.host.live) != 1 || len(f.sessions.uncertain) != 1 {
		t.Fatalf("a watch without an answer: live %+v, pending %+v", f.host.live, f.sessions.uncertain)
	}
	// tmux answers but cannot end it yet: the watch keeps trying.
	f.host.lists, f.host.ends = nil, errors.New("tmux failed")
	f.sessions.reconcile(ctx)
	if len(f.host.live) != 1 || len(f.sessions.uncertain) != 1 {
		t.Fatalf("a watch that could not end it: live %+v, pending %+v", f.host.live, f.sessions.uncertain)
	}
	f.host.ends = nil
	f.sessions.reconcile(ctx)
	if _, _, killed := f.host.count(); !slices.Equal(killed, []string{name + "1", name + "2"}) || len(f.host.live) != 0 || len(f.sessions.uncertain) != 0 {
		t.Fatalf("after the watch: killed %q, live %+v, pending %+v", killed, f.host.live, f.sessions.uncertain)
	}
	_, looks, _ := f.host.count()
	f.sessions.reconcile(ctx)
	if _, again, _ := f.host.count(); again != looks {
		t.Fatal("the watch asked tmux with nothing open and nothing pending")
	}

	// The session was not created: the daemon looks for it three times,
	// here once at the failure and twice from the watch, also when tmux
	// has no server, and then no more.
	f.host.lost, f.host.phantom = nil, true
	_, err = f.sessions.start(ctx, f.dispatch())
	resourceError(t, err, ErrDispatchHost)
	f.host.lists = sessionhost.ErrNoServer
	f.sessions.reconcile(ctx)
	if len(f.sessions.uncertain) != 1 {
		t.Fatalf("pending after two looks: %+v", f.sessions.uncertain)
	}
	f.host.lists = nil
	f.sessions.reconcile(ctx)
	_, looks, killed := f.host.count()
	f.sessions.reconcile(ctx)
	if _, again, _ := f.host.count(); len(f.sessions.uncertain) != 0 || again != looks || len(killed) != 2 {
		t.Fatalf("pending after three looks: %+v, %d more looks, killed %q", f.sessions.uncertain, again-looks, killed)
	}

	// The name of an uncertain start went to another session: one with
	// other labels, and one the daemon recorded. Neither is ended.
	f.host.name = "shipit-00000000-claude-9"
	_, err = f.sessions.start(ctx, f.dispatch())
	resourceError(t, err, ErrDispatchHost)
	f.host.live = append(f.host.live, sessionhost.Session{ID: f.host.name, Dir: f.repo,
		Labels: sessionhost.Labels{Project: string(f.owner), Task: string(f.task.ID), Harness: "claude", Kind: "custom"}})
	f.sessions.reconcile(ctx)
	if _, _, killed := f.host.count(); len(killed) != 2 || len(f.sessions.uncertain) != 0 || len(f.host.live) != 1 {
		t.Fatalf("another session under the name: killed %q, pending %+v", killed, f.sessions.uncertain)
	}
	f.host.live = nil
	_, err = f.sessions.start(ctx, f.dispatch())
	resourceError(t, err, ErrDispatchHost)
	// The same resume started again gets the same name and labels.
	f.host.uncertain, f.host.phantom = nil, false
	resumed, err := f.sessions.start(ctx, f.resume())
	resourceOK(t, err)
	f.sessions.uncertain = []uncertainStart{{Session: sessionhost.Session{ID: resumed.Session, Dir: f.repo, Labels: f.host.spec(t).Labels}}}
	f.sessions.reconcile(ctx)
	if _, _, killed := f.host.count(); len(killed) != 2 || len(f.sessions.uncertain) != 0 || len(f.open(t)) != 1 {
		t.Fatalf("a recorded session under the name: killed %q, pending %+v, open %+v", killed, f.sessions.uncertain, f.open(t))
	}

	// A session that can be neither recorded nor ended at once is ended
	// by the watch.
	f.host.name, f.host.ends = "persons-session", errors.New("tmux failed")
	_, err = f.sessions.start(ctx, f.dispatch())
	resourceError(t, err, tracking.ErrInvalid)
	if len(f.sessions.uncertain) != 1 || len(f.host.live) != 2 {
		t.Fatalf("an unrecorded session tmux could not end: pending %+v, live %+v", f.sessions.uncertain, f.host.live)
	}
	f.host.ends = nil
	f.sessions.reconcile(ctx)
	if _, _, killed := f.host.count(); !slices.Equal(killed[2:], []string{"persons-session"}) || len(f.sessions.uncertain) != 0 || len(f.open(t)) != 1 {
		t.Fatalf("the unrecorded session after the watch: killed %q, pending %+v", killed, f.sessions.uncertain)
	}
}

// D2. Until tmux is asked for the session a start ends with its request
// and leaves nothing. Once tmux was asked the start no longer follows the
// request: the session it created is recorded.
func TestTask76ReviewAnAbandonedStartLeavesNoUnknownSession(t *testing.T) {
	f := newDispatchFixture(t, false)
	// The request ends before tmux is asked for the session.
	ctx, cancel := context.WithCancel(t.Context())
	f.host.lists = sessionhost.ErrNoServer
	f.host.onList = cancel
	_, err := f.sessions.start(ctx, f.dispatch())
	if !errors.Is(err, ErrDispatchHost) || !errors.Is(err, context.Canceled) {
		t.Fatalf("a start abandoned before tmux was asked: %v", err)
	}
	if specs, _, _ := f.host.count(); specs != 0 || len(f.records(t)) != 0 {
		t.Fatalf("an abandoned start acted: %d started, records %+v", specs, f.records(t))
	}
	// The request ends while tmux creates the session.
	f.host.lists, f.host.onList = nil, nil
	f.host.entered, f.host.hold = make(chan struct{}), make(chan struct{})
	ctx, cancel = context.WithCancel(t.Context())
	type result struct {
		record tracking.DispatchSession
		err    error
	}
	done := make(chan result, 1)
	request := f.dispatch()
	go func() {
		record, err := f.sessions.start(ctx, request)
		done <- result{record, err}
	}()
	<-f.host.entered
	cancel()
	close(f.host.hold)
	got := <-done
	resourceOK(t, got.err)
	if open := f.open(t); len(open) != 1 || open[0] != got.record || len(f.host.live) != 1 || f.host.live[0].ID != got.record.Session {
		t.Fatalf("after the abandoned start: record %+v, open %+v, live %+v", got.record, open, f.host.live)
	}
	// Asked again, as a client does whose reply was lost, the same
	// dispatch gets that record and no second session.
	f.host.entered = nil
	again, err := f.sessions.start(t.Context(), request)
	resourceOK(t, err)
	if specs, _, _ := f.host.count(); again != got.record || specs != 1 || len(f.open(t)) != 1 {
		t.Fatalf("the same dispatch asked again: %+v, %d sessions started", again, specs)
	}
}

// D2 with a real tmux: the reviewer's two triggers. A request that ends
// while the tmux client runs, and requests with deadlines too short for
// the start, either get a recorded session or leave none.
func TestTask76ReviewAnAbandonedStartOnTmux(t *testing.T) {
	tmux := tmuxPath(t)
	f := newDispatchFixture(t, false)
	socket, names := realDispatchTmux(t, f, tmux)
	bg := context.Background()
	for d := 2 * time.Millisecond; d <= 80*time.Millisecond; d += 3 * time.Millisecond {
		ctx, cancel := context.WithTimeout(bg, d)
		record, err := f.sessions.start(ctx, f.dispatch())
		cancel()
		live, open := names(), f.open(t)
		if err != nil && (len(live) != 0 || len(open) != 0) || err == nil && (len(open) != 1 || open[0] != record || !slices.Equal(live, []string{record.Session})) {
			t.Fatalf("deadline %v: %v; live %q; open %+v", d, err, live, open)
		}
		_ = exec.Command(tmux, "-S", socket, "kill-server").Run()
		eventually(t, "the records of a killed server to close", func() bool {
			f.sessions.reconcile(bg)
			return len(f.open(t)) == 0
		})
	}
	// A tmux client that is slow to return after the server created the
	// session: the request ends meanwhile.
	resourceOK(t, os.Remove(filepath.Join(f.bin, "tmux")))
	wrapper := "#!/bin/sh\n" + tmux + " \"$@\"; status=$?\ncase \" $* \" in *\" new-session \"*) /bin/sleep 1;; esac\nexit $status\n"
	resourceOK(t, os.WriteFile(filepath.Join(f.bin, "tmux"), []byte(wrapper), 0o700))
	ctx, cancel := context.WithTimeout(bg, 500*time.Millisecond)
	defer cancel()
	record, err := f.sessions.start(ctx, f.dispatch())
	resourceOK(t, err)
	if ctx.Err() == nil {
		t.Fatal("the request did not end while tmux ran")
	}
	if live, open := names(), f.open(t); !slices.Equal(live, []string{record.Session}) || len(open) != 1 || open[0] != record {
		t.Fatalf("after the slow client: live %q, open %+v", live, open)
	}
}

// D2. The dispatch token recognises a session an earlier start of the
// same dispatch created and could neither record nor end: asking again
// records that session and starts no second one.
func TestTask76ReviewARetryRecognisesItsSession(t *testing.T) {
	f := newDispatchFixture(t, true)
	ctx := t.Context()
	resourceOK(t, os.WriteFile(filepath.Join(f.bin, "claude"), []byte(dispatchClaude), 0700))
	f.host.server = 4242
	f.host.uncertain, f.host.lost = errors.New("tmux client failed"), errors.New("tmux failed")
	request := f.dispatch()
	_, err := f.client.StartDispatchSession(ctx, request)
	resourceError(t, err, ErrDispatchHost)
	created := f.host.spec(t).Labels
	if len(f.host.live) != 1 || created.Conversation == "" || created.DispatchToken != request.DispatchToken || len(f.sessions.uncertain) != 1 {
		t.Fatalf("the uncertain start: live %+v, pending %+v", f.host.live, f.sessions.uncertain)
	}
	// Another dispatch does not recognise it: one with the token and
	// another skill or phase, and a resume. Here the daemon restarted and
	// no longer looks for the session, so it is left alone.
	orphan := f.host.live[0]
	f.sessions.uncertain = nil
	f.host.uncertain, f.host.lists = nil, nil
	for name, change := range map[string]func(*DispatchRequest){
		"another skill": func(p *DispatchRequest) { p.Skill, p.Prompt = "", "Shipit task\n\ncustom" },
		"another phase": func(p *DispatchRequest) { p.Phase = tracking.PhaseBuild },
		"a resume":      func(p *DispatchRequest) { *p = f.resume() },
	} {
		other := request
		change(&other)
		record, err := f.sessions.start(ctx, other)
		resourceOK(t, err)
		if record.Session == orphan.ID || len(f.host.live) != 2 {
			t.Fatalf("%s recognised the session: %+v", name, record)
		}
		_, err = f.sessions.end(ctx, record.Session)
		resourceOK(t, err)
	}
	f.sessions.uncertain = []uncertainStart{{Session: sessionhost.Session{ID: orphan.ID, Labels: orphan.Labels, Dir: orphan.Dir}}}
	started, _, killed := f.host.count()
	// The same dispatch asked again gets the record of that session, with
	// the conversation and the server it was started with.
	record, err := f.client.StartDispatchSession(ctx, request)
	resourceOK(t, err)
	specs, _, after := f.host.count()
	if record.Session != f.host.live[0].ID || record.Conversation != created.Conversation || record.ServerPID != 4242 ||
		record.DispatchToken != request.DispatchToken || specs != started || len(after) != len(killed) || len(f.sessions.uncertain) != 0 {
		t.Fatalf("the retry: %+v, %d more started, killed %q, pending %+v", record, specs-started, after, f.sessions.uncertain)
	}
	if open := f.open(t); len(open) != 1 || open[0] != record {
		t.Fatalf("open after the retry: %+v", open)
	}
	// And again: the open record answers.
	again, err := f.client.StartDispatchSession(ctx, request)
	resourceOK(t, err)
	if specs, _, _ := f.host.count(); again != record || specs != started {
		t.Fatalf("the retry of a recorded dispatch: %+v, %d more started", again, specs-started)
	}
	// Its end is observed like any other's.
	f.host.exit(t, record.Session)
	f.sessions.reconcile(ctx)
	if records := f.records(t); records[0].ID != record.ID || records[0].End != tracking.DispatchEndExited {
		t.Fatalf("the adopted session's end: %+v", records[0])
	}
	// Once it ended, the same dispatch starts a session again.
	fresh, err := f.client.StartDispatchSession(ctx, request)
	resourceOK(t, err)
	if specs, _, _ := f.host.count(); fresh.ID == record.ID || specs != started+1 {
		t.Fatalf("the dispatch after its session ended: %+v", fresh)
	}
	// A session whose labels cannot be recorded is not recognised.
	labels := f.host.spec(t).Labels
	labels.DispatchToken, labels.Conversation = dispatchConversation, "not-a-uuid"
	f.host.live = append(f.host.live, sessionhost.Session{ID: "shipit-00000000-claude-7", Dir: f.repo, Labels: labels})
	odd := request
	odd.DispatchToken = dispatchConversation
	_, err = f.sessions.start(ctx, odd)
	resourceError(t, err, tracking.ErrInvalid)
	if specs, _, _ := f.host.count(); specs != started+1 {
		t.Fatalf("a session that cannot be recorded: %d more started", specs-started-1)
	}
}

// D3 and D4. A record is closed on evidence only: its own tmux server
// listed its sessions without it, or that server's process is gone. A
// tmux that failed, has no server at the socket or is another server
// concludes nothing.
func TestTask76ReviewRecordsCloseOnEvidenceOnly(t *testing.T) {
	f := newDispatchFixture(t, false)
	ctx := t.Context()
	dead := map[int]bool{}
	f.sessions.gone = func(pid int) bool { return dead[pid] }
	f.host.server = 4242
	first, err := f.sessions.start(ctx, f.dispatch())
	resourceOK(t, err)
	second, err := f.sessions.start(ctx, f.dispatch())
	resourceOK(t, err)
	if first.ServerPID != 4242 || second.ServerPID != 4242 {
		t.Fatalf("records without their server: %+v %+v", first, second)
	}
	f.host.exit(t, first.Session)
	for name, lists := range map[string]error{"a tmux that failed": errors.New("tmux failed"), "no server at the socket": sessionhost.ErrNoServer,
		"a tmux that did not answer": context.DeadlineExceeded} {
		f.host.lists = lists
		f.sessions.reconcile(ctx)
		if open := f.open(t); len(open) != 2 {
			t.Fatalf("%s closed records: %+v", name, open)
		}
		// Nor does an end conclude from it that the session is gone.
		f.host.ends = lists
		_, err = f.sessions.end(ctx, first.Session)
		resourceError(t, err, ErrDispatchHost)
		_, err = f.sessions.end(ctx, second.Session)
		resourceError(t, err, ErrDispatchHost)
		if open := f.open(t); len(open) != 2 {
			t.Fatalf("an end with %s closed records: %+v", name, open)
		}
		f.host.ends = nil
	}
	// Another server answers at the socket: its listing says nothing
	// about sessions of the first, not even under the same name.
	f.host.lists = nil
	live := f.host.live
	f.host.live = []sessionhost.Session{{ID: first.Session, Server: 5000}}
	f.sessions.reconcile(ctx)
	if open := f.open(t); len(open) != 2 {
		t.Fatalf("another server's listing closed records: %+v", open)
	}
	f.host.ends = sessionhost.ErrNotFound
	_, err = f.sessions.end(ctx, second.Session)
	resourceError(t, err, ErrDispatchHost)
	// A server without sessions names no process either.
	f.host.live, f.host.ends = nil, nil
	f.sessions.reconcile(ctx)
	if open := f.open(t); len(open) != 2 {
		t.Fatalf("a listing without sessions closed records: %+v", open)
	}
	// Its own server lists its sessions: the one that is missing ended.
	f.host.live = live
	f.sessions.reconcile(ctx)
	records := f.records(t)
	if open := f.open(t); len(open) != 1 || open[0].ID != second.ID || records[1].End != tracking.DispatchEndExited {
		t.Fatalf("its own server's listing: open %+v, records %+v", open, records)
	}
	// The server's process is gone: every session it ran ended, whatever
	// tmux says or fails to say.
	third, err := f.sessions.start(ctx, f.dispatch())
	resourceOK(t, err)
	f.host.lists = errors.New("tmux failed")
	dead[4242] = true
	f.sessions.reconcile(ctx)
	if records = f.records(t); len(f.open(t)) != 0 || records[0].ID != third.ID || records[0].End != tracking.DispatchEndExited ||
		records[1].End != tracking.DispatchEndExited {
		t.Fatalf("after the server's process ended: %+v", records)
	}
	// An end asked when the server is gone closes the record as observed
	// and says that the session was not running.
	dead[4242] = false
	f.host.lists = nil
	fourth, err := f.sessions.start(ctx, f.dispatch())
	resourceOK(t, err)
	f.host.lists, f.host.ends = sessionhost.ErrNoServer, sessionhost.ErrNoServer
	dead[4242] = true
	_, err = f.sessions.end(ctx, fourth.Session)
	resourceError(t, err, tracking.ErrNotFound)
	if records = f.records(t); len(f.open(t)) != 0 || records[0].ID != fourth.ID || records[0].End != tracking.DispatchEndExited {
		t.Fatalf("an end after the server's process ended: %+v", records[0])
	}
	// Without a server and without a record there is nothing to end.
	_, err = f.sessions.end(ctx, "shipit-run_0123456789abcdef0123456789abcdef")
	resourceError(t, err, tracking.ErrNotFound)
	// A daemon that starts while the process is gone did not observe it.
	dead[4242] = false
	f.host.lists, f.host.ends = nil, nil
	fifth, err := f.sessions.start(ctx, f.dispatch())
	resourceOK(t, err)
	successor := ownDispatchSessions(f.local, &dispatchHost{lists: sessionhost.ErrNoServer})
	successor.gone = func(int) bool { return true }
	successor.reconcile(ctx)
	if records = f.records(t); len(f.open(t)) != 0 || records[0].ID != fifth.ID || records[0].End != tracking.DispatchEndUnobserved {
		t.Fatalf("an end no daemon observed: %+v", records[0])
	}
	// A store that cannot be read stops a start and an end.
	resourceOK(t, f.db.Write([]store.Change{{Namespace: "tracking.dispatch_sessions_open", Key: "shipit-broken", Value: []byte("{")}},
		[]store.NewEvent{{Namespace: "fixture", Data: []byte("{}")}}))
	_, err = f.sessions.start(ctx, f.dispatch())
	resourceError(t, err, store.ErrCorrupt)
	f.host.ends = sessionhost.ErrNotFound
	_, err = f.sessions.end(ctx, fifth.Session)
	resourceError(t, err, store.ErrCorrupt)
}

// D3 with a real tmux: while tmux is off the daemon's PATH an end cannot
// ask it, so the session is not "not found" and its record stays open.
func TestTask76ReviewEndWithoutTmuxKeepsTheRecordOpen(t *testing.T) {
	tmux := tmuxPath(t)
	f := newDispatchFixture(t, true)
	_, names := realDispatchTmux(t, f, tmux)
	ctx := t.Context()
	record, err := f.client.StartDispatchSession(ctx, f.dispatch())
	resourceOK(t, err)
	link := filepath.Join(f.bin, "tmux")
	resourceOK(t, os.Rename(link, link+".off"))
	_, err = f.client.EndDispatchSession(ctx, record.Session)
	if !errors.Is(err, ErrDispatchHost) || errors.Is(err, tracking.ErrNotFound) {
		t.Fatalf("an end without tmux: %v", err)
	}
	f.sessions.reconcile(ctx)
	if open := f.open(t); len(open) != 1 || open[0] != record || !slices.Equal(names(), []string{record.Session}) {
		t.Fatalf("without tmux: open %+v, live %q", open, names())
	}
	// A start says that the daemon has no usable tmux.
	_, err = f.client.StartDispatchSession(ctx, f.dispatch())
	if !errors.Is(err, ErrDispatchTmux) || !errors.Is(err, ErrDispatchHost) {
		t.Fatalf("a start without tmux: %v", err)
	}
	resourceOK(t, os.Rename(link+".off", link))
	ended, err := f.client.EndDispatchSession(ctx, record.Session)
	resourceOK(t, err)
	if ended.Record == nil || ended.Record.End != tracking.DispatchEndOverview || len(names()) != 0 {
		t.Fatalf("the end with tmux back: %+v, live %q", ended, names())
	}
	// Ended again, tmux says that it has no such session, or no server.
	_, err = f.client.EndDispatchSession(ctx, record.Session)
	resourceError(t, err, tracking.ErrNotFound)
}

// D4 with a real tmux: the server's socket path is gone while the server
// and the session run. Nothing is concluded until the server's process
// is gone, which is how the end of its last session is observed too.
func TestTask76ReviewWatchNeedsTheServerGone(t *testing.T) {
	tmux := tmuxPath(t)
	f := newDispatchFixture(t, false)
	socket, _ := realDispatchTmux(t, f, tmux)
	ctx := t.Context()
	record, err := f.sessions.start(ctx, f.dispatch())
	resourceOK(t, err)
	out, err := exec.Command(tmux, "-S", socket, "display-message", "-p", "#{pid}").Output()
	resourceOK(t, err)
	if pid, _ := strconv.Atoi(strings.TrimSpace(string(out))); pid <= 0 || record.ServerPID != pid {
		t.Fatalf("the record names server %d, tmux says %q", record.ServerPID, out)
	}
	resourceOK(t, os.Rename(socket, socket+".moved"))
	f.sessions.reconcile(ctx)
	ownDispatchSessions(f.local, f.sessions.host).reconcile(ctx)
	_, err = f.sessions.end(ctx, record.Session)
	resourceError(t, err, ErrDispatchHost)
	if open := f.open(t); len(open) != 1 || open[0] != record {
		t.Fatalf("a missing socket closed the record of a live session: %+v", f.records(t))
	}
	if still, _ := exec.Command(tmux, "-S", socket+".moved", "list-sessions", "-F", "#{session_name}").Output(); strings.TrimSpace(string(still)) != record.Session {
		t.Fatalf("the session is not running on the moved socket: %q", still)
	}
	// The session ends, and its server with it: observed.
	resourceOK(t, exec.Command(tmux, "-S", socket+".moved", "kill-session", "-t", "="+record.Session).Run())
	eventually(t, "the watch to observe the end of the server", func() bool {
		f.sessions.reconcile(ctx)
		return len(f.open(t)) == 0
	})
	if records := f.records(t); records[0].ID != record.ID || records[0].End != tracking.DispatchEndExited {
		t.Fatalf("the observed end: %+v", records[0])
	}
	// The usual end of the last session, which takes the server and its
	// socket with it, while no daemon watches.
	second, err := f.sessions.start(ctx, f.dispatch())
	resourceOK(t, err)
	resourceOK(t, exec.Command(tmux, "-S", socket, "kill-session", "-t", "="+second.Session).Run())
	successor := ownDispatchSessions(f.local, f.sessions.host)
	eventually(t, "a new daemon to find the server gone", func() bool {
		successor.reconcile(ctx)
		return len(f.open(t)) == 0
	})
	if records := f.records(t); records[0].ID != second.ID || records[0].End != tracking.DispatchEndUnobserved {
		t.Fatalf("the unobserved end: %+v", records[0])
	}
}

// D5. The overview builds a custom prompt from the task's title, which a
// person chose. The daemon starts it like a skill's prompt; only a prompt
// over the one bound is refused, and for that reason.
func TestTask76ReviewAPromptTheOverviewBuilds(t *testing.T) {
	f := newDispatchFixture(t, true)
	ctx := t.Context()
	title := strings.Repeat("t", 17<<10)
	long, err := f.local.CreateTask(f.owner, tracking.NewTask{Title: title})
	resourceOK(t, err)
	request := f.dispatch()
	request.TaskID, request.Skill = long.ID, ""
	request.Prompt = "Shipit task " + string(long.ID) + " in project " + string(f.owner) + " (backlog, revision 1, session " + request.DispatchToken + "): " + title + "\n\ncustom"
	record, err := f.client.StartDispatchSession(ctx, request)
	resourceOK(t, err)
	if spec := f.host.spec(t); record.Skill != "" || spec.Labels.Kind != "custom" || spec.Argv[len(spec.Argv)-1] != request.Prompt {
		t.Fatalf("the custom prompt of a long title: %+v", record)
	}
	request.Prompt += strings.Repeat("p", MaxDispatchPrompt)
	_, err = f.client.StartDispatchSession(ctx, request)
	if !errors.Is(err, ErrDispatchPrompt) || errors.Is(err, tracking.ErrInvalid) {
		t.Fatalf("a prompt over the bound: %v", err)
	}
	_, err = f.sessions.start(ctx, request)
	resourceError(t, err, ErrDispatchPrompt)
	// A request that is not one stays invalid whatever its length.
	request.DispatchToken = "latest"
	_, err = f.sessions.start(ctx, request)
	resourceError(t, err, tracking.ErrInvalid)
}

// The daemon says when the reason is its own tmux, and a session reaches
// this daemon and its stores whatever the daemon was started with.
func TestTask76ReviewRefusalsAndDirectories(t *testing.T) {
	f := newDispatchFixture(t, true)
	ctx := t.Context()
	cfg := Config{RuntimeDir: f.client.RuntimeDir}
	f.host.ready = sessionhost.ErrUnavailable
	_, err := f.client.StartDispatchSession(ctx, f.dispatch())
	if !errors.Is(err, ErrDispatchTmux) || !errors.Is(err, ErrDispatchHost) {
		t.Fatalf("a daemon without tmux: %v", err)
	}
	raw, err := json.Marshal(f.dispatch())
	resourceOK(t, err)
	if reply := string(rawTracking(t, cfg, `{"version":1,"method":"dispatch.start","params":`+string(raw)+"}\n")); reply != `{"version":1,"error":"dispatch_tmux"}`+"\n" {
		t.Fatalf("a daemon without tmux answered %s", reply)
	}
	f.host.ready, f.host.starts = nil, errors.New("tmux failed")
	_, err = f.client.StartDispatchSession(ctx, f.dispatch())
	if !errors.Is(err, ErrDispatchHost) || errors.Is(err, ErrDispatchTmux) {
		t.Fatalf("a tmux that failed: %v", err)
	}
	f.host.starts = nil

	// A daemon started with flags has no directory override in its
	// environment, or another one: the session gets the daemon's own
	// directories, once each, and keeps the harness stores' overrides.
	t.Setenv("SHIPIT_RUNTIME_DIR", "/elsewhere/run")
	t.Setenv("SHIPIT_CODEX_HOME", "/codex/home")
	resourceOK(t, os.Unsetenv("SHIPIT_CONFIG_DIR"))
	resourceOK(t, os.Unsetenv("SHIPIT_DATA_DIR"))
	owner := newDispatchSessions(f.local, Config{ConfigFile: "/flags/config/config.json", DataDir: "/flags/data", RuntimeDir: "/flags/run"})
	owner.host = f.host
	// The card server of its sessions reads and asks those directories too.
	if self, _ := os.Executable(); owner.server != (harness.CardServer{Executable: self, ConfigDir: "/flags/config", RuntimeDir: "/flags/run"}) {
		t.Fatalf("the card server of the daemon's sessions = %+v", owner.server)
	}
	_, err = owner.start(ctx, f.dispatch())
	resourceOK(t, err)
	env := map[string]int{}
	for _, entry := range f.host.spec(t).Env {
		env[entry]++
	}
	for _, entry := range []string{"SHIPIT_CONFIG_DIR=/flags/config", "SHIPIT_DATA_DIR=/flags/data", "SHIPIT_RUNTIME_DIR=/flags/run",
		"SHIPIT_CODEX_HOME=/codex/home", "PWD=" + f.repo} {
		if env[entry] != 1 {
			t.Errorf("the session's environment has %d of %q", env[entry], entry)
		}
	}
	if env["SHIPIT_RUNTIME_DIR=/elsewhere/run"] != 0 {
		t.Fatalf("the session kept another runtime directory: %v", f.host.spec(t).Env)
	}
	got := owner.environment([]string{"A=1", "SHIPIT_DATA_DIR=/old", "SHIPIT_DATA_DIRX=kept", "SHIPIT_BIN=/b", "PWD=/old"}, "/work")
	if want := []string{"A=1", "PWD=/work", "SHIPIT_CONFIG_DIR=/flags/config", "SHIPIT_DATA_DIR=/flags/data", "SHIPIT_RUNTIME_DIR=/flags/run"}; !slices.Equal(got, want) {
		t.Fatalf("environment %q, want %q", got, want)
	}
}
