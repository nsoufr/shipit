package daemon

import (
	"errors"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

func TestDaemonRuntimeLockHandsOffWithRetainedDescriptor(t *testing.T) {
	dir := t.TempDir()
	owner, err := lockRuntime(dir)
	check(t, err)
	t.Cleanup(func() { _ = owner.Close() })
	// A duplicate shares the same open file description as a pre-exec fork.
	fd, err := unix.FcntlInt(owner.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	check(t, err)
	inherited := os.NewFile(uintptr(fd), "inherited runtime ownership")
	t.Cleanup(func() { _ = inherited.Close() })
	assertExclusive := func() {
		t.Helper()
		contender, err := lockRuntime(dir)
		if err == nil {
			check(t, contender.Close())
			t.Fatal("an independent contender acquired the live runtime lock")
		}
		if !errors.Is(err, ErrSocketInUse) {
			t.Fatalf("unexpected reservation error: %v", err)
		}
	}

	assertExclusive()
	check(t, releaseRuntimeLock(owner))
	successor, err := lockRuntime(dir)
	check(t, err)
	t.Cleanup(func() { _ = successor.Close() })
	assertExclusive()
	check(t, inherited.Close())
	assertExclusive()
	check(t, releaseRuntimeLock(successor))

	reopened, err := lockRuntime(dir)
	check(t, err)
	check(t, releaseRuntimeLock(reopened))
	err = releaseRuntimeLock(reopened)
	if !errors.Is(err, unix.EBADF) || !errors.Is(err, os.ErrClosed) {
		t.Fatalf("runtime lock release lost its unlock or close error: %v", err)
	}
}
