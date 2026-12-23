package daemon

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	socketName = "shipit.sock"
	lockName   = "shipit.lock"
	// Darwin's sockaddr_un has 104 bytes including the terminating NUL.
	maxSocketPath = 103
)

var (
	ErrUnsafePath  = errors.New("unsafe daemon path")
	ErrSocketInUse = errors.New("daemon socket or runtime is in use")
)

func validPath(path string) bool {
	return filepath.IsAbs(path) && path != "/" && path == filepath.Clean(path) && !strings.ContainsRune(path, 0)
}

// Check full path components and reserve case variants for filesystems that
// may treat them as aliases. Both paths have already been validated as absolute.
func atOrBelowReservedPath(path, reserved string) bool {
	for ; path != "/"; path = filepath.Dir(path) {
		if strings.EqualFold(path, reserved) {
			return true
		}
	}
	return false
}

func socketPath(dir string) (string, error) {
	path := dir + "/" + socketName
	if !validPath(dir) || len(path) > maxSocketPath {
		return "", ErrUnsafePath
	}
	return path, nil
}

func ownedDirectory(path string, create, private bool) error {
	info, err := directory(path, create)
	if err != nil {
		return err
	}
	if !owned(info) || info.Mode().Perm()&0022 != 0 || private && info.Mode().Perm() != 0700 {
		return ErrUnsafePath
	}
	return nil
}

// Traverse from the root so no directory is created beneath an unchecked
// ancestor. Root and the daemon user may own ancestors. A sticky directory
// also protects daemon-owned children in a shared temporary directory.
func directory(path string, create bool) (fs.FileInfo, error) {
	parent := filepath.Dir(path)
	if parent != path {
		if _, err := directory(parent, create); err != nil {
			return nil, err
		}
	}
	info, err := os.Lstat(path)
	if create && errors.Is(err, fs.ErrNotExist) {
		if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		info, err = os.Lstat(path)
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || (!owned(info) && uid(info) != 0) ||
		(info.Mode().Perm()&0022 != 0 && info.Mode()&os.ModeSticky == 0) {
		return nil, ErrUnsafePath
	}
	return info, nil
}

func uid(info fs.FileInfo) int64 {
	return int64(info.Sys().(*syscall.Stat_t).Uid)
}

func owned(info fs.FileInfo) bool {
	return uid(info) == int64(os.Geteuid())
}

func lockRuntime(dir string) (*os.File, error) {
	path := dir + "/" + lockName
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0600)
	switch {
	case errors.Is(err, unix.ELOOP), errors.Is(err, unix.EISDIR):
		return nil, errors.Join(ErrUnsafePath, err)
	case err != nil:
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	if err := acquireRuntimeLock(file); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}

func releaseRuntimeLock(lock *os.File) error {
	// A fork can briefly retain a copy of the descriptor before exec.
	return errors.Join(unix.Flock(int(lock.Fd()), unix.LOCK_UN), lock.Close())
}

func acquireRuntimeLock(file *os.File) error {
	info, err := file.Stat()
	switch {
	case err != nil:
		return err
	case !info.Mode().IsRegular() || !owned(info) || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Nlink != 1:
		return ErrUnsafePath
	}
	err = unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	// A client asking whether the runtime is held shares the lock for an
	// instant (Client.RuntimeHeld). That is not another daemon: ask again
	// before giving the runtime up as in use.
	for attempt := 0; err != nil && attempt < lockProbeRetries; attempt++ {
		lockProbePause()
		err = unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	}
	if err != nil {
		return errors.Join(ErrSocketInUse, err)
	}
	return nil
}

// lockProbeRetries and lockProbePause bound how long a daemon waits out a
// client's momentary look at the runtime lock.
const lockProbeRetries = 3

var lockProbePause = func() { time.Sleep(10 * time.Millisecond) }

// RuntimeHeld reports whether a daemon holds the single-instance lock of the
// runtime directory. A daemon holds it from before it opens the store until
// after it has closed the store and removed its socket, so a held lock with
// no answer on the socket is a daemon that is starting or shutting down, and
// only a free lock means that no daemon owns the directory. The question
// takes the lock shared for an instant and never creates anything.
func (c Client) RuntimeHeld() (bool, error) {
	if _, err := socketPath(c.RuntimeDir); err != nil {
		return false, err
	}
	fd, err := unix.Open(c.RuntimeDir+"/"+lockName, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// No daemon has ever owned this directory.
		return false, nil
	case err != nil:
		return false, errors.Join(ErrUnsafePath, err)
	}
	file := os.NewFile(uintptr(fd), lockName)
	defer file.Close()
	if err := privateLog(file); err != nil {
		return false, err
	}
	if unix.Flock(fd, unix.LOCK_SH|unix.LOCK_NB) != nil {
		return true, nil
	}
	return false, unix.Flock(fd, unix.LOCK_UN)
}

func socketInfo(path string) (fs.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSocket == 0 || !owned(info) || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return nil, ErrUnsafePath
	}
	return info, nil
}

func reclaimSocket(ctx context.Context, path string) error {
	info, err := socketInfo(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	}
	dialer := net.Dialer{Timeout: ioTimeout}
	conn, err := dialer.DialContext(ctx, "unix", path)
	switch {
	case err == nil:
		return errors.Join(ErrSocketInUse, conn.Close())
	case errors.Is(err, syscall.ECONNREFUSED):
		return removeSocket(path, info)
	default:
		// A non-stream socket or an inconclusive probe is still a collision.
		return errors.Join(ErrSocketInUse, err)
	}
}

func removeSocket(path string, original fs.FileInfo) error {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case !os.SameFile(info, original):
		return nil
	default:
		return unix.Unlink(path)
	}
}

func activateSocket(path string, listener *net.UnixListener) (func() error, error) {
	// Go's automatic cleanup does not check whether the path was replaced.
	listener.SetUnlinkOnClose(false)
	info, err := socketInfo(path)
	if err != nil {
		return listener.Close, err
	}
	cleanup := func() error {
		_ = listener.Close()
		return removeSocket(path, info)
	}
	return cleanup, os.Chmod(path, 0600)
}
