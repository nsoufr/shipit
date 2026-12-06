package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const stoppedProperties = "Id=shipit.service\nLoadState=loaded\nActiveState=inactive\nSubState=dead\n" +
	"FragmentPath=/test dir/shipit.service\nDropInPaths=\nNeedDaemonReload=no\nType=notify\nNotifyAccess=main\nMainPID=0\nJob=\n"

func TestManagerProperties(t *testing.T) {
	stopped, err := parseState(stoppedProperties)
	must(t, err)
	if state, err := stopped.status(); state != "stopped" || err != nil || !stopped.owned("/test dir/shipit.service") {
		t.Fatalf("stopped unit %+v, %q %v", stopped, state, err)
	}
	for _, tc := range []struct {
		active, sub, pid, job, status string
		want                          error
	}{
		{"active", "running", "152", "", "running", nil},
		{"active", "exited", "0", "", "", ErrManagerOutput},
		{"active", "running", "0", "", "", ErrManagerOutput},
		{"inactive", "dead", "152", "", "", ErrManagerOutput},
		{"inactive", "dead", "0", "7", "pending", ErrPending},
		{"activating", "start", "152", "", "pending", ErrPending},
		{"deactivating", "stop-sigterm", "152", "", "pending", ErrPending},
		{"maintenance", "cleaning", "0", "", "pending", ErrPending},
		{"refreshing", "refresh-extensions", "152", "", "pending", ErrPending},
		{"reloading", "reload", "152", "", "pending", ErrPending},
		{"active", "running-revalidating", "152", "", "pending", ErrPending},
		{"inactive", "dead-before-auto-restart", "0", "", "pending", ErrPending},
		{"failed", "failed-before-auto-restart", "0", "", "pending", ErrPending},
		{"failed", "failed", "0", "", "failed", ErrFailed},
	} {
		state, err := parseState(managerProperties(tc.active, tc.sub, tc.pid, tc.job))
		var status string
		if err == nil {
			status, err = state.status()
		}
		if status != tc.status || !errors.Is(err, tc.want) {
			t.Errorf("%s/%s pid=%s job=%s: %q %v, want %q %v", tc.active, tc.sub, tc.pid, tc.job, status, err, tc.status, tc.want)
		}
	}
	for _, out := range []string{
		stoppedProperties + "MainPID=0\n",
		strings.Replace(stoppedProperties, "MainPID", "Unknown", 1),
		strings.Replace(stoppedProperties, "MainPID=0\n", "", 1),
		strings.Replace(stoppedProperties, "MainPID=", "MainPID", 1),
		strings.Replace(stoppedProperties, "MainPID=0", "MainPID=4294967296", 1),
		strings.Replace(stoppedProperties, "Job=", "Job=bad", 1),
		strings.Replace(stoppedProperties, "Id=shipit.service", "Id=unrelated.service", 1),
		strings.Replace(stoppedProperties, "LoadState=loaded", "LoadState=surprising", 1),
		strings.Replace(stoppedProperties, "ActiveState=inactive", "ActiveState=surprising", 1),
		strings.Replace(stoppedProperties, "SubState=dead", "SubState=dead\x1b", 1),
		strings.Replace(stoppedProperties, "NeedDaemonReload=no", "NeedDaemonReload=unknown", 1),
		stoppedProperties + "\x00",
		stoppedProperties + "\xff",
	} {
		_, err := parseState(out)
		assertError(t, err, ErrManagerOutput)
	}
}

func TestNotifyActivityConsistency(t *testing.T) {
	groups := []struct {
		active string
		subs   []string
		pid    string
	}{
		{"active", []string{"running", "running-revalidating"}, "421"},
		{"active", []string{"exited"}, "0"},
		{"inactive", []string{"dead", "dead-before-auto-restart", "dead-resources-pinned"}, "0"},
		{"failed", []string{"failed", "failed-before-auto-restart"}, "0"},
		{"activating", []string{"condition", "start-pre", "start", "start-post", "auto-restart", "auto-restart-queued"}, "0"},
		{"deactivating", []string{"stop", "stop-watchdog", "stop-sigterm", "stop-sigkill", "stop-post", "final-watchdog", "final-sigterm", "final-sigkill"}, "421"},
		{"reloading", []string{"reload", "reload-signal", "reload-notify", "reload-post"}, "421"},
		{"refreshing", []string{"refresh-extensions", "refresh-credentials", "mounting"}, "421"},
		{"maintenance", []string{"cleaning"}, "0"},
	}
	for _, group := range groups {
		for _, sub := range group.subs {
			for _, pair := range groups {
				_, err := parseState(managerProperties(pair.active, sub, group.pid, "19"))
				if wantMismatch := pair.active != group.active; wantMismatch != errors.Is(err, ErrManagerOutput) {
					t.Errorf("%s/%s: invalid=%v, got %v", pair.active, sub, wantMismatch, err)
				}
			}
			for _, edge := range []struct {
				pid   string
				valid bool
			}{
				{"0", sub != "running"},
				{"1", false},
				{"2", group.pid != "0" || sub == "start" || sub == "start-post"},
				{"4194303", group.pid != "0" || sub == "start" || sub == "start-post"},
				{"4194304", false},
			} {
				for _, job := range []string{"", "19"} {
					_, err := parseState(managerProperties(group.active, sub, edge.pid, job))
					if edge.valid && err != nil || !edge.valid && !errors.Is(err, ErrManagerOutput) {
						t.Errorf("%s/%s pid=%s job=%s: valid=%v, got %v", group.active, sub, edge.pid, job, edge.valid, err)
					}
				}
			}
		}
	}
	for _, tc := range []struct{ active, sub, pid string }{
		{"active", "running", "0"},
		{"active", "running", "4194304"},
		{"active", "running", "4294967295"},
		{"active", "exited", "421"},
		{"activating", "auto-restart", "421"},
		{"inactive", "dead", "421"},
		{"inactive", "dead-before-auto-restart", "421"},
		{"inactive", "dead-resources-pinned", "421"},
		{"failed", "failed", "421"},
		{"failed", "failed-before-auto-restart", "421"},
		{"failed", "unknown", "0"},
		{"maintenance", "cleaning", "421"},
	} {
		for _, job := range []string{"", "19"} {
			_, err := parseState(managerProperties(tc.active, tc.sub, tc.pid, job))
			if !errors.Is(err, ErrManagerOutput) {
				t.Errorf("%s/%s pid=%s job=%s: want manager output error, got %v", tc.active, tc.sub, tc.pid, job, err)
			}
		}
	}
	for _, pid := range []string{"2", "4194303"} {
		state, err := parseState(managerProperties("active", "running", pid, ""))
		must(t, err)
		if status, err := state.status(); status != "running" || err != nil {
			t.Errorf("valid PID %s: got %q, %v", pid, status, err)
		}
	}
}

func managerProperties(active, sub, pid, job string) string {
	return strings.NewReplacer("ActiveState=inactive", "ActiveState="+active, "SubState=dead", "SubState="+sub,
		"MainPID=0", "MainPID="+pid, "Job=", "Job="+job).Replace(stoppedProperties)
}

func testSystemctl(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "systemctl"), []byte("#!/bin/sh\n"+script+"\n"), 0700))
	t.Setenv("PATH", dir)
}

func TestManagerSubprocessBounds(t *testing.T) {
	m := manager{}
	t.Run("missing binary", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		_, err := m.observe(t.Context())
		assertError(t, err, ErrManagerUnavailable)
	})
	t.Run("cannot execute", func(t *testing.T) {
		dir := t.TempDir()
		must(t, os.WriteFile(filepath.Join(dir, "systemctl"), []byte("#!/absent/shipit-test-interpreter\n"), 0700))
		t.Setenv("PATH", dir)
		_, err := m.observe(t.Context())
		assertError(t, err, ErrManagerUnavailable)
	})
	t.Run("canceled before dispatch", func(t *testing.T) {
		invoked := filepath.Join(t.TempDir(), "manager-invoked")
		t.Setenv("SHIPIT_TEST_MANAGER_MARKER", invoked)
		testSystemctl(t, "printf 'manager invoked' > \"$SHIPIT_TEST_MANAGER_MARKER\"\nexit 98")
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		result := runManager(ctx, time.Second, showUnit, os.Pipe)
		if result.dispatched {
			t.Fatal("launched systemctl after cancellation")
		}
		assertError(t, result.err, context.Canceled)
		dispatched, err := m.change(ctx, startUnit)
		if dispatched || errors.Is(err, ErrUncertain) {
			t.Fatalf("canceled mutation reported a dispatch: dispatch=%v, error=%v", dispatched, err)
		}
		assertError(t, err, context.Canceled)
		result = runManager(t.Context(), 0, showUnit, os.Pipe)
		if result.dispatched {
			t.Fatal("launched systemctl after its deadline")
		}
		assertError(t, result.err, ErrManagerTimeout)
		if _, err := os.Stat(invoked); !os.IsNotExist(err) {
			t.Fatalf("manager invocation marker should be absent: %v", err)
		}
	})
	t.Run("blocking manager", func(t *testing.T) {
		testSystemctl(t, "while :; do :; done")
		result := runManager(t.Context(), 80*time.Millisecond, showUnit, os.Pipe)
		if !result.dispatched || result.exited {
			t.Fatal("expected the substituted systemctl to launch")
		}
		assertError(t, result.err, ErrManagerTimeout)
	})
	t.Run("oversized stdout and stderr", func(t *testing.T) {
		for _, redirect := range []string{"", " >&2"} {
			t.Run(fmt.Sprintf("redirect %q", redirect), func(t *testing.T) {
				for _, exit := range []string{"0", "1"} {
					testSystemctl(t, "if [ \"$5\" = '--property=Version' ]; then exit 9; fi\n"+
						"/usr/bin/head -c 32769 /dev/zero"+redirect+"\nexit "+exit)
					_, err := m.observe(t.Context())
					assertError(t, err, ErrManagerOutput)
					if commandTerminated(err) || errors.Is(err, ErrManagerCommand) {
						t.Fatalf("ordinary overflow was treated as interruption: %v", err)
					}
				}
			})
		}
	})
	t.Run("oversized output and signal keep both causes", func(t *testing.T) {
		for _, redirect := range []string{"", " >&2"} {
			t.Run(fmt.Sprintf("redirect %q", redirect), func(t *testing.T) {
				testSystemctl(t, "/usr/bin/head -c 32769 /dev/zero"+redirect+"\nkill -TERM $$")
				result := runManager(t.Context(), time.Second, showUnit, os.Pipe)
				if !result.dispatched || result.exited || len(result.stdout) > outputLimit || !commandTerminated(result.err) {
					t.Fatalf("dispatch=%v, normal exit=%v, output bytes=%d, error=%v", result.dispatched, result.exited, len(result.stdout), result.err)
				}
				assertError(t, result.err, ErrManagerOutput)
				assertError(t, result.err, ErrManagerCommand)
			})
		}
	})
	t.Run("manager’s copied handles cannot keep caller waiting", func(t *testing.T) {
		testSystemctl(t, "/bin/sleep 1 &\nexit 0")
		result := runManager(t.Context(), 3*time.Second, showUnit, os.Pipe)
		if !result.dispatched || !result.exited {
			t.Fatal("expected the substituted systemctl to launch")
		}
		assertError(t, result.err, ErrManagerTimeout)
	})
	t.Run("manager terminated", func(t *testing.T) {
		testSystemctl(t, "kill -KILL $$")
		_, err := m.observe(t.Context())
		assertError(t, err, ErrManagerCommand)
		dispatched, err := m.change(t.Context(), startUnit)
		if !dispatched {
			t.Fatal("lost the dispatch marker")
		}
		assertError(t, err, ErrUncertain)
	})
}

func TestManagerPipeAllocationFailure(t *testing.T) {
	testSystemctl(t, "exit 98")
	reader, writer, err := os.Pipe()
	must(t, err)
	t.Cleanup(func() {
		_ = reader.Close()
		_ = writer.Close()
	})
	want := errors.New("cannot allocate second pipe")
	opened := false
	result := runManager(t.Context(), time.Second, showUnit, func() (*os.File, *os.File, error) {
		if opened {
			return nil, nil, want
		}
		opened = true
		return reader, writer, nil
	})
	if result.dispatched {
		t.Fatal("launched systemctl before both output pipes were ready")
	}
	assertError(t, result.err, ErrManagerUnavailable)
	assertError(t, result.err, want)
	for _, file := range []*os.File{reader, writer} {
		_, err := file.Stat()
		assertError(t, err, os.ErrClosed)
	}
}

func TestManagerVersionProbe(t *testing.T) {
	for _, tc := range []struct {
		name, probe string
		want        error
	}{
		{"missing session", "exit 1", ErrManagerUnavailable},
		{"interrupted probe", "kill -TERM $$", ErrManagerCommand},
		{"manager rejects query", "printf 'Version=252 (test)\\n'", ErrManagerCommand},
		{"malformed output", "printf 'Version=252\\nUnexpected=payload\\n'", ErrManagerOutput},
		{"oversized output", "/usr/bin/head -c 32769 /dev/zero", ErrManagerOutput},
		{"oversized output with ordinary rejection", "/usr/bin/head -c 32769 /dev/zero; exit 1", ErrManagerOutput},
		{"oversized output with interruption", "/usr/bin/head -c 32769 /dev/zero; kill -TERM $$", ErrManagerCommand},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testSystemctl(t, "if [ \"$5\" = '--property=Version' ]; then "+tc.probe+"; else exit 1; fi")
			_, err := (manager{}).observe(t.Context())
			assertError(t, err, tc.want)
		})
	}
}

func TestManagerDrainAndOversizedOutput(t *testing.T) {
	for _, tc := range []struct {
		name, outputRedirect, sleepRedirect, exit string
	}{
		{"normal exit", " >&2", " 2>/dev/null", "0"},
		{"ordinary rejection", "", " >/dev/null", "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testSystemctl(t, "/usr/bin/head -c 65536 /dev/zero"+tc.outputRedirect+
				"\n/bin/sleep 1"+tc.sleepRedirect+" &\nexit "+tc.exit)
			m := manager{}
			result := runManager(t.Context(), time.Second, showUnit, os.Pipe)
			if !result.dispatched || !result.exited {
				t.Fatal("expected the synthetic manager to launch and exit normally")
			}
			assertError(t, result.err, ErrManagerTimeout)
			assertError(t, result.err, ErrManagerOutput)
			var exit *exec.ExitError
			if tc.exit == "2" && (!errors.As(result.err, &exit) || exit.ExitCode() != 2) {
				t.Fatalf("lost the normal process exit: %v", result.err)
			}
			_, err := m.observe(t.Context())
			var failure Failure
			if !errors.As(err, &failure) || failure != ErrManagerTimeout {
				t.Fatalf("interrupted preflight observation reported %v", err)
			}
			dispatched, err := m.change(t.Context(), startUnit)
			if !dispatched {
				t.Fatal("expected dispatch before the pipe deadline")
			}
			assertError(t, err, ErrUncertain)
			assertError(t, err, ErrManagerTimeout)
		})
	}
}

func TestManagerDoesNotInterruptOversizedWriter(t *testing.T) {
	for _, redirect := range []string{"", " >&2"} {
		// With a closed pipe this writer receives SIGPIPE before it exits normally.
		testSystemctl(t, "exec /usr/bin/head -c 1048576 /dev/zero"+redirect)
		result := runManager(t.Context(), time.Second, startUnit, os.Pipe)
		if !result.dispatched || !result.exited || commandTerminated(result.err) {
			t.Fatalf("ordinary oversized output interrupted the writer: dispatch=%v, normal exit=%v, error=%v", result.dispatched, result.exited, result.err)
		}
		dispatched, err := (manager{}).change(t.Context(), startUnit)
		if !dispatched || errors.Is(err, ErrUncertain) {
			t.Fatalf("ordinary oversized output interrupted the mutation: dispatch=%v, error=%v", dispatched, err)
		}
		assertError(t, err, ErrManagerOutput)
	}
}

func TestServiceInterruptedObservation(t *testing.T) {
	for _, base := range []error{context.Canceled, context.DeadlineExceeded, ErrManagerTimeout} {
		err := afterChange(base)
		assertError(t, err, base)
		assertError(t, err, ErrUncertain)
	}
	assertError(t, afterChange(ErrManagerOutput), ErrManagerOutput)
	if ErrManagerOutput.Error() != "service_manager_output" {
		t.Fatal("manager output error does not expose its stable code")
	}
}
