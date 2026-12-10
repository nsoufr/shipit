package project

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// ErrNoWorktree means a registered repository has no working tree that still
// belongs to it.
var ErrNoWorktree = errors.New("registered repository has no usable working tree")

// RegisteredWorktree finds a working tree of a registered repository without
// trusting its listing: the first non-bare worktree Git lists for the common
// directory (the main worktree comes first) that is an existing absolute
// top-level directory whose own common directory is still the registered one.
func RegisteredWorktree(ctx context.Context, identity Identity) (Worktree, error) {
	if !identity.VerifyCommonDir() {
		return Worktree{}, ErrPath
	}
	// Git run inside the common directory uses it as the repository.
	cmd := exec.CommandContext(ctx, "git", "worktree", "list", "--porcelain", "-z")
	cmd.Dir = identity.CommonDir
	cmd.Env = GitEnvironment(cmd.Environ())
	out, err := cmd.Output()
	if err != nil {
		return Worktree{}, discoveryError(ctx, err)
	}
	// Each attribute ends with NUL and an empty attribute ends each record.
	for record := range strings.SplitSeq(string(out), "\x00\x00") {
		fields := strings.Split(record, "\x00")
		path, listed := strings.CutPrefix(fields[0], "worktree ")
		if !listed || !filepath.IsAbs(path) || slices.Contains(fields[1:], "bare") {
			continue
		}
		if tree, err := DiscoverWorktree(ctx, path); err == nil && tree.ID == identity.ID && sameDirectory(tree.Root, path) {
			return tree, nil
		}
	}
	return Worktree{}, ErrNoWorktree
}

// sameDirectory reports whether path resolves to the canonical root.
func sameDirectory(root, path string) bool {
	resolved, err := canonicalDirectory(path)
	return err == nil && resolved == root
}
