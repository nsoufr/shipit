package sessionhost

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func TestManagedTerminalRejectsMissingStatusDirectory(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	if err := runManagedTerminal(nil, Terminal{}, missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("managed terminal returned %v for missing status directory", err)
	}
}

func TestManagedTerminalWithholdsExitReceiptWhileGroupIsLive(t *testing.T) {
	checkManagedTerminalGroup(t, false)
}

func TestManagedTerminalStopsWholeProcessGroup(t *testing.T) {
	checkManagedTerminalGroup(t, true)
}

func checkManagedTerminalGroup(t *testing.T, stop bool) {
	t.Helper()
	dir := t.TempDir()
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	ok(t, err)
	defer null.Close()

	control, release, err := os.Pipe()
	ok(t, err)
	defer control.Close()
	defer release.Close()
	script := harness(t, dir, "parent", `printf '%s' "$$" > pid.tmp
mv pid.tmp pid
read -r proceed <&3
exit 7`)
	cmd := exec.CommandContext(t.Context(), script)
	cmd.Dir = dir
	cmd.ExtraFiles = []*os.File{control}
	finished := make(chan error, 1)
	go func() {
		finished <- runManagedTerminal(cmd, Terminal{null, null, null}, dir)
	}()
	await(t, filepath.Join(dir, ManagedStarted), "")

	deadline := time.Now().Add(5 * time.Second)
	var raw []byte
	for {
		raw, err = os.ReadFile(filepath.Join(dir, "pid"))
		if err == nil || time.Now().After(deadline) {
			ok(t, err)
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	pid, err := strconv.Atoi(string(raw))
	ok(t, err)
	descendant := exec.CommandContext(t.Context(), "/bin/sleep", "60")
	descendant.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pid}
	ok(t, descendant.Start())
	defer descendant.Process.Kill()
	reaped := make(chan error, 1)
	go func() { reaped <- descendant.Wait() }()
	if stop {
		ok(t, os.WriteFile(filepath.Join(dir, ManagedStop), nil, 0600))
		select {
		case err := <-reaped:
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != -1 {
				t.Fatalf("managed descendant was not killed: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("managed stop left a descendant alive")
		}
	} else {
		_, err := release.WriteString("proceed\n")
		ok(t, err)
	}
	select {
	case err := <-finished:
		var exit *ExitError
		want := 7
		if stop {
			want = -1
		}
		if !errors.As(err, &exit) || exit.Code != want {
			t.Fatalf("managed terminal exit = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("managed terminal did not finish checking the process group")
	}
	if stop {
		await(t, filepath.Join(dir, ManagedExit), "-1")
		return
	}
	if _, err := os.Stat(filepath.Join(dir, ManagedExit)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("exit receipt present with a live process group: %v", err)
	}
	ok(t, descendant.Process.Kill())
	<-reaped
}

func TestManagedProcessWaitCannotConfirmAnUnqueryableChild(t *testing.T) {
	dir, err := os.OpenRoot(t.TempDir())
	ok(t, err)
	defer dir.Close()
	wait := func(_ int, _ *syscall.WaitStatus, _ int, _ *syscall.Rusage) (int, error) {
		return -1, syscall.ECHILD
	}
	code, err := waitManagedProcess(42, dir, wait)
	if code != -3 || !errors.Is(err, syscall.ECHILD) {
		t.Fatalf("managed child wait = (%d, %v), want uncertain exit", code, err)
	}
}

func TestManagedTerminalRecordsCleanExit(t *testing.T) {
	dir := t.TempDir()
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	ok(t, err)
	defer null.Close()
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "exit 0")
	ok(t, runManagedTerminal(cmd, Terminal{null, null, null}, dir))
	await(t, filepath.Join(dir, ManagedExit), "0")
}

func TestManagedTerminalContinuesStoppedHarness(t *testing.T) {
	dir := t.TempDir()
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	ok(t, err)
	defer null.Close()
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "kill -STOP 0; exit 7")
	finished := make(chan error, 1)
	go func() {
		finished <- runManagedTerminal(cmd, Terminal{null, null, null}, dir)
	}()
	select {
	case err := <-finished:
		var exit *ExitError
		if !errors.As(err, &exit) || exit.Code != 7 {
			t.Fatalf("stopped harness exit = %v, want code 7", err)
		}
	case <-time.After(3 * time.Second):
		ok(t, os.WriteFile(filepath.Join(dir, ManagedStop), nil, 0600))
		select {
		case <-finished:
		case <-time.After(3 * time.Second):
		}
		t.Fatal("managed terminal did not continue the stopped harness")
	}
	await(t, filepath.Join(dir, ManagedExit), "7")
}
