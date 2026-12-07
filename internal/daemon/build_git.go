package daemon

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/tracking"
)

var errBuildGit = errors.New("Build Git state could not be verified")

// BuildTransport is a trusted embedding override for isolated daemon tests.
// The CLI never configures it or routes a token through it.
type BuildTransport struct {
	API            string
	BareRepository string
}

type buildGit struct {
	dir      string
	worktree string
	objects  string
	remote   string
	token    string
	local    bool
	date     string
}

func openBuildGit(ctx context.Context, dataDir string, transport BuildTransport, row tracking.BuildSpec, token string) (buildGit, error) {
	return openOwnedRemoteGit(ctx, dataDir, transport, row.Repository.CommonDir, row.SCM.Repository, token)
}

func openOwnedRemoteGit(ctx context.Context, dataDir string, transport BuildTransport, commonDir string, repo scm.Repository, token string) (buildGit, error) {
	dir, err := os.MkdirTemp(dataDir, "build-git-")
	if err != nil {
		return buildGit{}, errBuildGit
	}
	git := buildGit{dir: dir, token: token, remote: "https://github.com/" + repo.Owner + "/" + repo.Name + ".git"}
	if transport.BareRepository != "" {
		git.local, git.remote = true, transport.BareRepository
	}
	if _, err := git.command(ctx, "init", "--bare", "--template=", "--object-format=sha1", "."); err != nil {
		git.close()
		return buildGit{}, err
	}
	git.objects = filepath.Join(commonDir, "objects")
	if err := ownedDirectory(git.objects, false, false); err != nil {
		git.close()
		return buildGit{}, errBuildGit
	}
	return git, nil
}

func (g buildGit) close() { _ = os.RemoveAll(g.dir) }

func (g buildGit) command(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	global := []string{"--literal-pathspecs", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false",
		"-c", "core.ignoreCase=false", "-c", "submodule.recurse=false", "-c", "gc.auto=0",
		"-c", "maintenance.auto=false", "-c", "credential.helper=", "-c", "http.followRedirects=false",
		"-c", "push.followTags=false"}
	if g.worktree != "" {
		global = append(global, "--work-tree="+g.worktree)
	}
	// #nosec G204 -- Git arguments are fixed operations with validated literal paths, immutable Git object IDs and one pinned remote.
	cmd := exec.CommandContext(ctx, "git", append(global, args...)...)
	cmd.Dir = g.dir
	cmd.Env = project.GitEnvironment([]string{"PATH=" + os.Getenv("PATH")})
	protocol := "https"
	if g.local {
		protocol = "file"
	}
	cmd.Env = append(cmd.Env, "GIT_ALLOW_PROTOCOL="+protocol, "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0",
		"GIT_NO_REPLACE_OBJECTS=1", "GIT_NO_LAZY_FETCH=1")
	if g.objects != "" {
		cmd.Env = append(cmd.Env, "GIT_OBJECT_DIRECTORY="+g.objects)
	}
	if g.date != "" {
		cmd.Env = append(cmd.Env, "GIT_AUTHOR_DATE="+g.date, "GIT_COMMITTER_DATE="+g.date)
	}
	if !g.local && g.token != "" && (args[0] == "ls-remote" || args[0] == "fetch" || args[0] == "push") {
		header := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+g.token))
		cmd.Env = append(cmd.Env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0="+header)
	}
	var out harnessCapture
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil || out.truncated {
		return nil, errBuildGit
	}
	return out.data, nil
}

func (g buildGit) tip(ctx context.Context, branch string) (string, error) {
	ref := "refs/heads/" + branch
	data, err := g.command(ctx, "ls-remote", "--refs", "--", g.remote, ref)
	if err != nil || len(data) == 0 {
		return "", err
	}
	sha, ok := strings.CutSuffix(string(data), "\t"+ref+"\n")
	if !ok || !tracking.ValidResourceCommit(sha) {
		return "", errBuildGit
	}
	return sha, nil
}

func (g buildGit) fetchPrior(ctx context.Context, prior tracking.BuildPull) error {
	ref := "refs/heads/" + prior.Branch
	if _, err := g.command(ctx, "fetch", "--no-tags", "--no-write-fetch-head", "--no-auto-gc", "--", g.remote, ref); err != nil {
		return err
	}
	tip, err := g.tip(ctx, prior.Branch)
	if err != nil || tip != prior.Head {
		return errBuildGit
	}
	_, err = g.command(ctx, "cat-file", "-e", prior.Head+"^{commit}")
	return err
}

func (g buildGit) push(ctx context.Context, row tracking.Build) error {
	ref := "refs/heads/" + row.Branch
	_, err := g.command(ctx, "push", "--porcelain", "--force-with-lease="+ref+":"+row.Prior.Head,
		"--", g.remote, row.Candidate.Head+":"+ref)
	return err
}

func (w workspace) buildPaths(ctx context.Context) ([]string, error) {
	if err := w.pinned(w.bundle.Worktree); err != nil {
		return nil, err
	}
	path := w.owned.Worktree
	if err := w.git.checkFilters(ctx, path); err != nil {
		return nil, err
	}
	tracked, err := w.git.run(ctx, path, "ls-files", "-v", "-z")
	if err != nil {
		return nil, err
	}
	for entry := range bytes.SplitSeq(tracked, []byte{0}) {
		if len(entry) > 0 && entry[0] != 'H' {
			return nil, errBuildGit
		}
	}
	status, err := w.git.run(ctx, path, "-c", "core.ignoreCase=false", "status", "--porcelain=v1", "-z",
		"--no-renames", "--untracked-files=all", "--ignore-submodules=none")
	if err != nil {
		return nil, err
	}
	var paths []string
	for entry := range strings.SplitSeq(strings.TrimSuffix(string(status), "\x00"), "\x00") {
		if len(entry) < 4 || entry[2] != ' ' || entry[0] != ' ' && !strings.HasPrefix(entry, "?? ") ||
			!validBuildPath(entry[3:]) {
			return nil, errBuildGit
		}
		paths = append(paths, entry[3:])
	}
	slices.Sort(paths)
	return paths, nil
}

func (g buildGit) materialize(ctx context.Context, row tracking.Build, report buildReport,
	stopped time.Time) (string, string, error) {
	commands := [][]string{
		{"read-tree", row.Source},
		append([]string{"add", "--all", "--"}, report.Paths...),
		{"diff", "--quiet", "--no-ext-diff", "--ignore-submodules=none", "--"},
	}
	for _, args := range commands {
		if _, err := g.command(ctx, args...); err != nil {
			return "", "", err
		}
	}
	data, err := g.command(ctx, "diff-index", "--cached", "--name-only", "--no-renames", "-z", row.Source, "--")
	if err != nil || !sameBuildPaths(data, report.Paths) {
		return "", "", errBuildGit
	}
	tree, err := g.object(ctx, "write-tree")
	if err != nil {
		return "", "", err
	}
	parent := row.Source
	if row.Prior != (tracking.BuildPull{}) {
		parent = row.Prior.Head
		if _, err := g.command(ctx, "merge-base", "--is-ancestor", row.Source, parent); err != nil {
			return "", "", err
		}
	}
	parentTree, err := g.object(ctx, "rev-parse", "--verify", "--end-of-options", parent+"^{tree}")
	if err != nil || parentTree == tree {
		return "", "", errBuildGit
	}
	g.date = strconv.FormatInt(stopped.Unix(), 10) + " +0000"
	head, err := g.object(ctx, "-c", "user.name=Shipit", "-c", "user.email=shipit@users.noreply.github.com",
		"-c", "commit.gpgSign=false", "commit-tree", tree, "-p", parent, "-m", "Shipit Build "+string(row.RunID),
		"--no-gpg-sign")
	return head, tree, err
}

func sameBuildPaths(data []byte, paths []string) bool {
	text, ok := strings.CutSuffix(string(data), "\x00")
	actual := strings.Split(text, "\x00")
	slices.Sort(actual)
	return ok && slices.Equal(actual, paths)
}

func (g buildGit) object(ctx context.Context, args ...string) (string, error) {
	data, err := g.command(ctx, args...)
	id, ok := strings.CutSuffix(string(data), "\n")
	if err != nil || !ok || !tracking.ValidResourceCommit(id) {
		return "", errBuildGit
	}
	return id, nil
}

// preparePublishedBuildRemoval never rewrites files. With the run's proven
// detached worktree, CAS only its private HEAD and populate its private index
// from the exact published commit. Removal still requires a clean checkout.
func (w workspace) preparePublishedBuildRemoval(ctx context.Context, proof *tracking.WorktreeIdentity, head string) error {
	headFile, err := readWorkspaceFile(filepath.Join(w.adminDir(proof), "HEAD"))
	if err != nil || headFile != w.bundle.Commit+"\n" && headFile != head+"\n" {
		return ErrWorkspaceOwnership
	}
	path := w.owned.Worktree
	if err := w.git.checkFilters(ctx, path); err != nil {
		return err
	}
	if _, err := w.git.run(ctx, path, "diff-index", "--cached", "--quiet", w.bundle.Commit, "--"); err != nil {
		if _, verifyErr := w.git.run(ctx, path, "diff-index", "--cached", "--quiet", head, "--"); verifyErr != nil {
			return ErrWorkspaceDirty
		}
	}
	if headFile != head+"\n" {
		if _, err := w.git.run(ctx, path, "update-ref", "--no-deref", "HEAD", head, w.bundle.Commit); err != nil {
			return err
		}
	}
	_, err = w.git.run(ctx, path, "read-tree", "--reset", head)
	return err
}
