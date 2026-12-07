package project

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Worktree identifies both the selected checkout and its shared repository.
type Worktree struct {
	Identity
	Root string
}

var ErrRepositoryWritePath = errors.New("onboarding path overlaps the repository or cannot be resolved")

func DiscoverWorktree(ctx context.Context, path string) (Worktree, error) {
	identity, err := Discover(ctx, path)
	if err != nil {
		return Worktree{}, err
	}
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--show-toplevel")
	cmd.Dir = path
	cmd.Env = GitEnvironment(cmd.Environ())
	out, err := cmd.Output()
	if err != nil {
		return Worktree{}, discoveryError(ctx, err)
	}
	root, ended := strings.CutSuffix(string(out), "\n")
	if !ended || !filepath.IsAbs(root) {
		return Worktree{}, ErrGitDiscovery
	}
	root, err = canonicalDirectory(root)
	return Worktree{Identity: identity, Root: root}, err
}

// ProtectedDirectories includes the main checkout when the common directory
// has the standard .git layout and the selected checkout is a linked tree.
func (w Worktree) ProtectedDirectories() []string {
	dirs := []string{w.Root, w.CommonDir}
	if filepath.Base(w.CommonDir) == ".git" {
		dirs = append(dirs, filepath.Dir(w.CommonDir))
	}
	return dirs
}

func (w Worktree) Name() string {
	common := w.CommonDir
	if filepath.Base(common) == ".git" {
		common = filepath.Dir(common)
	}
	return filepath.Base(common)
}

// CheckWritePaths resolves existing symlinks before comparing paths, including
// when a configured destination has yet to be created.
func CheckWritePaths(protected []string, paths ...string) error {
	for _, path := range paths {
		resolved, err := ResolveWritePath(path)
		if err != nil {
			return ErrRepositoryWritePath
		}
		for _, dir := range protected {
			if pathContains(dir, resolved) || pathContains(resolved, dir) {
				return ErrRepositoryWritePath
			}
		}
	}
	return nil
}

// ResolveWritePath resolves existing components and retains an absent suffix.
// Parent traversal requires existing, searchable directories.
func ResolveWritePath(path string) (string, error) {
	if trimmed := strings.TrimRight(path, "/"); trimmed != "" {
		path = trimmed
	}
	// EvalSymlinks can process '..' without checking search permission.
	if _, err := os.Stat(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil || !errors.Is(err, fs.ErrNotExist) {
		return resolved, err
	}
	// A dangling leaf is neither a usable target nor an absent directory.
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return "", ErrRepositoryWritePath
	}
	parent, name := filepath.Split(path)
	if parent == "" || name == "." || name == ".." {
		return "", ErrRepositoryWritePath
	}
	resolved, err = ResolveWritePath(parent)
	return filepath.Join(resolved, name), err
}

func pathContains(parent, path string) bool {
	for {
		if strings.EqualFold(parent, path) {
			return true
		}
		if next := filepath.Dir(path); next != path {
			path = next
			continue
		}
		return false
	}
}
