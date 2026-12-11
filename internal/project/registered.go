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
	paths, err := ListedWorktrees(ctx, identity)
	if err != nil {
		return Worktree{}, err
	}
	for _, path := range paths {
		if tree, err := VerifyWorktree(ctx, identity.ID, path); err == nil {
			return tree, nil
		}
	}
	return Worktree{}, ErrNoWorktree
}

// MainWorktree verifies Git's first non-bare registration. A bare repository
// has no main checkout, so its first linked checkout serves as the project
// worktree. A missing first checkout never authorizes a different one.
func MainWorktree(ctx context.Context, identity Identity) (Worktree, error) {
	paths, err := ListedWorktrees(ctx, identity)
	if err != nil || len(paths) == 0 {
		return Worktree{}, errors.Join(ErrNoWorktree, err)
	}
	return VerifyWorktree(ctx, identity.ID, paths[0])
}

// ListedWorktrees is every absolute non-bare working tree path Git lists
// for a registered repository, the main worktree first. The listing is not
// trusted: verify a path with VerifyWorktree before running anything there.
func ListedWorktrees(ctx context.Context, identity Identity) ([]string, error) {
	if !identity.VerifyCommonDir() {
		return nil, ErrPath
	}
	// Git run inside the common directory uses it as the repository.
	cmd := exec.CommandContext(ctx, "git", "worktree", "list", "--porcelain", "-z")
	cmd.Dir = identity.CommonDir
	cmd.Env = GitEnvironment(cmd.Environ())
	out, err := cmd.Output()
	if err != nil {
		return nil, discoveryError(ctx, err)
	}
	var paths []string
	// Each attribute ends with NUL and an empty attribute ends each record.
	for record := range strings.SplitSeq(string(out), "\x00\x00") {
		fields := strings.Split(record, "\x00")
		path, listed := strings.CutPrefix(fields[0], "worktree ")
		if listed && filepath.IsAbs(path) && !slices.Contains(fields[1:], "bare") {
			paths = append(paths, path)
		}
	}
	return paths, nil
}

// VerifyWorktree checks that path is the top-level directory of a working
// tree of the project, as Git reports it now.
func VerifyWorktree(ctx context.Context, owner ID, path string) (Worktree, error) {
	tree, err := DiscoverWorktree(ctx, path)
	if err == nil && (tree.ID != owner || !sameDirectory(tree.Root, path)) {
		err = ErrNoWorktree
	}
	if err != nil {
		return Worktree{}, err
	}
	return tree, nil
}

// sameDirectory reports whether path resolves to the canonical root.
func sameDirectory(root, path string) bool {
	resolved, err := canonicalDirectory(path)
	return err == nil && resolved == root
}
