package mcp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"
)

// steppedOutput is an output whose reader takes one line each time the test
// lets it, with the result the test gives.
type steppedOutput struct {
	began   chan struct{}
	proceed chan error
	lines   chan string
}

func newSteppedOutput() *steppedOutput {
	return &steppedOutput{began: make(chan struct{}, 64), proceed: make(chan error), lines: make(chan string, 64)}
}

func (w *steppedOutput) Write(p []byte) (int, error) {
	w.began <- struct{}{}
	if err := <-w.proceed; err != nil {
		return 0, err
	}
	w.lines <- string(bytes.Clone(p))
	return len(p), nil
}

// graceClock is the clock of a server under test: every grace the server
// asks for arrives on asked and ends when the test fires it.
type graceClock struct{ asked chan grace }

type grace struct {
	length time.Duration
	fire   chan time.Time
}

func (c graceClock) after(length time.Duration) <-chan time.Time {
	fire := make(chan time.Time, 1)
	c.asked <- grace{length, fire}
	return fire
}

type gracedServer struct {
	t        *testing.T
	in       *io.PipeWriter
	source   *io.PipeReader
	out      *steppedOutput
	clock    graceClock
	cancel   context.CancelFunc
	done     chan error
	returned chan (<-chan struct{})
	// idle is the server's, once ends returned its result.
	idle <-chan struct{}
}

const (
	gracePing   = `{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n"
	graceAnswer = `{"jsonrpc":"2.0","id":1,"result":{}}` + "\n"
)

// startGraced serves requests whose answers the test takes one by one.
func startGraced(t *testing.T, requests int) *gracedServer {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	inRead, inWrite := io.Pipe()
	s := &gracedServer{t: t, in: inWrite, source: inRead, out: newSteppedOutput(), clock: graceClock{make(chan grace, 64)}, cancel: cancel, done: make(chan error, 1)}
	s.returned = make(chan (<-chan struct{}), 1)
	go func() {
		idle, err := Server{}.serve(ctx, inRead, s.out, s.clock.after)
		s.returned <- idle
		s.done <- err
	}()
	t.Cleanup(func() {
		cancel()
		_ = inWrite.Close()
		_ = inRead.Close()
		close(s.out.proceed)
	})
	if _, err := io.WriteString(inWrite, strings.Repeat(gracePing, requests)); err != nil {
		t.Fatal(err)
	}
	s.wait(s.out.began, "the server did not begin its answer")
	return s
}

func (s *gracedServer) wait(event <-chan struct{}, otherwise string) {
	s.t.Helper()
	select {
	case <-event:
	case <-time.After(5 * time.Second):
		s.t.Fatal(otherwise)
	}
}

// asks returns the grace the server asked for, which is of the length want.
func (s *gracedServer) asks(want time.Duration) grace {
	s.t.Helper()
	select {
	case asked := <-s.clock.asked:
		if asked.length != want {
			s.t.Fatalf("the server asked for a grace of %v, want %v", asked.length, want)
		}
		return asked
	case <-time.After(5 * time.Second):
		s.t.Fatalf("the server asked for no grace of %v", want)
	}
	return grace{}
}

// ends is the server's result, which it gives only once the test did what
// it takes.
func (s *gracedServer) ends() error {
	s.t.Helper()
	select {
	case s.idle = <-s.returned:
		return <-s.done
	case <-time.After(5 * time.Second):
		s.t.Fatal("the server did not end")
	}
	return nil
}

func (s *gracedServer) running() {
	s.t.Helper()
	select {
	case <-s.returned:
		s.t.Fatalf("the server ended before its grace did: %v", <-s.done)
	case <-time.After(30 * time.Millisecond):
	}
}

// settled waits for the server's reader and writer to end, once the test
// let the answer in progress go and closed the input: nothing of the
// server is left behind then, and it wrote only want.
func (s *gracedServer) settled(want ...string) {
	s.t.Helper()
	_ = s.in.Close()
	_ = s.source.Close()
	select {
	case s.out.proceed <- nil:
	case <-time.After(5 * time.Second):
		s.t.Fatal("the answer in progress was not being written")
	}
	s.wait(s.idle, "the server's reader and writer outlived it")
	close(s.out.lines)
	var got []string
	for line := range s.out.lines {
		got = append(got, line)
	}
	if !slices.Equal(got, want) || len(s.out.began) != 0 {
		s.t.Fatalf("output = %q with %d more begun, want %q", got, len(s.out.began), want)
	}
}

// Once its input ended, a server waits for an answer to be taken for the
// drain grace and then ends without an error and without another answer.
func TestAnswerNotTakenAfterTheInputEnded(t *testing.T) {
	s := startGraced(t, 3)
	_ = s.in.Close()
	late := s.asks(drainGrace)
	s.running()
	late.fire <- time.Time{}
	if err := s.ends(); err != nil {
		t.Fatalf("serve = %v", err)
	}
	s.settled(graceAnswer)
}

// A context that ends while an answer waits leaves it the interrupt grace,
// whatever was left of a drain grace.
func TestAnswerNotTakenWhenTheContextEnds(t *testing.T) {
	for _, closed := range []bool{false, true} {
		s := startGraced(t, 2)
		var drain grace
		if closed {
			_ = s.in.Close()
			drain = s.asks(drainGrace)
		}
		s.cancel()
		late := s.asks(interruptGrace)
		if closed {
			// The grace it replaced no longer counts.
			drain.fire <- time.Time{}
		}
		s.running()
		late.fire <- time.Time{}
		if err := s.ends(); !errors.Is(err, context.Canceled) {
			t.Fatalf("input closed %v: serve = %v", closed, err)
		}
		s.settled(graceAnswer)
	}
}

// An answer taken within its grace is written whole. After the input ended
// each later answer has the grace again, so a reader that is only slow gets
// them all; after the context ended there is no later answer.
func TestAnswerTakenWithinItsGrace(t *testing.T) {
	s := startGraced(t, 3)
	_ = s.in.Close()
	for answer := range 3 {
		if answer != 0 {
			s.wait(s.out.began, "the server did not begin its next answer")
		}
		s.asks(drainGrace)
		if answer != 2 {
			s.out.proceed <- nil
		}
	}
	if len(s.returned) != 0 {
		t.Fatal("the server ended with an answer in progress")
	}
	s.out.proceed <- nil
	if err := s.ends(); err != nil {
		t.Fatalf("serve = %v", err)
	}
	if got := []string{<-s.out.lines, <-s.out.lines, <-s.out.lines}; !slices.Equal(got, []string{graceAnswer, graceAnswer, graceAnswer}) || len(s.out.began) != 0 {
		t.Fatalf("output = %q", got)
	}

	s = startGraced(t, 3)
	s.cancel()
	s.asks(interruptGrace)
	s.out.proceed <- nil
	if err := s.ends(); !errors.Is(err, context.Canceled) {
		t.Fatalf("serve = %v", err)
	}
	if got := <-s.out.lines; got != graceAnswer || len(s.out.began) != 0 {
		t.Fatalf("output = %q with %d more begun", got, len(s.out.began))
	}
}

// A write that fails during its grace is the server's error.
func TestAnswerRefusedWithinItsGrace(t *testing.T) {
	s := startGraced(t, 2)
	_ = s.in.Close()
	s.asks(drainGrace)
	broken := errors.New("broken pipe")
	s.out.proceed <- broken
	if err := s.ends(); !errors.Is(err, broken) || len(s.out.began) != 0 {
		t.Fatalf("serve = %v with %d more answers begun", err, len(s.out.began))
	}
}

// The requests that wait for a busy server are bounded: past the bound the
// server reads no further until it took one, and it takes them in order.
func TestReadAheadIsBounded(t *testing.T) {
	raw, lines := make(chan line), make(chan line)
	ended, stop := make(chan struct{}), make(chan struct{})
	finished := make(chan struct{})
	go func() {
		readAhead(raw, lines, ended, stop)
		close(finished)
	}()
	large := func(mark byte) line { return line{data: bytes.Repeat([]byte{mark}, MaxMessageBytes-lineCost)} }
	for mark := range byte(4) {
		select {
		case raw <- large('a' + mark):
		case <-time.After(5 * time.Second):
			t.Fatalf("line %d was not read ahead", mark)
		}
	}
	select {
	case raw <- large('e'):
		t.Fatal("a fifth megabyte was read ahead of a server that took none")
	case <-time.After(50 * time.Millisecond):
	}
	if got := <-lines; got.data[0] != 'a' {
		t.Fatalf("first line taken = %q", got.data[:1])
	}
	select {
	case raw <- large('e'):
	case <-time.After(5 * time.Second):
		t.Fatal("nothing was read after the server took a line")
	}
	// The end of the input is read like a line: once there is room.
	close(raw)
	select {
	case <-ended:
		t.Fatal("the end of the input was read ahead of a server that took no line")
	case <-time.After(50 * time.Millisecond):
	}
	if got := <-lines; got.data[0] != 'b' {
		t.Fatalf("second line taken = %q", got.data[:1])
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the end of the input was not told while lines waited")
	}
	for _, mark := range []byte("cde") {
		if got := <-lines; got.data[0] != mark || len(got.data) != MaxMessageBytes-lineCost {
			t.Fatalf("line taken = %q, want %q", got.data[:1], mark)
		}
	}
	if _, open := <-lines; open {
		t.Fatal("a line followed the last one")
	}
	<-finished

	// A server that returned leaves the lines that waited.
	raw, lines, ended, stop = make(chan line), make(chan line), make(chan struct{}), make(chan struct{})
	finished = make(chan struct{})
	go func() {
		readAhead(raw, lines, ended, stop)
		close(finished)
	}()
	raw <- line{data: []byte("x")}
	close(stop)
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("the read-ahead outlived its server")
	}
	select {
	case <-lines:
		t.Fatal("a stopped read-ahead delivered a line")
	default:
	}
}

// The graces fit the time the harnesses leave a server: Claude Code kills
// one half a second after its interrupt and Codex three seconds after it
// closed the input.
func TestGracesFitTheHarnesses(t *testing.T) {
	if interruptGrace <= 0 || interruptGrace > 300*time.Millisecond || drainGrace <= interruptGrace || drainGrace > 2500*time.Millisecond {
		t.Fatalf("graces = %v and %v", interruptGrace, drainGrace)
	}
}
