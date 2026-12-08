package store

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
	"golang.org/x/sys/unix"
)

func TestUnsafePathsArePreserved(t *testing.T) {
	dir := t.TempDir()
	native := filepath.Join(dir, "native.db")
	must(t, openStore(t, native).Close())
	hard := filepath.Join(dir, "hard.db")
	must(t, os.Link(native, hard))
	sym := filepath.Join(dir, "symbolic.db")
	must(t, os.Symlink(native, sym))
	fifo := filepath.Join(dir, "fifo.db")
	must(t, unix.Mkfifo(fifo, 0600))
	public := filepath.Join(dir, "open-permissions.db")
	must(t, os.WriteFile(public, []byte("preserve this"), 0644))
	unsafeDir := filepath.Join(dir, "unsafe")
	must(t, os.Mkdir(unsafeDir, 0700))
	must(t, os.Chmod(unsafeDir, 0770))
	shadowed := filepath.Join(dir, "lock-symlink.db")
	must(t, os.Symlink(native, shadowed+".lock"))

	for _, tc := range []struct {
		path string
		want error
	}{
		{"", ErrInvalid},
		{"file\x00name", ErrInvalid},
		{filepath.Join(dir, "reserved.LOCK"), ErrInvalid},
		{filepath.Join(dir, ".shipit-store-do-not-open"), ErrInvalid},
		{filepath.Join(dir, "do-not-print-this", "missing.db"), fs.ErrNotExist},
		{filepath.Join(unsafeDir, "another.db"), ErrUnsafeFile},
		{native, ErrUnsafeFile},
		{hard, ErrUnsafeFile},
		{sym, ErrUnsafeFile},
		{fifo, ErrUnsafeFile},
		{public, ErrUnsafeFile},
		{shadowed, ErrUnsafeFile},
	} {
		_, err := Open(tc.path)
		wantError(t, err, tc.want)
		if strings.Contains(err.Error(), "do-not-print-this") {
			t.Fatalf("error exposed private path: %v", err)
		}
	}
	if got := readFile(t, public); string(got) != "preserve this" {
		t.Fatalf("unsafe existing file changed to %q", got)
	}

	must(t, os.Remove(hard))
	t.Chdir(dir)
	must(t, openStore(t, "native.db").Close())
}

func TestRestoreAndOpenHonorNativeDatabaseLocks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "live.db")
	backup := filepath.Join(dir, "snapshot.db")
	db := openStore(t, path)
	must(t, db.Backup(backup))
	must(t, db.Close())

	native, err := bolt.Open(path, 0600, &bolt.Options{Timeout: time.Second})
	must(t, err)
	defer native.Close()
	_, err = Open(path)
	wantError(t, err, ErrLocked)
	wantError(t, Restore(path, backup), ErrLocked)
	absent := filepath.Join(dir, "absent.db")
	wantError(t, Restore(absent, path), ErrLocked)
	wantError(t, Restore(path, ""), ErrLocked)
	must(t, native.Close())

	wantError(t, Restore(path, ""), ErrInvalid)
	wantError(t, Restore("", backup), ErrInvalid)
	badTarget := filepath.Join(dir, "symbolic.db")
	must(t, os.Symlink(path, badTarget))
	wantError(t, Restore(badTarget, backup), ErrUnsafeFile)
	wantError(t, db.Backup(""), ErrInvalid)
	backupLock := filepath.Join(dir, "blocked.db")
	must(t, os.Symlink(backup, backupLock+".lock"))
	wantError(t, db.Backup(backupLock), ErrUnsafeFile)
	wantError(t, Restore(path, path), ErrLocked)
	requireNoStages(t, dir)
}

func TestRestoreMigratesOnlyThePrivateCopy(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "legacy.db")
	path := filepath.Join(dir, "destination.db")
	fixture(t, legacy, 1, nil)
	original := readFile(t, legacy)
	must(t, Restore(path, legacy))
	must(t, os.Chmod(path, 0400))
	_, err := Open(path)
	wantError(t, err, fs.ErrPermission)
	must(t, os.Chmod(path, 0600))
	withBolt(t, path, true, func(tx *bolt.Tx) {
		if got := tx.Bucket([]byte("meta")).Get([]byte("version")); !bytes.Equal(got, number(2)) {
			t.Fatalf("restored schema version = %x", got)
		}
	})
	if !bytes.Equal(readFile(t, legacy), original) {
		t.Fatal("restore modified its source")
	}
	db := openStore(t, path)
	write(t, db, nil, []NewEvent{{Namespace: "runs", Data: []byte("run")}})
	requireEvents(t, db, 0, 10, Event{1, "runs", []byte("run")})
	requireNoStages(t, dir)
}

func TestSnapshotExtent(t *testing.T) {
	dir := t.TempDir()
	live, snapshot := filepath.Join(dir, "live.db"), filepath.Join(dir, "snapshot.db")
	db := openStore(t, live)
	value := bytes.Repeat([]byte("record"), 25000)
	write(t, db, []Change{{Namespace: "runs", Key: "job", Value: value}},
		[]NewEvent{{Namespace: "runs", Data: value}})
	must(t, db.Backup(snapshot))
	write(t, db, []Change{{Namespace: "runs", Key: "job", Value: []byte("later")}},
		[]NewEvent{{Namespace: "runs", Data: []byte("later")}})
	must(t, db.Close())

	complete, before := readFile(t, snapshot), readFile(t, live)
	short := filepath.Join(dir, "short.db")
	truncated := complete[:len(complete)-1]
	must(t, os.WriteFile(short, truncated, 0600))
	opened, openErr := Open(short)
	if opened != nil {
		must(t, opened.Close())
	}
	restoreErr := Restore(live, short)
	if !errors.Is(openErr, ErrCorrupt) || !errors.Is(restoreErr, ErrCorrupt) {
		t.Errorf("truncated snapshot errors: Open = %v, Restore = %v", openErr, restoreErr)
	}
	if !bytes.Equal(readFile(t, short), truncated) || !bytes.Equal(readFile(t, live), before) {
		t.Error("rejection modified the source or destination")
	}
	requireNoStages(t, dir)

	// Native bbolt files may have trailing allocated pages beyond the snapshot.
	must(t, os.Truncate(snapshot, int64(len(complete)+8192)))
	preallocated := readFile(t, snapshot)
	must(t, openStore(t, snapshot).Close())
	must(t, Restore(live, snapshot))
	if !bytes.Equal(readFile(t, snapshot), preallocated) {
		t.Fatal("restore modified the preallocated source")
	}
	db = openStore(t, live)
	requireRecord(t, db, "runs", "job", string(value))
	requireEvents(t, db, 0, 5, Event{1, "runs", value})
	repeated := filepath.Join(dir, "repeated.db")
	must(t, db.Backup(repeated))
	if got := readFile(t, repeated); len(got) != len(complete) {
		t.Fatalf("backup extent = %d, want %d", len(got), len(complete))
	}
}

func TestInspectionReturnsSafeStatError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private.db")
	fixture(t, path, currentVersion, nil)
	where, err := locate(path)
	must(t, err)
	defer where.close()
	db, _, err := where.openBolt(true, false)
	must(t, err)
	defer func() { must(t, db.Close()) }()
	file, err := os.Open(path)
	must(t, err)
	must(t, file.Close())

	_, err = inspectDatabase(db, file)
	if err != os.ErrClosed {
		t.Fatalf("inspection error = %v, want %v", err, os.ErrClosed)
	}
}

func TestBackupAndRestoreUsePhysicalParentWithoutCleaning(t *testing.T) {
	dir := t.TempDir()
	physical := filepath.Join(dir, "physical")
	must(t, os.MkdirAll(filepath.Join(physical, "child"), 0700))
	pointer := filepath.Join(dir, "pointer")
	must(t, os.Symlink(filepath.Join(physical, "child"), pointer))
	path := filepath.Join(physical, "data.db")
	alias := pointer + "/../data.db"
	db := openStore(t, path)
	_, err := Open(alias)
	wantError(t, err, ErrLocked)
	backup := pointer + "/../backup.db"
	must(t, db.Backup(backup))
	if _, err := os.Stat(filepath.Join(physical, "backup.db")); err != nil {
		t.Fatal(err)
	}
	wantError(t, Restore(alias, backup), ErrLocked)
	must(t, db.Close())
	target := pointer + "/../restored.db"
	must(t, Restore(target, backup))
	must(t, openStore(t, filepath.Join(physical, "restored.db")).Close())
}

func TestRealFilesystemWriteFailuresAndRecovery(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "legacy.db")
	live := filepath.Join(dir, "live.db")
	fixture(t, legacy, 1, func(tx *bolt.Tx) {
		// A multi-page event leaf makes migration require new pages instead
		// of fitting in the small free list of the original fixture.
		event := append([]byte("\x00\x04runs"), bytes.Repeat([]byte("x"), 128*1024)...)
		must(t, tx.Bucket([]byte("events")).Put(number(1), event))
	})
	var legacySize int64
	withBolt(t, legacy, true, func(tx *bolt.Tx) { legacySize = tx.Size() })
	must(t, os.Truncate(legacy, legacySize))
	sourceBefore := readFile(t, legacy)
	db := openStore(t, live)
	write(t, db, []Change{{Namespace: "runs", Key: "job", Value: []byte("initial")}},
		[]NewEvent{{Namespace: "runs", Data: []byte("created")}})
	must(t, db.Close())
	// Leave enough room to reach the database page write under the limit
	// instead of failing at bbolt's file-growth step.
	must(t, os.Truncate(live, 1024*1024))
	liveBefore := readFile(t, live)

	for _, operation := range []string{"initialize", "migrate", "write", "backup", "restore copy", "restore migration"} {
		t.Run(operation, func(t *testing.T) {
			checkWriteFault(t, dir, operation, uint64(legacySize))
			if !bytes.Equal(readFile(t, legacy), sourceBefore) {
				t.Fatal("failed operation modified the legacy file")
			}
			if !bytes.Equal(readFile(t, live), liveBefore) {
				t.Fatal("failed operation modified the live file")
			}
			for _, name := range []string{"new.db", "backup.db"} {
				if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("failed operation published %s: %v", name, err)
				}
			}
			requireNoStages(t, dir)
		})
	}

	db = openStore(t, live)
	requireRecord(t, db, "runs", "job", "initial")
	requireEvents(t, db, 0, 5, Event{1, "runs", []byte("created")})
	write(t, db, []Change{{Namespace: "runs", Key: "job", Value: []byte("recovered")}},
		[]NewEvent{{Namespace: "runs", Data: []byte("resumed")}})
	requireEvents(t, db, 1, 5, Event{2, "runs", []byte("resumed")})
	must(t, db.Close())
	must(t, Restore(live, legacy))
	must(t, openStore(t, live).Close())
}

func checkWriteFault(t *testing.T, dir, operation string, legacySize uint64) {
	t.Helper()
	live, legacy := filepath.Join(dir, "live.db"), filepath.Join(dir, "legacy.db")
	var current *Store
	if operation == "write" || operation == "backup" {
		current = openStore(t, live)
	}
	var limits unix.Rlimit
	must(t, unix.Getrlimit(unix.RLIMIT_FSIZE, &limits))
	originalLimit := limits
	limits.Cur = 1024
	if operation == "restore migration" {
		limits.Cur = legacySize + 1
	}
	signal.Ignore(syscall.SIGXFSZ)
	defer signal.Reset(syscall.SIGXFSZ)
	must(t, unix.Setrlimit(unix.RLIMIT_FSIZE, &limits))
	defer func() { must(t, unix.Setrlimit(unix.RLIMIT_FSIZE, &originalLimit)) }()
	var err error
	switch operation {
	case "initialize":
		_, err = Open(filepath.Join(dir, "new.db"))
	case "migrate":
		_, err = Open(legacy)
	case "write":
		err = current.Write([]Change{{Namespace: "runs", Key: "job", Value: []byte("unpublished")}},
			[]NewEvent{{Namespace: "runs", Data: []byte("failed")}})
	case "backup":
		err = current.Backup(filepath.Join(dir, "backup.db"))
	case "restore copy", "restore migration":
		err = Restore(live, legacy)
	default:
		t.Fatalf("unknown filesystem fault operation %q", operation)
	}
	if operation == "restore migration" {
		wantError(t, err, ErrStorage)
	} else if operation == "migrate" {
		if !errors.Is(err, syscall.EFBIG) {
			wantError(t, err, ErrStorage)
		}
	} else {
		wantError(t, err, syscall.EFBIG)
	}
	if strings.Contains(err.Error(), dir) {
		t.Fatalf("filesystem error exposed path: %v", err)
	}
}

func TestStageAndPublicationFailures(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "data.db")
	p, err := locate(path)
	must(t, err)
	defer p.close()
	_, err = p.stage(func(file *os.File) error { return syscall.EIO })
	wantError(t, err, syscall.EIO)
	requireNoStages(t, dir)

	name, err := p.stage(func(file *os.File) error {
		_, err := file.WriteString("complete backup")
		return err
	})
	must(t, err)
	must(t, p.publish(name, false))
	dirFile, err := os.Open(dir)
	must(t, err)
	must(t, dirFile.Close())
	wantError(t, syncPublished(dirFile), ErrPublished)
	if got := readFile(t, path); string(got) != "complete backup" {
		t.Fatalf("published content = %q", got)
	}

	name, err = p.stage(func(*os.File) error { return nil })
	must(t, err)
	wantError(t, p.publish(name, false), fs.ErrExist)
	requireNoStages(t, dir)
	name, err = p.stage(func(*os.File) error { return nil })
	must(t, err)
	must(t, os.Remove(filepath.Join(dir, name)))
	wantError(t, p.publish(name, true), fs.ErrNotExist)
	if got := readFile(t, path); string(got) != "complete backup" {
		t.Fatalf("destination after missing stage = %q", got)
	}
	name, err = p.stage(func(*os.File) error { return nil })
	must(t, err)
	must(t, os.Chmod(dir, 0500))
	t.Cleanup(func() { must(t, os.Chmod(dir, 0700)) })
	_, err = p.stage(func(*os.File) error { return nil })
	wantError(t, err, fs.ErrPermission)
	wantError(t, p.publish(name, true), fs.ErrPermission)
	must(t, os.Chmod(dir, 0700))
	must(t, p.removeStage(name))
	p.close()
	wantError(t, p.requireAbsent(), syscall.EBADF)
}

func requireNoStages(t *testing.T, dir string) {
	t.Helper()
	files, err := os.ReadDir(dir)
	must(t, err)
	for _, file := range files {
		if strings.HasPrefix(file.Name(), ".shipit-store-") {
			t.Fatalf("operation left staging file %s", file.Name())
		}
	}
}

func TestStoreCloseReleasesOwnershipWithInheritedDescriptor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shipit.db")
	owner := openStore(t, path)
	write(t, owner, []Change{{Namespace: "fixture", Key: "value", Value: []byte("persisted")}},
		[]NewEvent{{Namespace: "fixture"}})

	// The duplicate shares the open file description as a forked child would
	// before exec closes the inherited copy.
	fd, err := unix.FcntlInt(owner.owner.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	must(t, err)
	inherited := os.NewFile(uintptr(fd), "inherited ownership")
	t.Cleanup(func() { _ = inherited.Close() })
	assertExclusive := func() {
		t.Helper()
		other, err := Open(path)
		if err == nil {
			must(t, other.Close())
			t.Fatal("an independent open acquired the live owner's database")
		}
		wantError(t, err, ErrLocked)
	}
	assertExclusive()
	must(t, owner.Close())

	successor, err := Open(path)
	must(t, err)
	t.Cleanup(func() { must(t, successor.Close()) })
	requireRecord(t, successor, "fixture", "value", "persisted")
	assertExclusive()

	must(t, inherited.Close())
	must(t, owner.Close()) // A repeated Close cannot unlock the successor.
	assertExclusive()
	must(t, successor.Close())
	must(t, openStore(t, path).Close())
}
