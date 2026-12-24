package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/tracking"
)

// The overview gives a refused native open the reason the CLI gives for the
// same error. Where the outcome is uncertain or the reviewed subject
// changed, it keeps its own text, which says what to check before acting
// again.
func TestTask78NativeOpenReasons(t *testing.T) {
	message := func(err error) string {
		t.Helper()
		var known problem
		if err := nativeProblem(err); err == nil || !errors.As(err, &known) {
			return ""
		}
		return known.Message
	}
	for _, tc := range []struct {
		err  error
		part string
	}{
		{tracking.ErrNativeMissing, "No verified continuation"},
		{tracking.ErrNativeAmbiguous, "Several prior runs"},
		{tracking.ErrNativeUnsupported, "no supported exact native session identity"},
		{tracking.ErrNativeInvalid, "no supported exact native session identity"},
		{tracking.ErrNativeWorkspace, "owned workspace is unavailable"},
		{tracking.ErrNativeBusy, "cannot start another native session"},
		{daemon.ErrNativeClients, "cannot start another native session"},
		{harness.ErrNativeUnavailable, "could not find the codex or claude command"},
		{harness.ErrNativeIncompatible, "Codex 0.174.0 or later"},
		{daemon.ErrNativeTerminal, "foreground terminal"},
		{daemon.ErrUnavailable, "local daemon is unavailable"},
		{daemon.ErrProtocol, "incompatible response"},
		{daemon.ErrUnsafePath, "unsafe"},
		{tracking.ErrInvalid, "invalid input"},
		{context.Canceled, "interrupted"},
		{problem{"native_exit_failed", "The native provider exited with status 3.", 1}, "exited with status 3"},
	} {
		err := fmt.Errorf("open: %w", tc.err)
		if got := message(err); !strings.Contains(got, tc.part) || got != diagnose(err).Message {
			t.Errorf("%v: %q, want the CLI's %q", tc.err, got, diagnose(err).Message)
		}
	}
	for _, err := range []error{nil, daemon.ErrNativeReply, errors.Join(daemon.ErrNativeReply, context.Canceled), daemon.ErrUncertainWrite,
		context.DeadlineExceeded, tracking.ErrConflict, tracking.ErrNotFound, errors.New("unknown")} {
		if got := nativeProblem(err); got != err || message(err) != "" {
			t.Errorf("%v became %v", err, got)
		}
	}
	if missing, old := diagnose(harness.ErrNativeUnavailable), diagnose(harness.ErrNativeIncompatible); missing.Code != "native_cli" || old.Code != "native_cli" ||
		missing.exit != 1 || old.exit != 1 || missing.Message == old.Message || !strings.Contains(old.Message, "Claude Code 2.1.337 or later") {
		t.Errorf("CLI problems %+v and %+v", missing, old)
	}
}
