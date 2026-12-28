package mcp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"time"
)

// heldOutput is an output whose reader takes nothing until release closes,
// as a harness that stopped reading the server's standard output.
type heldOutput struct {
	began   chan struct{}
	release chan struct{}
	mu      sync.Mutex
	writes  [][]byte
}

func newHeldOutput() *heldOutput {
	return &heldOutput{began: make(chan struct{}, 64), release: make(chan struct{})}
}

func (w *heldOutput) Write(p []byte) (int, error) {
	w.began <- struct{}{}
	<-w.release
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writes = append(w.writes, bytes.Clone(p))
	return len(p), nil
}

func (w *heldOutput) taken() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var lines []string
	for _, each := range w.writes {
		lines = append(lines, string(each))
	}
	return lines
}

// A server whose answer nobody takes ends with its context and with its
// input all the same, and writes nothing but the one whole line it had
// begun.
func TestServeEndsWhileAnAnswerIsNotTaken(t *testing.T) {
	const ping = `{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n"
	const answer = `{"jsonrpc":"2.0","id":1,"result":{}}` + "\n"
	for _, tc := range []struct {
		name string
		end  func(cancel context.CancelFunc, in *io.PipeWriter)
		want error
	}{
		{"canceled", func(cancel context.CancelFunc, _ *io.PipeWriter) { cancel() }, context.Canceled},
		{"input closed", func(_ context.CancelFunc, in *io.PipeWriter) { _ = in.Close() }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			inRead, inWrite := io.Pipe()
			out := newHeldOutput()
			var release sync.Once
			defer release.Do(func() { close(out.release) })
			done := make(chan error, 1)
			go func() {
				done <- Server{}.Serve(ctx, inRead, out)
				_ = inRead.Close()
			}()
			// Two more requests wait behind the answer that is not taken.
			if _, err := io.WriteString(inWrite, ping+ping+ping); err != nil {
				t.Fatal(err)
			}
			select {
			case <-out.began:
			case <-time.After(5 * time.Second):
				t.Fatal("the server did not begin its answer")
			}
			tc.end(cancel, inWrite)
			select {
			case err := <-done:
				if !errors.Is(err, tc.want) || tc.want == nil && err != nil {
					t.Fatalf("Serve = %v, want %v", err, tc.want)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the server outlived its end while its answer was not taken")
			}
			// The reader comes back: the line in progress arrives whole and
			// nothing follows it.
			release.Do(func() { close(out.release) })
			deadline := time.After(5 * time.Second)
			for len(out.taken()) == 0 {
				select {
				case <-deadline:
					t.Fatal("the answer in progress was never written")
				case <-time.After(time.Millisecond):
				}
			}
			select {
			case <-out.began:
				t.Fatal("a server that ended began another answer")
			case <-time.After(50 * time.Millisecond):
			}
			if got := out.taken(); !slices.Equal(got, []string{answer}) {
				t.Fatalf("output = %q, want one whole line", got)
			}
		})
	}
}
