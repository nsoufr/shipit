package skills

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

// Walk each absolute component by descriptor. Only root or this user may
// control an ancestor. A sticky shared directory protects owned descendants.
func openDirectory(path string, create bool) (*os.File, error) {
	parent := unix.AT_FDCWD
	var dir *os.File
	parts := append([]string{"/"}, strings.Split(strings.TrimPrefix(path, "/"), "/")...)
	for i, part := range parts {
		next, err := openAt(parent, part, create && i > 0, i == len(parts)-1)
		if dir != nil {
			_ = dir.Close()
		}
		if err != nil {
			return nil, fmt.Errorf("open directory %q: %w", path, err)
		}
		dir = next
		parent = int(dir.Fd())
	}
	return dir, nil
}

func openChild(parent *os.File, name string) (*os.File, error) {
	return openAt(int(parent.Fd()), name, false, true)
}

func openAt(parent int, name string, create, own bool) (*os.File, error) {
	fd, err := unix.Openat(parent, name, dirFlags, 0)
	if create && errors.Is(err, fs.ErrNotExist) {
		if err := createDirectory(parent, name); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		fd, err = unix.Openat(parent, name, dirFlags, 0)
	}
	if err != nil {
		return nil, pathError(err)
	}
	dir := os.NewFile(uintptr(fd), name)
	info, err := dir.Stat()
	if err == nil && trustedDir(info, own) {
		return dir, nil
	}
	_ = dir.Close()
	return nil, errors.Join(errUnsafe, err)
}

func trustedDir(info fs.FileInfo, own bool) bool {
	uid := int(info.Sys().(*syscall.Stat_t).Uid)
	writable := info.Mode().Perm()&0022 != 0
	if own {
		return uid == os.Geteuid() && !writable
	}
	return (uid == 0 || uid == os.Geteuid()) && (!writable || info.Mode()&os.ModeSticky != 0)
}

func createDirectory(parent int, name string) error {
	if err := unix.Mkdirat(parent, name, 0700); err != nil {
		return err
	}
	return unix.Fsync(parent)
}

func pathError(err error) error {
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
		return errors.Join(errUnsafe, err)
	}
	return err
}

// Read a bounded regular file by descriptor. No symlink or FIFO is
// opened for reading, and installed files must be single-link user files.
func readInstalled(dir *os.File) ([]byte, error) {
	return readSkillAt(int(dir.Fd()), skillFile, true)
}

func readSkillAt(parent int, name string, managed bool) ([]byte, error) {
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, pathError(err)
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()
	return readSkillFile(file, managed)
}

func readSkillFile(file *os.File, managed bool) ([]byte, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	stat := info.Sys().(*syscall.Stat_t)
	limit := int64(maxPersonalSkillBytes)
	if managed {
		limit = maxInstalled
	}
	if !info.Mode().IsRegular() || info.Size() > limit ||
		managed && (stat.Nlink != 1 || int(stat.Uid) != os.Geteuid() || info.Mode().Perm()&0022 != 0) {
		return nil, errUnsafe
	}
	return readSkillContent(file, limit)
}

const (
	maxInstalled          = maxSkillBytes + 128
	maxPersonalSkillBytes = 128 << 10
)

func readSkillContent(reader io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if int64(len(data)) > limit {
		return nil, errUnsafe
	}
	return data, err
}

func retainBackup(path, skill string, data []byte) (string, error) {
	dir, err := openDirectory(path, true)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	name := skill + "-" + rand.Text() + ".bak"
	if err := writePrivate(dir, name, data); err != nil {
		return "", err
	}
	return filepath.Join(path, name), dir.Sync()
}

func writePrivate(dir *os.File, name string, data []byte) error {
	return writeStaged(dir, name, func(file *os.File) error {
		_, err := file.Write(data)
		return err
	})
}

func writeStaged(dir *os.File, name string, write func(*os.File) error) error {
	parent := int(dir.Fd())
	fd, err := unix.Openat(parent, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), name)
	if err := errors.Join(write(file), file.Sync(), file.Close()); err != nil {
		return errors.Join(err, unix.Unlinkat(parent, name, 0))
	}
	return nil
}

func openNewSkill(root *os.File, name string) (*os.File, error) {
	if err := createDirectory(int(root.Fd()), name); err != nil {
		return nil, err
	}
	return openChild(root, name)
}

func publishNew(root *os.File, name string, data []byte) (Status, error) {
	dir, err := openNewSkill(root, name)
	if err != nil {
		return statusFor(err), err
	}
	defer dir.Close()
	return publishSkill(dir, data, Installed, func(parent int, stage string) error {
		return unix.Linkat(parent, stage, parent, skillFile, 0)
	})
}

func publishUpdate(ctx context.Context, root, dir *os.File, name string, previous, data []byte) (Status, error) {
	return publishSkill(dir, data, Updated, func(parent int, stage string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var held, visible unix.Stat_t
		err := errors.Join(unix.Fstat(parent, &held),
			unix.Fstatat(int(root.Fd()), name, &visible, unix.AT_SYMLINK_NOFOLLOW))
		if err != nil {
			return err
		}
		if held.Ino != visible.Ino || held.Dev != visible.Dev {
			return errChanged
		}
		if err := sameInstallData(dir, previous); err != nil {
			return err
		}
		return unix.Renameat(parent, stage, parent, skillFile)
	})
}

func publishSkill(dir *os.File, data []byte, success Status, commit func(int, string) error) (Status, error) {
	stage := ".shipit-skill-" + rand.Text()
	if err := writePrivate(dir, stage, data); err != nil {
		return Failed, err
	}
	parent := int(dir.Fd())
	err := commit(parent, stage)
	cleanup := unix.Unlinkat(parent, stage, 0)
	if errors.Is(cleanup, fs.ErrNotExist) {
		cleanup = nil // rename consumed the staging file
	}
	if err != nil {
		return statusFor(err), errors.Join(err, cleanup)
	}
	if err := errors.Join(cleanup, dir.Sync()); err != nil {
		return Uncertain, err
	}
	return success, nil
}

func companions(dir *os.File, path string) ([]string, error) {
	names, err := dir.Readdirnames(-1)
	var paths []string
	slices.Sort(names)
	for _, name := range names {
		if name != skillFile {
			paths = append(paths, filepath.Join(path, name))
		}
	}
	return paths, err
}
