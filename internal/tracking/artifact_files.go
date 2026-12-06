package tracking

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/contribyard/shipit/internal/project"
	"golang.org/x/sys/unix"
)

var (
	ErrUnsafeArtifact  = errors.New("artifact storage requires owned directories and private regular files")
	ErrArtifactContent = errors.New("artifact content could not be stored or verified")
)

const artifactsDirectory = "artifacts"

func artifactFilesystemError(err error) error {
	if err == nil {
		return nil
	}
	return errors.Join(ErrArtifactContent, err)
}

// OpenArtifacts uses the fixed artifacts child of an existing, owned data
// directory. It creates the child if needed and leaves the database open.
func OpenArtifacts(local *Local, dataDir string) (*Artifacts, error) {
	if local == nil || !filepath.IsAbs(dataDir) {
		return nil, ErrInvalid
	}
	dir, err := openArtifactsDirectory(dataDir, true)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return &Artifacts{local: local, dataDir: dataDir}, nil
}

func openArtifactsDirectory(dataDir string, create bool) (*os.File, error) {
	parent, err := unix.Open(dataDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, artifactFilesystemError(err)
	}
	defer unix.Close(parent)
	if _, err := ownedFile(parent, unix.S_IFDIR, 0022); err != nil {
		return nil, err
	}
	created := false
	if create {
		err := unix.Mkdirat(parent, artifactsDirectory, 0700)
		if err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, artifactFilesystemError(err)
		}
		created = err == nil
	}
	flags := unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Openat(parent, artifactsDirectory, flags, 0)
	if created && errors.Is(err, fs.ErrPermission) {
		// With owner-read masked off, the new child cannot yet be opened.
		err = unix.Fchmodat(parent, artifactsDirectory, 0700, unix.AT_SYMLINK_NOFOLLOW)
		if err == nil {
			fd, err = unix.Openat(parent, artifactsDirectory, flags, 0)
		}
	}
	if errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
		return nil, ErrUnsafeArtifact
	}
	if err != nil {
		return nil, artifactFilesystemError(err)
	}
	info, err := ownedFile(fd, unix.S_IFDIR, 0077)
	if create && err == nil && uint32(info.Mode)&0700 != 0700 {
		err = ErrUnsafeArtifact
		if created {
			err = artifactFilesystemError(unix.Fchmod(fd, 0700))
		}
	}
	if err == nil && create {
		err = artifactFilesystemError(unix.Fsync(parent))
	}
	if err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), artifactsDirectory), nil
}

func ownedFile(fd int, kind uint32, forbiddenMode uint32) (unix.Stat_t, error) {
	var info unix.Stat_t
	if err := unix.Fstat(fd, &info); err != nil {
		return info, artifactFilesystemError(err)
	}
	mode := uint32(info.Mode)
	if mode&unix.S_IFMT != kind || int64(info.Uid) != int64(os.Geteuid()) || mode&forbiddenMode != 0 ||
		(kind == unix.S_IFREG && info.Nlink != 1) {
		return info, ErrUnsafeArtifact
	}
	return info, nil
}

func (a *Artifacts) writeContent(record *artifactRecord, body io.Reader) error {
	dir, err := openArtifactsDirectory(a.dataDir, false)
	if err != nil {
		return err
	}
	defer dir.Close()
	name := record.blobName()
	dirFD := int(dir.Fd())
	fd, err := unix.Openat(dirFD, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0600)
	if err != nil {
		return artifactFilesystemError(err)
	}
	file := os.NewFile(uintptr(fd), name)
	digest := sha256.New()
	n, writeErr := io.Copy(io.MultiWriter(file, digest), body)
	modeErr := unix.Fchmod(fd, 0600)
	info, statErr := ownedFile(fd, unix.S_IFREG, 0077)
	writeErr = errors.Join(writeErr, modeErr, statErr, file.Sync())
	// Keep the descriptor open during cleanup so its inode cannot be reused.
	if (writeErr != nil || info.Size != n) && statErr == nil && checkArtifactFile(dirFD, name, info) == nil {
		_ = unix.Unlinkat(dirFD, name, 0)
	}
	err = errors.Join(writeErr, file.Close(), unix.Fsync(dirFD))
	if err != nil {
		return artifactFilesystemError(err)
	}
	if info.Size != n {
		return ErrArtifactContent
	}
	if err := verifyPublishedFile(a.dataDir, name, info); err != nil {
		return err
	}
	record.Size = n
	record.SHA256 = hex.EncodeToString(digest.Sum(nil))
	return nil
}

// Check the configured name again after streaming input, which may take time.
// The opened descriptor anchors the write, even if that directory was moved.
func verifyPublishedFile(dataDir, name string, written unix.Stat_t) error {
	dir, err := openArtifactsDirectory(dataDir, false)
	if err != nil {
		return err
	}
	defer dir.Close()
	return checkArtifactFile(int(dir.Fd()), name, written)
}

func checkArtifactFile(dirFD int, name string, written unix.Stat_t) error {
	var current unix.Stat_t
	if err := unix.Fstatat(dirFD, name, &current, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return artifactFilesystemError(err)
	}
	if current.Dev != written.Dev || current.Ino != written.Ino || current.Nlink != 1 ||
		current.Mode != written.Mode || current.Size != written.Size {
		return ErrUnsafeArtifact
	}
	return nil
}

// OpenArtifactContent verifies the size and digest before returning a
// read-only stream. The caller must close the returned stream.
func (a *Artifacts) OpenArtifactContent(owner project.ID, task TaskID, id ArtifactID, version uint64) (io.ReadCloser, error) {
	return a.OpenArtifactContentContext(context.Background(), owner, task, id, version)
}

// OpenArtifactContentContext also checks cancellation during file verification.
func (a *Artifacts) OpenArtifactContentContext(ctx context.Context, owner project.ID, task TaskID, id ArtifactID, version uint64) (io.ReadCloser, error) {
	record, err := a.getVersion(owner, task, id, version)
	if err != nil {
		return nil, err
	}
	dir, err := openArtifactsDirectory(a.dataDir, false)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	name := record.blobName()
	// Reject links and do not block on a substituted pipe.
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ELOOP) {
		return nil, ErrUnsafeArtifact
	}
	if err != nil {
		return nil, artifactFilesystemError(err)
	}
	info, err := ownedFile(fd, unix.S_IFREG, 0077)
	if err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	file := os.NewFile(uintptr(fd), name)
	err = ErrArtifactContent
	if info.Size == record.Size {
		err = verifyArtifactContent(ctx, file, record)
	}
	if err != nil {
		_ = file.Close()
		return nil, errors.Join(err, ctx.Err())
	}
	return file, nil
}

func verifyArtifactContent(ctx context.Context, file *os.File, record artifactRecord) error {
	digest := sha256.New()
	reader := artifactVerificationReader{ctx, file}
	n, err := io.Copy(digest, io.LimitReader(reader, record.Size))
	if err != nil {
		return artifactFilesystemError(err)
	}
	var extra [1]byte
	if _, err := reader.Read(extra[:]); err != io.EOF {
		return errors.Join(ErrArtifactContent, err)
	}
	if n != record.Size || hex.EncodeToString(digest.Sum(nil)) != record.SHA256 {
		return ErrArtifactContent
	}
	_, err = file.Seek(0, io.SeekStart)
	return artifactFilesystemError(err)
}

type artifactVerificationReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r artifactVerificationReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}
