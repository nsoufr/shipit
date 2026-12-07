package project

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

// ID is the lowercase SHA-256 digest of the canonical Git common directory.
type ID string

func (id ID) Valid() bool {
	decoded, err := hex.DecodeString(string(id))
	return err == nil && len(decoded) == sha256.Size && string(id) == strings.ToLower(string(id))
}

type Identity struct {
	ID        ID
	CommonDir string
}

var (
	ErrPath           = errors.New("cannot resolve project directory")
	ErrGitUnavailable = errors.New("Git executable unavailable")
	ErrNotRepository  = errors.New("path is outside a Git worktree")
	ErrGitDiscovery   = errors.New("Git repository discovery failed")
)

// Discover accepts a working tree directory or a directory beneath it. An empty
// path uses the current directory. Linked worktrees share the same identity.
func Discover(ctx context.Context, path string) (Identity, error) {
	if path == "" {
		path = "."
	}
	dir, err := canonicalDirectory(path)
	if err != nil {
		return Identity{}, err
	}
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--is-inside-work-tree", "--path-format=absolute", "--git-common-dir")
	cmd.Dir = dir
	// Discovery follows the supplied directory. It does not inherit an ambient
	// Git repository, injected Git config, or trace output destinations.
	cmd.Env = GitEnvironment(cmd.Environ())
	output, err := cmd.Output()
	if err != nil {
		return Identity{}, discoveryError(ctx, err)
	}
	inside, common, separated := strings.Cut(string(output), "\n")
	if inside == "false" {
		return Identity{}, ErrNotRepository
	}
	// Only strip the record separator. Paths can themselves contain whitespace.
	common, terminated := strings.CutSuffix(common, "\n")
	if !separated || !terminated || inside != "true" || !filepath.IsAbs(common) {
		return Identity{}, ErrGitDiscovery
	}
	common, err = canonicalDirectory(common)
	if err != nil {
		return Identity{}, fmt.Errorf("invalid Git common directory: %w", err)
	}
	return Identity{ID: commonDirID(common), CommonDir: common}, nil
}

// GitEnvironment strips inherited Git overrides and global/system Git config.
func GitEnvironment(environ []string) []string {
	environ = slices.DeleteFunc(environ, func(entry string) bool {
		return strings.HasPrefix(entry, "GIT_") || strings.HasPrefix(entry, "SHIPIT_BUILD_TOKEN_") || strings.HasPrefix(entry, "LC_ALL=")
	})
	return append(environ, "LC_ALL=C", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
}

func commonDirID(path string) ID {
	digest := sha256.Sum256([]byte(path))
	return ID(hex.EncodeToString(digest[:]))
}

// ValidReference checks the identity's stable path and digest without requiring
// that the repository is currently present on this host.
func (identity Identity) ValidReference() bool {
	path := identity.CommonDir
	return filepath.IsAbs(path) && path == filepath.Clean(path) && utf8.ValidString(path) && !strings.ContainsRune(path, 0) &&
		identity.ID == commonDirID(path)
}

// VerifyCommonDir checks a previously discovered identity before reopening its
// Git common directory directly. A changed canonical path is a mismatch.
func (identity Identity) VerifyCommonDir() bool {
	path, err := canonicalDirectory(identity.CommonDir)
	return err == nil && path == identity.CommonDir && identity.ID == commonDirID(path)
}

func discoveryError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, exec.ErrDot) {
		return ErrGitUnavailable
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && bytes.HasPrefix(exitErr.Stderr, []byte("fatal: not a git repository (or any")) {
		return ErrNotRepository
	}
	// Avoid surfacing repository paths, configuration, and raw Git errors.
	return ErrGitDiscovery
}

func canonicalDirectory(path string) (string, error) {
	absolute := path
	if !filepath.IsAbs(path) {
		wd, err := os.Getwd()
		if err != nil {
			return "", ErrPath
		}
		// Getwd can return a symlink through PWD. Keep both paths uncleaned
		// so EvalSymlinks follows each symlink before processing its parent.
		absolute = strings.TrimSuffix(wd, "/") + "/" + path
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", ErrPath
	}
	// Stat checks search permission on directories that EvalSymlinks can
	// elide when processing a parent step.
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		return "", ErrPath
	}
	return resolved, nil
}
