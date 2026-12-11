package daemon

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/skills"
	"github.com/contribyard/shipit/internal/tracking"
	"golang.org/x/sys/unix"
)

const workspaceMarker = ".shipit-owner"

type resourceGit struct {
	commonDir string
	lock      *os.File
}

func (g resourceGit) run(ctx context.Context, checkout string, args ...string) ([]byte, error) {
	options := []string{
		"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "core.untrackedCache=false",
		"-c", "core.ignoreStat=false", "-c", "core.trustctime=true", "-c", "core.checkStat=default",
		"-c", "core.sparseCheckout=false", "-c", "index.sparse=false", "-c", "submodule.recurse=false",
		"-c", "maintenance.auto=false", "-c", "gc.auto=0", "-c", "worktree.useRelativePaths=false",
	}
	if checkout == "" {
		options = append(options, "--git-dir="+g.commonDir)
	} else {
		options = append(options, "--work-tree="+checkout)
	}
	// #nosec G204 -- Git is fixed. Callers use internal command flags and validated full IDs, tokens, and absolute paths as separate operands.
	cmd := exec.CommandContext(ctx, "git", append(options, args...)...)
	cmd.Dir = g.commonDir
	if checkout != "" {
		cmd.Dir = checkout
	}
	cmd.Env = append(project.GitEnvironment(cmd.Environ()), "GIT_OPTIONAL_LOCKS=0", "GIT_NO_REPLACE_OBJECTS=1",
		"GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL=", "GIT_NO_LAZY_FETCH=1")
	if g.lock != nil {
		cmd.ExtraFiles = []*os.File{g.lock}
	}
	output, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, ErrWorkspaceGit
	}
	return output, nil
}

func (g resourceGit) verifySource(ctx context.Context, owner project.ID, run tracking.RunID, dataDir, commit string) error {
	identity := project.Identity{ID: owner, CommonDir: g.commonDir}
	if !identity.VerifyCommonDir() {
		return ErrWorkspaceOwnership
	}
	if err := ownedDirectory(g.commonDir, false, false); err != nil {
		return ErrWorkspaceOwnership
	}
	if err := ownedDirectory(filepath.Join(g.commonDir, "worktrees"), false, false); err != nil && !errors.Is(err, os.ErrNotExist) {
		return ErrWorkspaceOwnership
	}
	common, err := g.run(ctx, "", "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	runDir := resourceRunDirectory(dataDir, owner, run)
	if string(common) != g.commonDir+"\n" || atOrBelowReservedPath(runDir, g.commonDir) {
		return ErrWorkspaceOwnership
	}
	// A repository using --separate-git-dir may report a different primary
	// worktree path. Check the destinations even if some are yet to be created.
	for _, path := range []string{dataDir, filepath.Join(dataDir, workspaceDirectory), filepath.Dir(runDir), runDir} {
		if source, err := project.Discover(ctx, path); err == nil && source.ID == owner {
			return ErrWorkspaceOwnership
		}
	}
	paths, err := g.registrations(ctx)
	if err != nil {
		return err
	}
	for index, path := range paths {
		// The primary record can be inferred from the common directory. The
		// discovery above checks the actual primary checkout, if it exists.
		if index != 0 && atOrBelowReservedPath(runDir, path) {
			return ErrWorkspaceOwnership
		}
	}
	return g.verifyCommit(ctx, commit)
}

func (g resourceGit) verifyCommit(ctx context.Context, commit string) error {
	oid, err := g.run(ctx, "", "rev-parse", "--verify", "--end-of-options", commit+"^{commit}")
	if err != nil {
		return err
	}
	if string(oid) != commit+"\n" {
		return tracking.ErrInvalid
	}
	return nil
}

func (g resourceGit) registrations(ctx context.Context) ([]string, error) {
	output, err := g.run(ctx, "", "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	var paths []string
	for field := range strings.SplitSeq(string(output), "\x00") {
		if path, matched := strings.CutPrefix(field, "worktree "); matched {
			if !validPath(path) {
				return nil, ErrWorkspaceOwnership
			}
			paths = append(paths, path)
		}
	}
	return paths, nil
}

func (g resourceGit) add(ctx context.Context, path, commit, token string) error {
	_, err := g.run(ctx, "", "worktree", "add", "--detach", "--no-checkout", "--lock", "--reason", token, "--", path, commit)
	return err
}

func (g resourceGit) remove(ctx context.Context, path string, unlock bool) error {
	if unlock {
		if _, err := g.run(ctx, "", "worktree", "unlock", "--", path); err != nil {
			return err
		}
	}
	_, err := g.run(ctx, "", "-c", "core.ignoreCase=false", "worktree", "remove", "--", path)
	return err
}

// Configured filters can execute local commands during checkout or status.
// Read the effective config in the actual linked checkout before either.
func (g resourceGit) checkFilters(ctx context.Context, checkout string) error {
	output, err := g.run(ctx, checkout, "config", "--includes", "--name-only", "--null", "--list")
	if err != nil {
		return err
	}
	for key := range strings.SplitSeq(string(output), "\x00") {
		if strings.HasPrefix(key, "filter.") {
			return ErrWorkspaceFilters
		}
	}
	return nil
}

type workspace struct {
	bundle tracking.RunResources
	owned  OwnedResources
	git    resourceGit
}

func (w workspace) checkRoot(create bool) error {
	root, parent := w.owned.Directory, filepath.Dir(w.owned.Directory)
	if err := ownedDirectory(parent, create, true); err != nil {
		if !create && errors.Is(err, os.ErrNotExist) {
			return err
		}
		return errors.Join(ErrWorkspaceOwnership, err)
	}
	if create {
		err := os.Mkdir(root, 0700)
		switch {
		case err == nil:
			return w.writeMarker()
		case !errors.Is(err, os.ErrExist):
			return errors.Join(ErrWorkspaceOwnership, err)
		}
	}
	if err := ownedDirectory(root, false, true); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return err
		}
		return errors.Join(ErrWorkspaceOwnership, err)
	}
	data, err := readWorkspaceFile(filepath.Join(root, workspaceMarker))
	if err != nil || data != w.bundle.Token+"\n" {
		return ErrWorkspaceOwnership
	}
	return nil
}

func (w workspace) writeMarker() error {
	path := filepath.Join(w.owned.Directory, workspaceMarker)
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0600)
	if err != nil {
		return errors.Join(ErrWorkspaceOwnership, err)
	}
	file := os.NewFile(uintptr(fd), path)
	_, writeErr := file.WriteString(w.bundle.Token + "\n")
	return errors.Join(writeErr, file.Sync(), file.Close())
}

func (w workspace) checkRootFiles() error {
	entries, err := os.ReadDir(w.owned.Directory)
	for _, entry := range entries {
		if entry.Name() != workspaceMarker && entry.Name() != filepath.Base(w.owned.Worktree) {
			return ErrWorkspaceFiles
		}
	}
	return err
}

func (w workspace) removeRoot() error {
	if err := w.checkRoot(false); err != nil {
		return err
	}
	if err := w.checkRootFiles(); err != nil {
		return err
	}
	for _, path := range []string{filepath.Join(w.owned.Directory, workspaceMarker), w.owned.Directory} {
		if err := os.Remove(path); err != nil {
			// A failure after unlinking is ambiguous on replay. An empty but
			// markerless directory still requires manual inspection.
			return err
		}
	}
	return nil
}

func (w workspace) inspect(ctx context.Context) (*tracking.WorktreeIdentity, bool, error) {
	paths, err := w.git.registrations(ctx)
	if err != nil {
		return nil, false, err
	}
	var found bool
	for _, path := range paths {
		if strings.EqualFold(path, w.owned.Worktree) {
			if found || path != w.owned.Worktree {
				return nil, false, ErrWorkspaceOwnership
			}
			found = true
		}
	}
	checkout, err := os.Lstat(w.owned.Worktree)
	if errors.Is(err, os.ErrNotExist) && !found {
		if w.bundle.Worktree != nil {
			if _, err := os.Lstat(w.adminDir(w.bundle.Worktree)); !errors.Is(err, os.ErrNotExist) {
				return nil, false, ErrWorkspaceOwnership
			}
		}
		return nil, false, nil
	}
	if err != nil || !found || !usableWorktreeDir(checkout) {
		return nil, false, ErrWorkspaceOwnership
	}
	gitFile := filepath.Join(w.owned.Worktree, ".git")
	metadata, err := readWorkspaceFile(gitFile)
	adminPath, valid := strings.CutPrefix(strings.TrimSuffix(metadata, "\n"), "gitdir: ")
	adminRoot := filepath.Join(w.git.commonDir, "worktrees")
	if err != nil || !valid || !validPath(adminPath) || filepath.Dir(adminPath) != adminRoot {
		return nil, false, ErrWorkspaceOwnership
	}
	if err := ownedDirectory(adminRoot, false, false); err != nil {
		return nil, false, ErrWorkspaceOwnership
	}
	admin, err := os.Lstat(adminPath)
	if err != nil || !usableWorktreeDir(admin) {
		return nil, false, ErrWorkspaceOwnership
	}
	back, err := readWorkspaceFile(filepath.Join(adminPath, "gitdir"))
	if err != nil || strings.TrimSuffix(back, "\n") != gitFile {
		return nil, false, ErrWorkspaceOwnership
	}
	common, err := readWorkspaceFile(filepath.Join(adminPath, "commondir"))
	if err != nil || strings.TrimSuffix(common, "\n") != "../.." {
		return nil, false, ErrWorkspaceOwnership
	}
	lock, err := readWorkspaceFile(filepath.Join(adminPath, "locked"))
	proof := &tracking.WorktreeIdentity{Checkout: worktreeInode(checkout), Admin: worktreeInode(admin), Name: filepath.Base(adminPath)}
	if errors.Is(err, os.ErrNotExist) {
		return proof, false, nil
	}
	if err != nil || strings.TrimSuffix(lock, "\n") != w.bundle.Token {
		return nil, false, ErrWorkspaceOwnership
	}
	return proof, true, nil
}

func (w workspace) adminDir(proof *tracking.WorktreeIdentity) string {
	return filepath.Join(w.git.commonDir, "worktrees", proof.Name)
}

func usableWorktreeDir(info os.FileInfo) bool {
	return info.IsDir() && owned(info) && info.Mode().Perm()&0022 == 0
}

func worktreeInode(info os.FileInfo) tracking.FileIdentity {
	stat := info.Sys().(*syscall.Stat_t)
	return tracking.FileIdentity{Device: uint64(stat.Dev), Inode: uint64(stat.Ino)}
}

func matchesWorktree(expected, observed *tracking.WorktreeIdentity) bool {
	return expected != nil && observed != nil && *expected == *observed
}

func readWorkspaceFile(path string) (string, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", err
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 || info.Sys().(*syscall.Stat_t).Nlink != 1 || !owned(info) {
		return "", ErrWorkspaceOwnership
	}
	const limit = 8192
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || len(data) > limit {
		return "", ErrWorkspaceOwnership
	}
	return string(data), nil
}

func (w workspace) pristine(proof *tracking.WorktreeIdentity) (bool, error) {
	index, err := os.Lstat(filepath.Join(w.adminDir(proof), "index"))
	switch {
	case err == nil:
		if !index.Mode().IsRegular() || !owned(index) || index.Mode().Perm()&0022 != 0 || index.Sys().(*syscall.Stat_t).Nlink != 1 {
			return false, ErrWorkspaceOwnership
		}
		return false, nil
	case !errors.Is(err, os.ErrNotExist):
		return false, err
	}
	entries, err := os.ReadDir(w.owned.Worktree)
	return err == nil && len(entries) == 1 && entries[0].Name() == ".git", err
}

func (w workspace) pinned(proof *tracking.WorktreeIdentity) error {
	head, err := readWorkspaceFile(filepath.Join(w.adminDir(proof), "HEAD"))
	if err != nil {
		return ErrWorkspaceOwnership
	}
	if head != w.bundle.Commit+"\n" {
		return ErrWorkspaceDirty
	}
	return nil
}

func (w workspace) checkCheckout(ctx context.Context, proof *tracking.WorktreeIdentity) (bool, error) {
	if err := w.pinned(proof); err != nil {
		return false, err
	}
	pristine, err := w.pristine(proof)
	if err != nil {
		return false, err
	}
	return pristine, w.git.checkFilters(ctx, w.owned.Worktree)
}

func (w workspace) populate(ctx context.Context, proof *tracking.WorktreeIdentity) error {
	pristine, err := w.checkCheckout(ctx, proof)
	if err != nil {
		return err
	}
	if pristine {
		if _, err := w.git.run(ctx, w.owned.Worktree, "read-tree", "-m", "-u", w.bundle.Commit); err != nil {
			return err
		}
	}
	return w.checkStatus(ctx)
}

func (w workspace) inspectRemoval(ctx context.Context, proof *tracking.WorktreeIdentity, allowPristine bool) (bool, error) {
	pristine, err := w.checkCheckout(ctx, proof)
	if err != nil || pristine && allowPristine {
		return pristine, err
	}
	return false, w.checkStatus(ctx)
}

func (w workspace) checkStatus(ctx context.Context) error {
	listed, err := w.git.run(ctx, w.owned.Worktree, "ls-files", "-v", "-z")
	if err != nil {
		return err
	}
	for path := range bytes.SplitSeq(listed, []byte{0}) {
		if len(path) > 0 && path[0] != 'H' {
			return ErrWorkspaceDirty
		}
	}
	// Git can hide a distinct untracked name when the repository folds case.
	status, err := w.git.run(ctx, w.owned.Worktree, "-c", "core.ignoreCase=false", "status", "--porcelain=v1", "-z", "--no-renames",
		"--untracked-files=all", "--ignored=traditional", "--ignore-submodules=none")
	if err != nil {
		return err
	}
	for entry := range strings.SplitSeq(strings.TrimSuffix(string(status), "\x00"), "\x00") {
		if entry == "" {
			continue
		}
		path, ignored := strings.CutPrefix(entry, "!! ")
		if !ignored || !skills.OwnedInstallation(w.owned.Worktree, path) {
			return ErrWorkspaceDirty
		}
	}
	return nil
}
