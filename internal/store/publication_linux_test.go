package store

import (
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

func TestPublicationDoesNotUnlinkConsumedStage(t *testing.T) {
	for _, operation := range []string{"initialize", "backup", "restore"} {
		t.Run(operation, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "published.db")
			source := filepath.Join(t.TempDir(), "source.db")
			if operation != "initialize" {
				db := openStore(t, source)
				write(t, db, []Change{{Namespace: "runs", Key: "job", Value: []byte("snapshot")}},
					[]NewEvent{{Namespace: "runs", Data: []byte("snapshot")}})
				must(t, db.Close())
			}
			if operation == "restore" {
				db := openStore(t, path)
				write(t, db, []Change{{Namespace: "runs", Key: "job", Value: []byte("later")}},
					[]NewEvent{{Namespace: "runs", Data: []byte("later")}})
				must(t, db.Close())
			}
			child := exec.Command(os.Args[0], "-test.run=^TestPublicationFaultChild$")
			child.Env = append(os.Environ(), "SHIPIT_TEST_PUBLICATION="+operation,
				"SHIPIT_TEST_PUBLICATION_PATH="+path, "SHIPIT_TEST_PUBLICATION_SOURCE="+source)
			if out, err := child.CombinedOutput(); err != nil {
				t.Errorf("published operation failed: %v\n%s", err, out)
			}
			_, err := os.Stat(path)
			must(t, err)
			db := openStore(t, path)
			if operation != "initialize" {
				requireRecord(t, db, "runs", "job", "snapshot")
				requireEvents(t, db, 0, 5, Event{1, "runs", []byte("snapshot")})
			}
			requireNoStages(t, dir)
		})
	}
}

func TestPublicationFaultChild(t *testing.T) {
	operation := os.Getenv("SHIPIT_TEST_PUBLICATION")
	if operation == "" {
		return
	}
	path := os.Getenv("SHIPIT_TEST_PUBLICATION_PATH")
	source := os.Getenv("SHIPIT_TEST_PUBLICATION_SOURCE")
	var db *Store
	if operation == "backup" {
		db = openStore(t, source)
	}
	// Constrain unlinkat on the pinned publication directory in this child
	// thread. The next descriptor opened by the operation is the directory.
	runtime.LockOSThread()
	dir, err := os.Open(filepath.Dir(path))
	must(t, err)
	fd := uint32(dir.Fd())
	// seccomp_data stores the descriptor in the low half of a 64-bit argument.
	fdOffset := uint32(16)
	if binary.NativeEndian.Uint16([]byte{0, 1}) == 1 {
		fdOffset += 4
	}
	filter := []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: unix.SYS_UNLINKAT, Jf: 3},
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: fdOffset},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: fd, Jf: 1},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EIO)},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
	}
	prog := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	must(t, unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0))
	must(t, unix.Prctl(unix.PR_SET_SECCOMP, unix.SECCOMP_MODE_FILTER, uintptr(unsafe.Pointer(&prog)), 0, 0))
	wantError(t, unix.Unlinkat(int(fd), ".shipit-store-fault-control", 0), syscall.EIO)
	must(t, dir.Close())

	switch operation {
	case "initialize":
		db, err = Open(path)
	case "backup":
		err = db.Backup(path)
	case "restore":
		err = Restore(path, source)
	default:
		t.Fatalf("unknown publication operation %q", operation)
	}
	if err != nil {
		t.Fatalf("publication returned %v (EIO=%t, ErrPublished=%t)",
			err, errors.Is(err, syscall.EIO), errors.Is(err, ErrPublished))
	}
	if db != nil {
		must(t, db.Close())
	}
}
