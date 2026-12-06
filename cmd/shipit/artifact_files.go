package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
	"golang.org/x/sys/unix"
)

var (
	inputFileError       = problem{"artifact_input", "The artifact input must be a readable regular file without a final symbolic link.", 1}
	exportFileError      = problem{"artifact_output", "Unable to write a verified artifact to the requested destination.", 1}
	exportExistsError    = problem{"artifact_destination_exists", "The export destination already exists.", 6}
	exportPublishedError = problem{"artifact_export_published", "The verified export was published. Inspect the destination before trying again.", 1}
)

func uploadFile(ctx context.Context, path string, upload func(daemon.ArtifactContent, io.Reader) (tracking.ArtifactVersion, error)) (tracking.ArtifactVersion, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return tracking.ArtifactVersion{}, inputFileError
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return tracking.ArtifactVersion{}, inputFileError
	}
	if info.Size() > daemon.MaxArtifactBytes {
		return tracking.ArtifactVersion{}, daemon.ErrArtifactTooLarge
	}

	content, err := readArtifactManifest(ctx, io.NewSectionReader(file, 0, info.Size()+1), info.Size())
	if err != nil {
		return tracking.ArtifactVersion{}, err
	}
	return upload(content, contextFileReader{ctx, file})
}

func readArtifactManifest(ctx context.Context, source io.Reader, size int64) (daemon.ArtifactContent, error) {
	digest := sha256.New()
	n, err := io.Copy(digest, contextFileReader{ctx, source})
	if err != nil {
		if ctx.Err() != nil {
			return daemon.ArtifactContent{}, ctx.Err()
		}
		return daemon.ArtifactContent{}, inputFileError
	}
	if n != size {
		return daemon.ArtifactContent{}, daemon.ErrInvalidTransfer
	}
	return daemon.ArtifactContent{Size: n, SHA256: hex.EncodeToString(digest.Sum(nil))}, nil
}

type contextFileReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextFileReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

type exportedArtifact struct {
	tracking.ArtifactVersion
	Path string `json:"path"`
}

const exportStageFile = "content"

func exportFile(ctx context.Context, path string, transfer func(io.Writer) (tracking.ArtifactVersion, error)) (result exportedArtifact, err error) {
	dir, name := filepath.Split(path)
	if name == "" || name == "." || name == ".." || !utf8.ValidString(path) {
		return result, exportFileError
	}
	if dir == "" {
		dir = "."
	}
	parent, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return result, exportFileError
	}
	defer unix.Close(parent)
	if err := checkExportVacant(parent, name); err != nil {
		return result, err
	}

	var nonce [16]byte
	rand.Read(nonce[:])
	stageName := ".shipit-export-" + hex.EncodeToString(nonce[:])
	if err := unix.Mkdirat(parent, stageName, 0700); err != nil {
		return result, exportFileError
	}
	// Capture the identity even when a restrictive umask prevents opening
	// the directory. Remove only the empty private stage at that identity.
	var created unix.Stat_t
	statErr := unix.Fstatat(parent, stageName, &created, unix.AT_SYMLINK_NOFOLLOW)
	stage, err := openExportStage(parent, stageName)
	if err != nil {
		if statErr == nil && created.Mode&unix.S_IFMT == unix.S_IFDIR &&
			int64(created.Uid) == int64(os.Geteuid()) && created.Mode&0077 == 0 && sameExportPath(parent, stageName, created) {
			_ = unix.Unlinkat(parent, stageName, unix.AT_REMOVEDIR)
		}
		return result, err
	}
	defer unix.Close(stage)

	var staged unix.Stat_t
	var file *os.File
	published := false
	defer func() {
		cleanupErr := cleanExportStage(parent, stage, stageName)
		if file != nil {
			cleanupErr = errors.Join(cleanupErr, file.Close())
		}
		if published && (errors.Join(cleanupErr, unix.Fsync(parent)) != nil ||
			!exportDirectoryAtPath(parent, dir) || !sameExportPath(parent, name, staged)) {
			err = exportPublishedError
		}
	}()
	fd, err := unix.Openat(stage, exportStageFile, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return result, exportFileError
	}
	file = os.NewFile(uintptr(fd), exportStageFile)
	version, err := transfer(file)
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			return result, exportFileError
		}
		return result, err
	}

	if errors.Join(file.Chmod(0600), file.Sync(), unix.Fstat(fd, &staged)) != nil ||
		staged.Size != version.Size || !sameExportPath(stage, exportStageFile, staged) {
		return result, exportFileError
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if !exportDirectoryAtPath(parent, dir) {
		return result, exportFileError
	}
	if err := classifyExportDestination(unix.Linkat(stage, exportStageFile, parent, name, 0)); err != nil {
		return result, err
	}
	published = true
	return exportedArtifact{ArtifactVersion: version, Path: path}, nil
}

func openExportStage(parent int, name string) (int, error) {
	stage, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, exportFileError
	}
	var info unix.Stat_t
	if err := unix.Fstat(stage, &info); err != nil || int64(info.Uid) != int64(os.Geteuid()) || info.Mode&0077 != 0 {
		_ = unix.Close(stage)
		return -1, exportFileError
	}
	return stage, nil
}

func checkExportVacant(parent int, name string) error {
	var existing unix.Stat_t
	err := unix.Fstatat(parent, name, &existing, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err == nil {
		err = os.ErrExist
	}
	return classifyExportDestination(err)
}

func classifyExportDestination(err error) error {
	switch {
	case errors.Is(err, os.ErrExist):
		return exportExistsError
	case err != nil:
		return exportFileError
	default:
		return nil
	}
}

func cleanExportStage(parent, stage int, name string) error {
	err := unix.Unlinkat(stage, exportStageFile, 0)
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	var staged unix.Stat_t
	if unix.Fstat(stage, &staged) != nil || !sameExportPath(parent, name, staged) {
		return exportFileError
	}
	return errors.Join(err, unix.Unlinkat(parent, name, unix.AT_REMOVEDIR))
}

func sameExportPath(parent int, name string, expected unix.Stat_t) bool {
	var actual unix.Stat_t
	return unix.Fstatat(parent, name, &actual, unix.AT_SYMLINK_NOFOLLOW) == nil &&
		actual.Dev == expected.Dev && actual.Ino == expected.Ino && actual.Mode == expected.Mode && actual.Size == expected.Size
}

func exportDirectoryAtPath(parent int, dir string) bool {
	var opened, current unix.Stat_t
	return unix.Fstat(parent, &opened) == nil && unix.Stat(dir, &current) == nil &&
		opened.Dev == current.Dev && opened.Ino == current.Ino
}
