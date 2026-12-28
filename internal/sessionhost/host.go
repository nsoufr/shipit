// Package sessionhost runs the interactive harness sessions the overview
// dispatches. A host starts a session, shows it in this terminal until the
// person leaves it or it ends, lists the sessions it still runs and ends
// them. Nothing about them is workflow state: the host is the only source
// of what is running.
//
// Tmux keeps sessions running in the background on a dedicated server. The
// daemon starts and ends the sessions there, and the overview lists them
// and attaches to them. Foreground runs a session in this terminal until it
// exits, as before background sessions existed. A future Shipit-owned host,
// such as PTYs the daemon holds, implements the same Host and replaces Tmux
// without changes to the overview.
package sessionhost

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/contribyard/shipit/internal/flow"
)

var (
	// ErrUnavailable is a host that cannot run sessions here.
	ErrUnavailable = errors.New("session host unavailable")
	// ErrNotFound is a session the host does not run.
	ErrNotFound = errors.New("session not found")
	// ErrNoServer is a host whose server does not exist, so it runs no
	// session: every session is not found.
	ErrNoServer = fmt.Errorf("%w: no session server", ErrNotFound)
	// ErrUncertain is a start that failed after the host was asked to
	// create the session, which may exist. Start then names the session.
	ErrUncertain = errors.New("session may have started")
	// ErrSpec is a session request a host refuses before it starts.
	ErrSpec = errors.New("invalid session spec")
)

// Labels say what a session is for. Hosts keep them with the session, so
// listing needs nothing that Shipit persisted. Every value is a short
// lowercase identifier.
type Labels struct {
	Project string
	Task    string
	Harness string
	// Kind is the phase skill the session started with, custom, or resume.
	Kind string
	// Phase is the recorded phase at launch. Older sessions omit it.
	Phase string
	// Conversation is the harness conversation's UUID when Shipit knows
	// it: a Claude dispatch names it, and a resume reopens it. Optional.
	Conversation string
	// DispatchToken identifies a fresh launch independently of the harness.
	DispatchToken string
	Run           string
}

// Spec is one session to start: the exact argument vector, environment and
// working directory of its process, never shell text.
type Spec struct {
	Dir    string
	Argv   []string
	Env    []string
	Labels Labels
	// Name is the session's name where the host names sessions. The host
	// refuses a name one of its sessions has. Empty lets it choose.
	Name string
	// Title is shown where the host has a status line.
	Title     string
	StatusDir string
}

// Session is one session a host started.
type Session struct {
	ID      string
	Labels  Labels
	Dir     string
	Started time.Time
	// Server is the process ID of the server that runs the session, when
	// the host has one and reported it.
	Server int
}

// Ending is why Attach returned.
type Ending int

const (
	// Exited is a session whose process ended.
	Exited Ending = iota
	// Detached is a session the person left running.
	Detached
)

// Terminal is the terminal a session is shown in.
type Terminal struct{ In, Out, Err *os.File }

// Host runs sessions. List reports only sessions this host started for
// Shipit. Attach blocks until the person detaches or the session ends.
type Host interface {
	Available() error
	Start(ctx context.Context, spec Spec) (Session, error)
	List(ctx context.Context) ([]Session, error)
	Attach(ctx context.Context, id string, term Terminal) (Ending, error)
	Kill(ctx context.Context, id string) error
}

// ExitError is a session process that exited unsuccessfully. Code is -1
// when a signal ended it.
type ExitError struct {
	Code   int
	Signal syscall.Signal
}

func (e *ExitError) Error() string {
	if e.Code < 0 {
		return "session ended by " + e.Signal.String()
	}
	return fmt.Sprintf("session exited with status %d", e.Code)
}

// validLabel is 1 to 64 lowercase letters, digits and dashes that starts
// with a letter or digit, so it is safe in names and host options.
func validLabel(s string) bool {
	return len(s) > 0 && len(s) <= 64 && s[0] != '-' && !strings.ContainsFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-')
	})
}

func (l Labels) valid() bool {
	return validLabel(l.Project) && validLabel(l.Task) && validLabel(l.Harness) && (validLabel(l.Kind) || l.Run != "" && flow.ValidName(l.Kind)) &&
		(l.Run == "" || strings.HasPrefix(l.Run, "run_") && validLabel(strings.TrimPrefix(l.Run, "run_"))) &&
		(l.Conversation == "" || validLabel(l.Conversation)) &&
		(l.DispatchToken == "" || validLabel(l.DispatchToken)) && (l.Phase == "" || flow.ValidName(l.Phase))
}

func (s Spec) validate() error {
	if !filepath.IsAbs(s.Dir) || strings.ContainsFunc(s.Dir, unicode.IsControl) || len(s.Argv) == 0 ||
		!filepath.IsAbs(s.Argv[0]) || !s.Labels.valid() {
		return ErrSpec
	}
	return nil
}
