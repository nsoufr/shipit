# Shipit

Shipit runs your development flow with Codex and Claude Code. It is a CLI, a
terminal board and a background daemon, all local to your user account.

Tasks are cards that move through phases you define, such as build, QA and
ship. Each phase names the skills an agent runs there. You start a skill from
the board, or let the phase's autopilot run it. Tracking is local, with
optional Todoist synchronization.

Shipit supports macOS and Linux on amd64 and arm64. It needs Git and at least
one of `codex` and `claude` on your `PATH`. With tmux 3 or later, sessions keep
running in the background; Codex autopilot requires it.

## Install

### From a release

```sh
curl -fsSL https://github.com/nsoufr/shipit/releases/latest/download/install.sh | sh
```

The script downloads without credentials, but it needs GitHub access to fetch
the executable: an authenticated [gh](https://cli.github.com) (`gh auth login`),
or a token in `GITHUB_TOKEN` or `GH_TOKEN`.
To pin a version, end the command with `| sh -s -- --version v1.2.3`.

The installer verifies checksums and writes `~/.local/bin/shipit`; add that
directory to your `PATH`. See [releases](docs/releases.md) for every option and
[building from source](docs/releases.md#build-from-source).

## Start

```sh
shipit              # start the daemon if none is running, then open the board
shipit daemon ps    # show the running daemon
shipit daemon kill  # stop it
```

Run `shipit` in a terminal. The daemon keeps running after you close the
terminal and inherits that shell's environment, so agent sessions find the
tools your shell finds. See [daemon lifecycle](docs/cli.md#daemon-lifecycle).

## Set up a project

In a Git worktree of the repository:

```sh
shipit init
shipit health
```

`init` registers the repository and installs the flow's skills for Codex and
Claude Code. To choose the harness of a role, repeat `--role`, for example
`shipit init --role build=codex --role qa=claude-code`.

A project starts with execution paused. You can run skills by hand from the
board. Autopilot, phase scripts and watchers also need execution enabled:

```sh
shipit project execution get
shipit project execution enable --revision 0 --actor "Your name"
```

Use the revision that `get` prints. The built-in flow has the phases Backlog,
Shaping, Build, QA, Ship and TAD (checks after deployment), and declares no
autopilot. To define your own phases, skills, autopilots and watchers, see
[project flows](docs/flows.md) and the
[six-phase example](examples/six-phase/README.md).

## Daily use

```sh
shipit task create --title "Fix search pagination" --original-report "Page 2 omits results"
shipit task list
shipit inbox list --unread --unresolved
shipit report daily --timezone UTC
```

Run task and inbox commands in the project's worktree, or pass `--repo DIR`.
The board opens from any directory.

| Key on the board | Action |
| --- | --- |
| Tab, arrows, Enter | Change phase, select a card, open it |
| `s`, `c` | Run the phase's skill, or send a prompt, for the card |
| Shift+← | Leave a background session running and return to the board |
| `g` | Move the card |
| Shift+A | Menu of the phase's automations, with the autopilot switch |
| `i`, `?`, `q` | Inbox, all keys, quit |

See [the overview](docs/overview.md) for the rest of the board, and
[launch settings](docs/configuration.md#launch-settings) to set the model,
effort and permissions of agent sessions.

## Update and roll back

```sh
shipit upgrade --check   # compare the installed version with the latest release
shipit upgrade           # confirm, then install the latest release
shipit                   # start the daemon again
```

`shipit upgrade` needs the same GitHub access as the installer. It stops the
daemon, saves a snapshot of the executable, configuration and data, and
replaces the executable. It refuses while daemon runs or background sessions
are active, unless you pass `--force`. Use `--version v1.2.3` for a given
release, including an older one.

You can also [roll back](docs/releases.md#roll-back) or
[update by hand](docs/releases.md#update-by-hand).

### Moving from the user service

Shipit v0.5.0 and earlier ran the daemon as a launchd or systemd user service.
Later versions do not use one, and cannot stop the old daemon for you. Before
upgrading from v0.5.0 or earlier, remove the service:

```sh
# macOS
launchctl bootout "gui/$(id -u)/com.contribyard.shipit"
rm ~/Library/LaunchAgents/com.contribyard.shipit.plist

# Linux
systemctl --user disable --now shipit.service
rm ~/.config/systemd/user/shipit.service
systemctl --user daemon-reload
```

Your configuration and data stay where they are.

## Documentation

| Topic | Pages |
| --- | --- |
| Use | [Command line](docs/cli.md) · [overview](docs/overview.md) · [configuration](docs/configuration.md) · [inbox](docs/inbox.md) |
| Automate | [Project flows](docs/flows.md) · [execution control](docs/project-execution.md) · [project skills](docs/skills.md) |
| Measure | [Metrics](docs/metrics.md) · [daily reports](docs/daily-reports.md) · [tokens and quota](docs/harness-usage.md) |
| Integrate | [Todoist](docs/todoist-tracking.md) · [daemon API](docs/daemon.md) · [harness execution](docs/harness-execution.md) · [MCP card tools](docs/mcp.md) |
| Operate | [Releases](docs/releases.md) · [persistence and backups](docs/persistence.md) |
| Develop | `make validate` runs every check in Docker. See [AGENTS.md](AGENTS.md), [PRODUCT.md](PRODUCT.md) and [tests](docs/releases.md#tests). |
