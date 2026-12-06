package service

import (
	"context"
	"errors"
	"fmt"
	"os"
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
		{"refreshing", "running", "152", "", "pending", ErrPending},
		{"reloading", "reload", "152", "", "pending", ErrPending},
		{"failed", "failed", "0", "", "failed", ErrFailed},
	} {
		out := strings.NewReplacer("ActiveState=inactive", "ActiveState="+tc.active,
			"SubState=dead", "SubState="+tc.sub, "MainPID=0", "MainPID="+tc.pid, "Job=", "Job="+tc.job).Replace(stoppedProperties)
		state, err := parseState(out)
		must(t, err)
		status, err := state.status()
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
		testSystemctl(t, "exit 98")
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, launched, err := m.run(ctx, time.Second, showUnit)
		if launched {
			t.Fatal("launched systemctl after cancellation")
		}
		assertError(t, err, context.Canceled)
		_, launched, err = m.run(t.Context(), 0, showUnit)
		if launched {
			t.Fatal("launched systemctl after its deadline")
		}
		assertError(t, err, ErrManagerTimeout)
	})
	t.Run("blocking manager", func(t *testing.T) {
		testSystemctl(t, "while :; do :; done")
		_, launched, err := m.run(t.Context(), 80*time.Millisecond, showUnit)
		if !launched {
			t.Fatal("expected the substituted systemctl to launch")
		}
		assertError(t, err, ErrManagerTimeout)
	})
	t.Run("oversized stdout and stderr", func(t *testing.T) {
		for _, redirect := range []string{"", " >&2"} {
			t.Run(fmt.Sprintf("redirect %q", redirect), func(t *testing.T) {
				testSystemctl(t, "/usr/bin/head -c 32769 /dev/zero"+redirect)
				_, err := m.observe(t.Context())
				assertError(t, err, ErrManagerOutput)
			})
		}
	})
	t.Run("manager’s copied handles cannot keep caller waiting", func(t *testing.T) {
		testSystemctl(t, "/bin/sleep 1 &\nexit 0")
		_, launched, err := m.run(t.Context(), 3*time.Second, showUnit)
		if !launched {
			t.Fatal("expected the substituted systemctl to launch")
		}
		assertError(t, err, ErrManagerTimeout)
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

func TestManagerVersionProbe(t *testing.T) {
	for _, tc := range []struct {
		name, probe string
		want        error
	}{
		{"missing session", "exit 1", ErrManagerUnavailable},
		{"manager rejects query", "printf 'Version=252 (test)\\n'", ErrManagerCommand},
		{"malformed output", "printf 'Version=252\\nUnexpected=payload\\n'", ErrManagerOutput},
		{"oversized output", "/usr/bin/head -c 32769 /dev/zero", ErrManagerOutput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testSystemctl(t, "if [ \"$5\" = '--property=Version' ]; then "+tc.probe+"; else exit 1; fi")
			_, err := (manager{}).observe(t.Context())
			assertError(t, err, tc.want)
		})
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
