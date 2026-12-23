# Shipit

Shipit is a user-scoped CLI, terminal board, and background daemon for
orchestrating user-defined development flows in Git repositories. Its default tracking
backend is local. The daemon owns the bbolt database, and the CLI talks to
it over a private Unix socket.

## Install

### From a release

Shipit publishes pre-built executables as GitHub Releases of the private
`nsoufr/shipit` repository. Downloads need your own GitHub access to that
repository: an authenticated [gh](https://cli.github.com) or a token with
read access to its contents. There is no public mirror and no Docker or Go
needed. With gh, run the release's installer:

```sh
gh release download --repo nsoufr/shipit --pattern install.sh --output - | sh
```

To pin a version, name it twice:
`gh release download v1.2.3 --repo nsoufr/shipit --pattern install.sh --output - | sh -s -- --version v1.2.3`.
Without gh, export `GITHUB_TOKEN` (or `GH_TOKEN`), for example a
fine-grained token with read-only Contents access to the repository, and
fetch the installer from the tagged source through the GitHub API:

```sh
printf 'header = "Authorization: Bearer %s"\n' "$GITHUB_TOKEN" |
  curl -fsSL --proto '=https' --config - -H 'Accept: application/vnd.github.raw' \
    'https://api.github.com/repos/nsoufr/shipit/contents/scripts/install.sh?ref=v1.2.3' |
  sh -s -- --version v1.2.3
```

The `printf` keeps the token out of the process list. The installer
detects Linux or macOS on amd64 or arm64 and downloads the matching
executable, `SHA256SUMS` and `RELEASE.txt` from the latest release, or
from `--version vX.Y.Z`. It uses gh when gh is installed and
authenticated. Otherwise it uses the GitHub REST API with `GITHUB_TOKEN`
or `GH_TOKEN`, which it sends only to `api.github.com` and never prints
or stores. It refuses a missing or mismatched checksum, a `RELEASE.txt`
for another tag or platform, and an executable that reports another
version, and installs nothing in those cases. It stages the executable
in the target directory and renames it to `~/.local/bin/shipit`, or to
`shipit` in `--prefix DIR`. Draft releases are not installable until
they are published.

A first installation prints the next steps: `shipit` in a terminal,
which starts the daemon from your shell, and `shipit init` in your
repository. The installer never starts a daemon, runs init, installs skills or touches harness
directories. When Shipit is already installed at the target, it upgrades
as described in [Update and roll back](#update-and-roll-back).
`--repo OWNER/NAME` selects another repository. See
[releases](docs/releases.md) for all options and for publishing.

curl and gh downloads are not quarantined on macOS. If you download an
executable with a browser instead, verify it against `SHA256SUMS`, then
clear the quarantine attribute before running it:
`xattr -d com.apple.quarantine shipit-darwin-arm64`. Shipit executables
are not signed or notarized.

### Build from source

From a clean checkout, run `make release` with Docker and Docker Compose.
The pinned development container builds with its local Go toolchain and
cached modules. You do not need Go on the host. The build prints a directory
under `bin/releases/VERSION-COMMIT`, where `COMMIT` is the full Git commit.
A checkout at an annotated `vX.Y.Z` tag builds version `X.Y.Z`. Any other
commit builds the development version `0.1.0-dev`.
`RELEASE.txt` records its CLI version, the tag when there is one,
commit, Git tree, compiler, pinned build base, and executable targets.
`SHA256SUMS` covers that file and all four executables. Keep both files
with the artifacts and compare the recorded commit with the checkout you
intend to install. The checksums establish byte integrity.

Task 44 release verification covers Linux. The macOS executables are
cross-built, and native macOS verification is deferred.

| System | `uname -m` | Executable |
| --- | --- | --- |
| Linux | `x86_64` | `shipit-linux-amd64` |
| Linux | `aarch64` | `shipit-linux-arm64` |
| macOS | `x86_64` | `shipit-darwin-amd64` |
| macOS | `arm64` | `shipit-darwin-arm64` |

From the printed release directory, verify the checksums and inspect
`RELEASE.txt`. On Linux use `sha256sum -c SHA256SUMS`. On macOS use
`shasum -a 256 -c SHA256SUMS`. For a first installation, choose the executable
for your Linux architecture and run the following with its filename. If a Shipit binary
already exists, follow the update procedure below.

```sh
artifact=shipit-linux-amd64  # Choose your executable from the table.
"$PWD/$artifact" version
mkdir -p "$HOME/.local/bin"
install -m 0755 "$artifact" "$HOME/.local/bin/shipit"
export PATH="$HOME/.local/bin:$PATH"
shipit version
```

The CLI reports `shipit VERSION`, for example `shipit 1.2.3` or
`shipit 0.1.0-dev`. Use the full commit in the release directory and
manifest to distinguish development builds with the same version. Add
`$HOME/.local/bin` to your shell's PATH for later sessions.

## Start the daemon

Run `shipit` in a terminal. When no daemon answers for the runtime
directory, it starts one from that shell and then opens the overview. The
daemon is detached from the terminal, so it keeps running after you close
it, and it inherits the shell's environment unchanged. Harness sessions
therefore find the same tools your shell finds, such as `claude` in
`~/.local/bin`. Its output goes to the private `daemon.log` in the Shipit
data directory.

```sh
shipit              # starts the daemon when none is running, then the overview
shipit daemon ps    # the running daemon: PID, start, version, directories, runs
shipit daemon kill  # ask it to shut down and wait until it is gone
```

Only bare `shipit` and `shipit init`, on an interactive terminal, start a
daemon. Every other command reports that the daemon is unavailable and
tells you to run `shipit` in a terminal. An agent session may start it the
same way; the daemon then has that session's environment, without its
run-scoped flow credential. `shipit daemon` alone still runs the daemon in
the foreground. See [daemon lifecycle](docs/cli.md#daemon-lifecycle).

### Moving from the user service

Earlier versions ran the daemon as a launchd LaunchAgent or a systemd user
unit. Shipit no longer installs, starts or reads either, and has no
`shipit service` command. An old definition that points at the new
executable fails to start, because its `daemon --launchd-identity=…` or
`daemon --systemd-notify` argument is no longer accepted. Remove it by hand
once, with the daemon stopped:

```sh
# macOS
launchctl bootout "gui/$(id -u)/com.contribyard.shipit"
rm ~/Library/LaunchAgents/com.contribyard.shipit.plist

# Linux
systemctl --user disable --now shipit.service
rm ~/.config/systemd/user/shipit.service
systemctl --user daemon-reload
```

Then run `shipit` in a terminal. An executable from before this change has
no `shipit daemon kill`, so the installer and `shipit upgrade` cannot stop
its daemon: stop the old service as above before upgrading from it.

## Set up a project

From an existing Git worktree, initialize Shipit and verify readiness.

```sh
shipit init --role build=codex --role qa=claude-code
shipit health
shipit project execution get
```

The role options are examples. Select the harnesses and optional exact model
aliases available to you. Init needs a running daemon. On an interactive
terminal it starts one from your shell when none is running, exactly as
bare `shipit` does; elsewhere, run `shipit` in a terminal first. It registers
the repository with execution paused, and installs the flow's skills in its
main worktree. Use `--skill-target codex` or `--skill-target claude` to select
one harness. Run `shipit skills sync` from the repository to update the
project copies. The installer reports conflicts and backs up entries before
replacing them with consent. The board offers the selected phase's skill or
a picker when there are several. It sends the full skill text if the harness
lacks the current project copy. See
[skill installation and updates](docs/skills.md).

A session without a terminal for the overview can run `shipit daemon` in
the foreground instead. Use the same path overrides on every command. See
[configuration](docs/configuration.md) and [CLI directory options](docs/cli.md#daemon-and-directories).

If health fails, run `shipit daemon ps`. When no daemon is running, run
`shipit` in a terminal. When a start fails, the message names the log file
to read.

## Daily use

Run the task and inbox commands in the registered worktree. The overview
(`shipit` alone) runs from any directory: outside a registered worktree it
opens the project picker, and its dispatch starts harnesses in the project's
registered repository. tmux 3 or later is optional: with it on `PATH`,
dispatched harnesses keep running in background sessions you can leave with
Shift+← and return to from the overview; without it they run in the
foreground. See [background sessions](docs/overview.md#background-sessions).
Choose the model, reasoning effort, permission mode and extra directories
those sessions start with, per harness and phase, with `shipit project
launch set`, for example `shipit project launch set --harness claude --model
opus --permission plan --add-dir ~/dev/shared-docs`. See
[launch settings](docs/configuration.md#launch-settings).

```sh
shipit task create --title "Fix search pagination" --original-report "Page 2 omits results"
shipit task list
shipit task get --task-id TASK_ID
shipit inbox list --unread --unresolved
shipit    # open the overview
shipit report daily --timezone America/Sao_Paulo
```

The overview, `shipit metrics`, and daily reports share the same phase figures
for their reporting windows. They show phase and status time, throughput,
queues, lead time to the flow’s done phase, and autopilot outcomes.
See [project metrics](docs/metrics.md) and [daily reports](docs/daily-reports.md).

Use the IDs and revisions from the CLI or `--json` output when editing a task
or recording an inbox action. `inbox get` reads an entry without acknowledging
or resolving it. In the board, use Tab for phases, arrow keys for selection,
Enter for details, `i` for the inbox, and `q` to exit. The Native details view
can open an eligible harness session after confirmation. The overview uses each card’s recorded phase and status. Task details keep earlier delivery and monitoring evidence readable. See [overview keys](docs/overview.md), [CLI commands](docs/cli.md),
and [daily reports and optional inbox delivery](docs/daily-reports.md).

Projects can choose a named flow in Shipit's configuration or use an accepted
repository flow. Inspect the layout and review changes with `shipit flow show`.
Use `shipit task move` or the board’s `g` shortcut to place a card, and
`shipit task report` to record a skill result. See [project flows](docs/flows.md)
for command arguments and receipts. Press **Shift+A** to toggle a declared
autopilot on a phase tab or for the selected card’s phase on Overview. A phase
can also supervise a script that gathers input and calls `shipit flow run`.
Declare phase watchers to run periodic checks for eligible cards. Watchers can
report or move a card through the CLI. The [six-phase GitHub example](examples/six-phase/README.md) includes merge, deployment and post-deploy checks. Create a card with
`--phase qa --pr-url URL` to review an outside PR. Earlier workflow decisions
are available through `shipit task decision list` and earlier monitoring
records through `shipit tad list`. Use `shipit project probe-history` to
inspect archived deployment probes.

## Optional Todoist tracking

With the daemon running, open Todoist's browser authorization and check
the granted account and access.

```sh
shipit todoist login
shipit todoist status
```

Then follow [Todoist project binding](docs/todoist-tracking.md#activate-a-project)
to verify a remote project and use its sections for the effective flow. Shipit
creates missing phase sections and preserves existing sections. Login
establishes authorization, and binding verifies the project mapping. Migrating an existing board requires its own reviewed
reconciliation of IDs, comments, links, hierarchy, and historical evidence.
Keep the project paused during that work. Enable execution explicitly with
the current revision after reviewing the effective flow and completing any migration. See [execution control](docs/project-execution.md).
Use `shipit todoist disconnect` to clear local authorization.

## Update and roll back

To upgrade an installed release, run:

```sh
shipit upgrade --check   # report the installed version and the latest release
shipit upgrade           # confirm, then install the latest release
```

`shipit upgrade` uses the same GitHub access as the installer (an
authenticated gh, else `GITHUB_TOKEN` or `GH_TOKEN`). It downloads the
target release's `install.sh` and runs it for its own executable, so it
performs the steps below with the same checks, snapshot and refusals.
`--version vX.Y.Z` installs a given release, including an older one;
without it an older release is never offered. `--yes` skips the
confirmation, and `--force`, `--repo`, `--backup-dir` and the
global directory options are passed to the installer. Shipit never updates
itself automatically.

The release installer automates steps 2 to 4 when Shipit is already
installed at its target. It uses the configuration, data and runtime
directories that Shipit itself resolves; pass `--config-dir`, `--data-dir`
and `--runtime-dir` for others. It stops a running daemon with the
installed executable's `shipit daemon kill`, which asks the daemon that
answers on the runtime socket to shut down and waits until it is gone. A
daemon that is still starting or shutting down holds the runtime lock, and
the installer snapshots and replaces nothing until that lock is free. Like
that command, it refuses while daemon runs are in progress, and it also
refuses while Shipit's background harness sessions are running on its own
tmux server, unless you pass `--force`. `shipit daemon ps` lists the runs
in progress. The installer copies the previous executable and the
configuration and data directories into a new private (mode 700) snapshot
under `~/.local/share/shipit-backups` (`--backup-dir DIR`), replaces the
executable atomically and prints the snapshot path with rollback commands.
It starts nothing: run `shipit` in a terminal to start the new daemon.

1. Build or select the desired full-commit artifact. Verify its checksum
   and `RELEASE.txt`. Keep the previous executable and its manifest.
2. Record the effective config, data and runtime paths from
   `shipit daemon ps`. Inspect the runs it lists and stop the daemon with
   `shipit daemon kill` and the same directory choices. Confirm with
   `shipit daemon ps` that none is running.
3. With the daemon stopped, take a private snapshot of the complete config
   and data directories, including the database, the matching `artifacts`
   subtree, and any local credentials. Preserve permissions and store the
   snapshot at a separate destination. Also preserve separately managed
   scripts or files referenced from outside those directories. The runtime
   directory and socket are recreated on start. See [persistence](docs/persistence.md).
4. Replace the binary at the same absolute path with the verified
   executable. Stage the replacement on the same filesystem before a
   rename. For example, from the chosen artifact directory, create a
   temporary file with `mktemp "$HOME/.local/bin/.shipit.XXXXXX"`, run
   `install -m 0755` from the artifact into that file, then rename the
   staged file to `"$HOME/.local/bin/shipit"` after install succeeds.
5. Run `shipit` in a terminal to start the daemon, then check
   `shipit daemon ps`, health, and the registered project. When you next run init, inspect the skill receipt.
   Shipit backs up an intact project skill before updating it, and
   replaces an edited or unrecognized skill only with your consent, after a
   backup.

For rollback, stop the new daemon and preserve its data and configuration
in a separate private location. Restore the previous binary at the saved
path and its matching pre-update configuration and data snapshot to their
original paths before starting. Restoring the snapshot discards changes
made since that backup from the restored instance; keep the displaced copy
for reconciliation. Pair the database with its saved artifact files. Run
`shipit` in a terminal, then verify `shipit daemon ps`, health, and a known
task. If a skill update also needs rollback,
use its reported backup and check for edits made since that update.

## Validate

Run `make validate` on the host for the Docker-based development gate.
Use `make test-race-packages` to run the package race suite on its own.
Run `make release-test` for the artifact contract, including tagged
versions, and `make install-test` for the installer and publish scripts. With a verified release
for the current commit, run `make release-journey` to exercise the packaged
Linux executable with isolated daemons, real bbolt stores, synthetic harness
fixtures, terminal handoff and restoration, and interrupted-claim recovery.
The journey requires exactly one checksum for each of the five subjects in
`SHA256SUMS` and verifies all five before staging the executable.
