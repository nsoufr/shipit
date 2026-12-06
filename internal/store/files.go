package store

import (
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	bolt "go.etcd.io/bbolt"
	bolterr "go.etcd.io/bbolt/errors"
	"golang.org/x/sys/unix"
)

const lockSuffix = ".lock"
const stagePrefix = ".shipit-store-"
const fileMode = 0600

// OwnershipLockPath returns the file reserved for a database's ownership lock.
func OwnershipLockPath(databasePath string) string {
	return databasePath + lockSuffix
}

type location struct {
	dir  *os.File
	name string
}

func locate(path string) (location, error) {
	dir, name := filepath.Split(path)
	if name == "" || name == "." || name == ".." || strings.ContainsRune(path, 0) ||
		strings.HasSuffix(strings.ToLower(name), lockSuffix) || strings.HasPrefix(strings.ToLower(name), stagePrefix) {
		return location{}, ErrInvalid
	}
	if dir == "" {
		dir = "."
	}
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return location{}, err
	}
	parent := os.NewFile(uintptr(fd), dir)
	info, err := parent.Stat()
	if err == nil && (!owned(info) || info.Mode().Perm()&0022 != 0) {
		err = ErrUnsafeFile
	}
	if err != nil {
		return location{}, errors.Join(safeError(err), safeError(parent.Close()))
	}
	return location{dir: parent, name: name}, nil
}

func (p location) close() {
	_ = p.dir.Close()
}

func (p location) withName(path string) location {
	p.name = filepath.Base(path)
	return p
}

func owned(info fs.FileInfo) bool {
	return int64(info.Sys().(*syscall.Stat_t).Uid) == int64(os.Geteuid())
}

func private(info fs.FileInfo) bool {
	return info.Mode().IsRegular() && info.Mode().Perm()&0077 == 0 &&
		owned(info) && info.Sys().(*syscall.Stat_t).Nlink == 1
}

func (p location) openPrivate(name string, flags int) (*os.File, fs.FileInfo, error) {
	// Reject symlinks, and avoid blocking on FIFOs before checking the file type.
	fd, err := unix.Openat(int(p.dir.Fd()), name, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, fileMode)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, nil, ErrUnsafeFile
		}
		return nil, nil, safeError(err)
	}
	file := os.NewFile(uintptr(fd), name)
	info, err := file.Stat()
	if err == nil && !private(info) {
		err = ErrUnsafeFile
	}
	if err != nil {
		return nil, nil, errors.Join(safeError(err), safeError(file.Close()))
	}
	return file, info, nil
}

func lockFile(file *os.File, mode int) error {
	err := unix.Flock(int(file.Fd()), mode|unix.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return ErrLocked
	}
	return err
}

func (p location) lockOwner() (*os.File, error) {
	file, _, err := p.openPrivate(OwnershipLockPath(p.name), os.O_RDWR|os.O_CREATE)
	if err != nil {
		return nil, err
	}
	if err := lockFile(file, unix.LOCK_EX); err != nil {
		return nil, errors.Join(err, safeError(file.Close()))
	}
	return file, nil
}

// The returned file belongs to the database. Callers can inspect its inode
// while the database holds the native file lock.
func (p location) openBolt(readOnly, allowEmpty bool) (*bolt.DB, *os.File, error) {
	flags := os.O_RDWR
	if readOnly {
		flags = os.O_RDONLY
	}
	file, info, err := p.openPrivate(p.name, flags)
	if err != nil {
		return nil, nil, err
	}
	if info.Size() == 0 && !allowEmpty {
		return nil, nil, errors.Join(ErrCorrupt, safeError(file.Close()))
	}
	db, err := bolt.Open(p.name, fileMode, &bolt.Options{
		ReadOnly: readOnly,
		Timeout:  100 * time.Millisecond,
		OpenFile: func(string, int, fs.FileMode) (*os.File, error) {
			return file, nil
		},
	})
	if err != nil {
		if errors.Is(err, bolterr.ErrTimeout) {
			return nil, nil, ErrLocked
		}
		var code syscall.Errno
		if errors.As(err, &code) {
			return nil, nil, code
		}
		// bbolt diagnostics can include the database path and contents.
		return nil, nil, ErrCorrupt
	}
	return db, file, nil
}

// stage writes and syncs a private sibling before the caller publishes it.
func (p location) stage(write func(*os.File) error) (string, error) {
	name := stagePrefix + rand.Text()
	fd, err := unix.Openat(int(p.dir.Fd()), name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, fileMode)
	if err != nil {
		return "", err
	}
	file := os.NewFile(uintptr(fd), name)
	err = errors.Join(safeError(write(file)), safeError(file.Sync()), safeError(file.Close()))
	if err != nil {
		return "", errors.Join(err, p.removeStage(name))
	}
	return name, nil
}

func (p location) removeStage(name string) error {
	err := unix.Unlinkat(int(p.dir.Fd()), name, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func (p location) requireAbsent() error {
	var stat unix.Stat_t
	err := unix.Fstatat(int(p.dir.Fd()), p.name, &stat, unix.AT_SYMLINK_NOFOLLOW)
	switch {
	case err == nil:
		return fs.ErrExist
	case errors.Is(err, fs.ErrNotExist):
		return nil
	default:
		return err
	}
}

// The caller holds the destination's ownership lock. Rename publishes the
// complete file and consumes its staging name in one filesystem operation.
func (p location) publish(name string, replace bool) error {
	if !replace {
		if err := p.requireAbsent(); err != nil {
			return errors.Join(err, p.removeStage(name))
		}
	}
	fd := int(p.dir.Fd())
	if err := unix.Renameat(fd, name, fd, p.name); err != nil {
		return errors.Join(err, p.removeStage(name))
	}
	return syncPublished(p.dir)
}

func syncPublished(dir *os.File) error {
	if err := safeError(dir.Sync()); err != nil {
		return errors.Join(ErrPublished, err)
	}
	return nil
}

// Backup publishes a consistent read transaction as a private file. If the
// destination already exists, it is preserved and the call returns fs.ErrExist.
func (s *Store) Backup(path string) error {
	p, err := locate(path)
	if err != nil {
		return err
	}
	defer p.close()
	if err := p.requireAbsent(); err != nil {
		return err
	}
	owner, err := p.lockOwner()
	if err != nil {
		return err
	}
	defer owner.Close()
	name, err := p.stage(func(file *os.File) error {
		return s.db.View(func(tx *bolt.Tx) error {
			output := snapshotWriter{file: file}
			_, err := tx.WriteTo(&output)
			if output.err != nil {
				return output.err
			}
			return safeError(err)
		})
	})
	if err != nil {
		return err
	}
	return p.publish(name, false)
}

// bbolt's errors for the snapshot header can format away the cause.
type snapshotWriter struct {
	file *os.File
	err  error
}

func (w *snapshotWriter) Write(data []byte) (int, error) {
	n, err := w.file.Write(data)
	w.err = safeError(err)
	return n, w.err
}

// Restore atomically replaces a closed destination with a checked copy of
// the source. The destination's ownership lock is held through publication.
func Restore(path, backup string) error {
	p, err := locate(path)
	if err != nil {
		return err
	}
	defer p.close()
	owner, err := p.lockOwner()
	if err != nil {
		return err
	}
	defer owner.Close()

	// Also honor the native lock on an existing destination inode.
	target, _, err := p.openPrivate(p.name, os.O_RDONLY)
	if !errors.Is(err, fs.ErrNotExist) {
		if err != nil {
			return err
		}
		defer target.Close()
		if err := lockFile(target, unix.LOCK_EX); err != nil {
			return err
		}
	}

	source, err := locate(backup)
	if err != nil {
		return err
	}
	defer source.close()
	name, err := p.stage(func(file *os.File) error {
		if err := source.copyFile(file); err != nil {
			return err
		}
		staged := p.withName(file.Name())
		version, err := staged.inspect()
		if err != nil {
			return err
		}
		return staged.upgradeIfNeeded(version)
	})
	if err != nil {
		return err
	}
	return p.publish(name, target != nil)
}

func (p location) copyFile(output *os.File) error {
	file, _, err := p.openPrivate(p.name, os.O_RDONLY)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := lockFile(file, unix.LOCK_SH); err != nil {
		return err
	}
	_, err = io.Copy(output, file)
	return err
}
