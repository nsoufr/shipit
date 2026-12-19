package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/upgrade"
)

const upgradeHelp = `Usage: shipit [global options] upgrade [--check] [--yes] [--version vX.Y.Z] [--force]
                                       [--repo OWNER/NAME] [--backup-dir DIR] [--unit-dir DIR]

Upgrade this Shipit executable to the latest GitHub release, or to --version.
Downloads use your own GitHub access: an authenticated gh, else GITHUB_TOKEN
or GH_TOKEN with read access to the release repository.

The release's install.sh performs the upgrade. It verifies the executable,
stops a running user service, snapshots the configuration and data
directories, replaces this executable atomically, restarts the service and
waits for health. It refuses while background harness sessions run unless
--force. Check in-progress daemon runs before upgrading.

  --check            Report the installed version and the release; change nothing
  --yes              Skip the interactive confirmation
  --version vX.Y.Z   Install this release, including an older one
  --force            Upgrade while Shipit's background harness sessions run
  --repo OWNER/NAME  Release repository (default ` + upgrade.DefaultRepo + `)
  --backup-dir DIR   Where the installer keeps the snapshot
  --unit-dir DIR     The service's alternate unit or LaunchAgents directory
`

type upgradeResult struct {
	Installed  string `json:"installed"`
	Release    string `json:"release"`
	Status     string `json:"status"`
	Executable string `json:"executable"`
	pinned     bool
}

// upgradeRun installs a found release after confirmation.
type upgradeRun struct {
	plan      upgradeResult
	source    upgrade.Source
	release   upgrade.Release
	installer []string
	confirmed bool
}

func upgradeCommand(ctx context.Context, opts globalOptions, args []string) (any, error) {
	var check, yes, force bool
	var tag, backupDir, unitDir string
	repo := upgrade.DefaultRepo
	f := newFlags()
	f.boolean("check", &check)
	f.boolean("yes", &yes)
	f.boolean("force", &force)
	f.text("version", &tag)
	f.text("repo", &repo)
	f.text("backup-dir", &backupDir)
	f.text("unit-dir", &unitDir)
	if err := f.Parse(args); errors.Is(err, flag.ErrHelp) {
		return helpText(upgradeHelp), nil
	} else if err != nil || f.NArg() != 0 {
		return nil, argumentError
	}
	if tag != "" && !strings.HasPrefix(tag, "v") {
		tag = "v" + tag
	}
	if f.emptyValue("version", tag) || f.emptyValue("backup-dir", backupDir) || f.emptyValue("unit-dir", unitDir) ||
		tag != "" && !upgrade.ValidTag(tag) || !upgrade.ValidRepo(repo) || check && yes {
		return nil, argumentError
	}
	// A delegated harness run never replaces the user's executable.
	if os.Getenv(daemon.FlowLeaseEnv) != "" {
		return nil, daemon.ErrFlowCredential
	}
	executable, err := ownExecutable()
	if err != nil {
		return nil, err
	}
	source, err := upgrade.NewSource(repo, os.Getenv)
	if err != nil {
		return nil, upgradeProblem(err)
	}
	release, err := source.Find(ctx, tag)
	if err != nil {
		return nil, upgradeProblem(err)
	}
	plan := upgradeResult{
		Installed:  version,
		Release:    release.Tag,
		Status:     upgradeStatus(version, release.Tag, tag != ""),
		Executable: executable,
		pinned:     tag != "",
	}
	if check || plan.Status != "available" {
		return plan, nil
	}
	installer := []string{"--version", release.Tag, "--repo", repo, "--prefix", filepath.Dir(executable)}
	if force {
		installer = append(installer, "--force")
	}
	for _, option := range [][2]string{
		{"--backup-dir", backupDir},
		{"--unit-dir", unitDir},
		{"--config-dir", opts.configDir},
		{"--data-dir", opts.dataDir},
		{"--runtime-dir", opts.runtimeDir},
	} {
		if option[1] != "" {
			installer = append(installer, option[0], option[1])
		}
	}
	return upgradeRun{plan: plan, source: source, release: release, installer: installer, confirmed: yes}, nil
}

// ownExecutable is the path the installer replaces: the resolved executable,
// which must be named shipit because the installer installs DIR/shipit.
func ownExecutable() (string, error) {
	path, err := os.Executable()
	if err == nil {
		path, err = filepath.EvalSymlinks(path)
	}
	if err != nil || filepath.Base(path) != "shipit" {
		return "", problem{"unsupported_executable", "This executable is not installed as shipit. Install a release with its install.sh and --prefix instead.", 4}
	}
	return path, nil
}

// upgradeStatus compares the installed version with a release. A development
// build can always take a release. Without --version an older release is
// never offered.
func upgradeStatus(installed, release string, pinned bool) string {
	order, comparable := upgrade.Compare(installed, release)
	switch {
	case !comparable:
		return "available"
	case order == 0:
		return "up_to_date"
	case order > 0 && !pinned:
		return "newer_installed"
	default:
		return "available"
	}
}

func (u upgradeRun) run(ctx context.Context, progress io.Writer) (any, error) {
	if !u.confirmed {
		direction := "Upgrade"
		if order, ok := upgrade.Compare(u.plan.Installed, u.plan.Release); ok && order > 0 {
			direction = "Downgrade"
		}
		description := fmt.Sprintf("%s Shipit %s at %s to %s.\nThe release installer stops a running user service, snapshots the configuration and data, replaces the executable and restarts the service.",
			direction, u.plan.Installed, u.plan.Executable, u.plan.Release)
		if err := confirmFlowControl(ctx, description); err != nil {
			return nil, err
		}
	}
	dir, err := os.MkdirTemp("", "shipit-upgrade-")
	if err != nil {
		return nil, upgradeProblem(err)
	}
	defer os.RemoveAll(dir)
	script, err := u.source.DownloadInstaller(ctx, u.release, dir)
	if err != nil {
		return nil, upgradeProblem(err)
	}
	// The installer handles its own interrupts: it restores the previous
	// service before the rename and prints rollback steps after it. Shipit
	// waits for it instead of killing it mid-upgrade.
	cmd := exec.Command("/bin/sh")
	cmd.Args = append(append(cmd.Args, script), u.installer...)
	cmd.Stdout, cmd.Stderr = progress, progress
	if err := cmd.Run(); err != nil {
		return nil, installerProblem(err)
	}
	result := u.plan
	result.Status = "upgraded"
	return result, nil
}

func installerProblem(err error) error {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return problem{"upgrade_failed", fmt.Sprintf("The release installer stopped with exit status %d. Its output above says what changed and how to roll back.", exit.ExitCode()), 1}
	}
	return upgradeProblem(err)
}

func upgradeProblem(err error) error {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, upgrade.ErrNoCredentials):
		return problem{"github_credentials", "No GitHub access to the release repository. Run gh auth login, or export GITHUB_TOKEN or GH_TOKEN with read access to its contents.", 1}
	case errors.Is(err, upgrade.ErrUnauthorized):
		return problem{"github_unauthorized", "GitHub refused the credentials for the release repository. Check gh auth status or the token's access.", 1}
	case errors.Is(err, upgrade.ErrNoRelease):
		return problem{"release_not_found", "No published release was found. Check --version, --repo and your access to the repository.", 5}
	case errors.Is(err, upgrade.ErrInvalidRelease):
		return problem{"invalid_release", "The release has invalid metadata or no usable install.sh asset.", 1}
	case errors.Is(err, upgrade.ErrUnavailable):
		return problem{"github_unavailable", "GitHub could not be reached or answered unexpectedly. Check the network and retry.", 3}
	case errors.Is(err, upgrade.ErrAPIOverride):
		return problem{"invalid_api_override", err.Error(), 2}
	default:
		return problem{"upgrade_error", "Shipit could not prepare the upgrade: " + err.Error(), 1}
	}
}

func formatUpgrade(result upgradeResult) string {
	switch result.Status {
	case "up_to_date":
		return fmt.Sprintf("shipit %s is installed at %s and matches release %s.\n", result.Installed, result.Executable, result.Release)
	case "newer_installed":
		return fmt.Sprintf("shipit %s is installed at %s, newer than the latest release %s. Use --version to install another release.\n",
			result.Installed, result.Executable, result.Release)
	case "upgraded":
		direction := "upgraded"
		if order, ok := upgrade.Compare(result.Installed, result.Release); ok && order > 0 {
			direction = "downgraded"
		}
		return fmt.Sprintf("Shipit %s from %s to %s at %s.\n", direction, result.Installed, result.Release, result.Executable)
	default:
		run := "shipit upgrade"
		if result.pinned {
			run += " --version " + result.Release
		}
		return fmt.Sprintf("shipit %s is installed at %s.\nRelease %s is available. Run %s to install it.\n",
			result.Installed, result.Executable, result.Release, run)
	}
}
