package sessionhost

import (
	"context"
	"strconv"
	"sync"
	"time"
)

// Foreground runs each session in this terminal until it exits, for when no
// background host is available. Start only prepares the session; Attach
// runs it. Nothing keeps running after Attach, so List is always empty.
type Foreground struct {
	mu      sync.Mutex
	next    int
	pending map[string]Spec
}

func NewForeground() *Foreground { return &Foreground{pending: map[string]Spec{}} }

// Available always holds: every terminal can run a session in the foreground.
func (*Foreground) Available() error { return nil }

func (f *Foreground) Start(_ context.Context, spec Spec) (Session, error) {
	if err := spec.validate(); err != nil {
		return Session{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	id := "foreground-" + strconv.Itoa(f.next)
	f.pending[id] = spec
	return Session{ID: id, Labels: spec.Labels, Dir: spec.Dir, Started: time.Now()}, nil
}

func (*Foreground) List(context.Context) ([]Session, error) { return nil, nil }

// Attach runs a started session in term until its process exits.
func (f *Foreground) Attach(_ context.Context, id string, term Terminal) (Ending, error) {
	spec, err := f.take(id)
	if err != nil {
		return Exited, err
	}
	return Exited, runInTerminal(command(context.Background(), spec.Argv, spec.Env, spec.Dir), term)
}

// Kill discards a started session that has not run.
func (f *Foreground) Kill(_ context.Context, id string) error {
	_, err := f.take(id)
	return err
}

func (f *Foreground) take(id string) (Spec, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	spec, ok := f.pending[id]
	if !ok {
		return Spec{}, ErrNotFound
	}
	delete(f.pending, id)
	return spec, nil
}
