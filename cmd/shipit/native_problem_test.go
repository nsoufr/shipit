package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

// A CLI that failed to answer the daemon's checks is not called an old one.
func TestTask78NativeOpenReasonCoversASilentCLI(t *testing.T) {
	dir := t.TempDir()
	codex := filepath.Join(dir, "codex")
	for name, script := range map[string]string{
		"probe failed":      "exit 9",
		"probe did not end": "exec /bin/sleep 30",
		"help failed":       `[ "$1" = --version ] || exit 9; echo 'codex-cli 0.179.0'`,
		"old release":       "echo 'codex-cli 0.173.0'",
	} {
		t.Run(name, func(t *testing.T) {
			sessionOK(t, os.WriteFile(codex, []byte("#!/bin/sh\n"+script+"\n"), 0700))
			_, err := harness.NativeCommand(t.Context(), "codex", codex, cliNativeUUID, dir, "xterm")
			got := diagnose(err)
			// The daemon's reply does not tell these apart.
			if got.Code != "native_cli" || !strings.Contains(got.Message, "is not one of these releases, lacks the resume options Shipit uses, "+
				"or failed to answer --version or --help in time") {
				t.Fatalf("%v is explained as %+v", err, got)
			}
		})
	}
}
