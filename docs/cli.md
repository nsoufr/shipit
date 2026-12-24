# Shipit command line

```sh
shipit help                  # list the commands
shipit task update --help    # show a command's arguments
```

- Global options (`--json`, `--config-dir`, `--data-dir`, `--runtime-dir`) go
  before the command. Command options go after its action.
- Quote text that contains spaces. Use `--option=value` when a value starts
  with a dash; `--option -value` is rejected as ambiguous.

| Command | Where it is described |
| --- | --- |
| `shipit` | [Overview](overview.md) |
| `daemon`, `health` | [Daemon lifecycle](#daemon-lifecycle) |
| `init` | [Repository onboarding](#repository-onboarding) |
| `project`, `task` | [Projects and tasks](#projects-and-tasks), [execution control](project-execution.md), [launch settings](#launch-settings) |
| `flow` | [Project flows](#project-flows) |
| `skills` | [Project skills](skills.md) |
| `inbox` | [Inbox](#inbox) |
| `session` | [Native sessions](#native-sessions) |
| `metrics`, `report` | [Project metrics](metrics.md), [daily reports](daily-reports.md) |
| `todoist`, `project todoist`, `project settings` | [Todoist tracking](todoist-tracking.md) |
| `tad`, `project probe-history`, `task decision` | [Historical records](#card-placement-and-historical-decisions) |
| `upgrade` | [Releases](releases.md#upgrade) |

## Project flows

See [project flows](flows.md) for the schema, acceptance and autopilot.

| Command | Arguments beyond project scope | Use |
| --- | --- | --- |
| `flow show` | | Show the effective flow, the repository candidate and each autopilot: on, off, or paused for trust |
| `flow validate` | | Check the candidate and its files |
| `flow accept` | `--digest SHA256` | Accept the repository candidate you reviewed |
| `flow autopilot on\|off` | `--phase NAME` | Turn a phase's autopilot on or off, as Shift+A does on the board |
| `flow run` | `--phase NAME --input JSON`, optional `--task-id ID` | Admit one run of a scripted phase's autopilot skill |
| `flow trigger` | `--phase NAME --task-id ID`, optional `--actor LABEL` | Run the phase's skill on a queued card now |
| `flow script restart` | `--phase NAME`, optional `--actor LABEL` | Restart the phase's script |
| `flow watchers run` | `--phase NAME`, optional `--task-id ID` and `--actor LABEL` | Run the phase's watchers now |
| `flow release-claim` | `--run-id ID --actor LABEL --note TEXT`, optional `--resolve-inbox` and `--confirm-live` | Release the claim of an interrupted run without a card |

`accept`, `autopilot`, `trigger`, `script restart` and `watchers run` ask for
confirmation on an interactive terminal. The actor label of a trigger defaults
to `cli`. Their JSON receipts are `{"run_id"}` for `run` and `trigger`,
`{"phase","stopped"}` for `script restart` and `{"started","running"}` for
`watchers run`. The input of `flow run` is a JSON object of up to 16 KiB. A
full phase returns `phase_capacity`. See
[phase scripts](flows.md#supervise-a-phase-script),
[manual triggers](flows.md#trigger-automations-by-hand) and
[watchers](flows.md#watch-cards-in-a-phase).

## Daemon and directories

Commands talk to the daemon through a Unix socket in the runtime directory. The
daemon alone opens the database. `shipit health` checks that it is ready.
`project launch` and `upgrade` do not need it, and `skills sync` needs it only
for a repository flow.

Use the same directories for the daemon and its clients:

| Option | Directory | Notes |
| --- | --- | --- |
| `--config-dir DIR` | Holds `config.json` | Local tracking is the default without the file |
| `--data-dir DIR` | Database, artifacts, logs, credentials | |
| `--runtime-dir DIR` | Socket, lock, tmux server | Must be absolute, private to you and short enough for a Unix socket |

These options take precedence over the environment. See
[configuration](configuration.md) for the environment variables and defaults of
the first two. The runtime directory is the first available of:

1. `--runtime-dir DIR`
2. `SHIPIT_RUNTIME_DIR`, an absolute path
3. `$XDG_RUNTIME_DIR/shipit`, when `XDG_RUNTIME_DIR` is absolute
4. `shipit-<effective user ID>` under the canonical system `/tmp`

Relative configuration and data overrides resolve from the working directory.
The daemon creates its data and runtime directories when needed, and needs
canonical, absolute paths without symbolic links. To run isolated daemons, give
each its own runtime and data directories. The [daemon documentation](daemon.md)
describes path ownership and socket limits.

## Repository onboarding

```sh
shipit init --role build=codex --role qa=claude-code:example-model
shipit --json init --repo /work/example --skill-target codex
```

Run `init` inside a Git worktree, or pass `--repo DIR`. It registers the
repository as a project, named after Git's common directory or `--name`, and
installs the flow's skills. All linked worktrees share one project. A new
project starts paused. Running init again keeps the project's name, tasks and
execution state.

| Option | Meaning |
| --- | --- |
| `--role ROLE=HARNESS[:MODEL]` | Set a project route. Repeat for more roles. `HARNESS` is `codex` or `claude-code`. Without a model, the harness uses its default. |
| `--global-role ROLE=HARNESS[:MODEL]` | Set a route for every project. Project routes override it. |
| `--backend local` | Tracking backend. Only `local` can be initialized; for Todoist, initialize first and then [bind the project](todoist-tracking.md#activate-a-project). |
| `--skill-target codex\|claude` | Install skills for this harness only. Repeat for both, the default. |
| `--replace-conflicts`, `--keep-conflicts` | Answer every skill conflict. On a terminal without `--json`, init asks instead. |
| `--skill-backup-dir DIR` | Absolute directory for skill backups. Default `skill-backups` in the data directory. |
| `--codex-executable`, `--claude-executable PATH` | Use this harness executable. |

Skill conflicts work as in [`shipit skills sync`](skills.md#updates-and-conflicts).
Setup writes stay outside the repository, except for the project skills.

Init needs a daemon. On an interactive terminal it starts one, as bare `shipit`
does (see [automatic start](#automatic-start)), after its own checks. Anywhere
else it starts nothing: with no daemon it exits 3 and asks you to run `shipit`
in a terminal, and while a daemon is starting or shutting down it exits 7 with
`daemon_transition`. The daemon checks that its directories match before it
registers the project.

With `--json`, init prints a versioned receipt with the project ID,
registration, Git source, effective configuration, execution state, daemon and
skill results, and next steps. `complete` goes to stdout. On an error after
discovery, stderr carries the same receipt under `onboarding`, beside the coded
`error`. `partial` can mean a working project with unavailable or conflicting
skills. `uncertain` means that a write was interrupted. In both cases, rerun
with the same directories and options.

## Daemon lifecycle

```sh
shipit                     # start the daemon when none is running, then open the overview
shipit init                # in a worktree: start it too, then register the project
shipit daemon ps           # describe the running daemon; --json before daemon for JSON
shipit daemon kill         # ask it to shut down and wait until it is gone
shipit daemon kill --force # also while daemon runs are in progress
shipit daemon              # run the daemon in the foreground
```

The daemon is an ordinary process that you start from your shell. There is no
launchd or systemd service. To remove the one of v0.5.0 or earlier, see
[moving from the user service](../README.md#moving-from-the-user-service). After
you replace the executable, restart the daemon so that both have the same
version.

### Automatic start

Only bare `shipit` and `shipit init` start a daemon, and only on an interactive
terminal: standard output is a terminal, and standard input is a terminal with
a known window size whose foreground process group is the command's. `--json`
does not change that. Any other command that needs the daemon exits 3 with `The
local daemon is unavailable. Run shipit in a terminal to start it.` An overview
that loses its daemon shows `daemon disconnected` and starts no other.

When no daemon listens on the runtime socket, the command prints `Starting the
Shipit daemon. Its log is <data dir>/daemon.log.` to standard error if that is
a terminal, starts its own executable as `daemon` with the same directories,
waits up to 30 seconds for it to answer, and goes on. If it does not become
ready, the command exits 3 (`daemon_start`) with `The Shipit daemon did not
become ready. See <data dir>/daemon.log.` Bare `shipit` starts it only after
every check the overview needs, so a `shipit` that cannot open the overview
(exit 4) leaves no daemon behind.

- **Terminal.** The daemon runs in its own session without a controlling
  terminal. Closing the terminal or pressing Ctrl-C in the overview does not
  reach it. It gets none of the shell's other open descriptors.
- **Environment.** It inherits the shell's working directory and environment,
  except `SHIPIT_FLOW_CREDENTIAL`, the credential of an agent's run. To change
  its environment, stop it and run `shipit` from a shell that has the new one.
- **Log.** Its output is appended to `daemon.log` in the data directory, mode
  `0600`. Shipit does not rotate or truncate it. A log that is not a regular
  file of yours, has more than one link or is accessible to others is refused
  with exit 1 (`unsafe_path`), and nothing is started.
- **One daemon.** The runtime lock says whether a daemon owns the runtime
  directory. While it is held and nothing answers, a daemon is starting or
  shutting down, and the command waits. When it is free, the command starts the
  daemon. If two terminals start at once, one daemon wins and both use it.
- **Agent sessions.** A process that holds a run-scoped credential may start
  the daemon under the same rules, or run `shipit daemon`. The daemon then has
  that session's environment, without the credential.

`shipit daemon --detached` is internal to the automatic start. Run by hand, it
is an invalid argument (exit 2).

### `shipit daemon ps`

```text
Shipit daemon is running (PID 4242)
  Started      2026-12-23T10:00:00Z, automatically from a shell
  Version      1.4.0
  Executable   /home/me/.local/bin/shipit
  Started in   /home/me/src/example
  Config       /home/me/.config/shipit
  Data         /home/me/.local/share/shipit
  Runtime      /run/user/1000/shipit
  Log          /home/me/.local/share/shipit/daemon.log
  Daemon runs  1 in progress, 1 managed session
    build · task 0123… · run run_89ab… · managed session
```

The daemon that answers on the runtime socket describes itself. No PID file is
read. The text output escapes control characters in quoted form; `--json`
carries the exact values. A foreground daemon has no log file.

`--json` prints `status` (`running`), `pid`, `started_at`, `shipit_version`,
`executable`, `working_dir`, `start` (`automatic` or `foreground`),
`config_dir`, `data_dir`, `runtime_dir`, `log_file` (empty for a foreground
daemon), `active_runs`, `managed_sessions` and `runs`.

- `active_runs` counts the daemon runs that have started and not settled.
- `managed_sessions` counts those that are interactive sessions on Shipit's
  tmux server.
- `runs` names up to 32 of them with `project_id`, `task_id`, `phase`, `run_id`
  and `managed_session`.
- Sessions you start from the board are not daemon runs and are not counted.

With no daemon, `ps` exits 3 (`unavailable`). While a daemon holds the runtime
lock and does not answer, it exits 7 (`daemon_transition`): it is starting or
shutting down, so try again in a moment.

### `shipit daemon kill`

`kill` asks the daemon that answers on the runtime socket to shut down, and
waits up to 60 seconds until it has released the socket, the database and the
runtime lock. Shipit never signals a process or uses a PID from disk, so it can
stop only the daemon that answered. If a daemon is starting or shutting down,
`kill` waits within the same 60 seconds.

| Outcome | Exit | Output |
| --- | --- | --- |
| Stopped | 0 | `Stopped the Shipit daemon (PID N).` JSON `{"status":"stopped","runtime_dir":…,"pid":N}` |
| No daemon | 0 | `No Shipit daemon is running for <runtime dir>.` JSON `{"status":"not_running","runtime_dir":…}`, with `"waited":true` when one was starting or shutting down |
| Runs in progress | 6 | Names the runs. JSON error code `daemon_busy`, with the same `runs` array as `ps` |
| Still shutting down after the wait | 7 | JSON error code `daemon_stop_pending`. Check `shipit daemon ps` before starting another |

With `--force`, the runs in progress are interrupted. The output says how many
(`interrupted_runs` in JSON), and the next daemon's
[startup recovery](project-execution.md#startup-recovery) settles them. Sessions
started from the board keep running either way, and the next daemon
[finds them](overview.md#the-daemon-owns-the-sessions).

An interrupt or termination signal shuts a foreground daemon down the same
way.

## Projects and tasks

Commands with project scope use the current Git worktree, or take
`--project-id ID` or `--repo DIR`. Linked worktrees resolve to the same
project. Project IDs are 64 lowercase hexadecimal characters. Task IDs are 32.

| Command | Arguments |
| --- | --- |
| `project create` | `--name NAME`, optional `--description TEXT` |
| `project get` | Project scope |
| `project update` | `--revision N`, one or both of `--name NAME` and `--description TEXT` |
| `project list` | Optional `--limit N` and `--cursor CURSOR`. No project scope |
| `task create` | `--title TITLE`, optional `--original-report TEXT`, `--phase NAME`, `--pr-url HTTPS_URL`, `--priority N` and repeated `--label LABEL` |
| `task get` | `--task-id ID` |
| `task update` | `--task-id ID`, `--revision N`, and at least one of `--title`, `--description`, `--pr-url`, `--priority`, and `--label` or `--clear-labels` |
| `task list` | Optional `--limit N` and `--cursor CURSOR` |

- A new task starts queued in the flow's first phase, or in `--phase`. The
  original report is copied to the description and never changes afterwards.
- Priorities run from 1 (highest) to 4 (lowest, the default).
- `--label` sends the complete replacement list. `--description=` and
  `--pr-url=` clear those fields.
- Updates change only the named fields. If the record is no longer at the
  revision you pass, Shipit returns `conflict`. Read it again before retrying.
- Lists are in ascending ID order, 50 per page by default and 1 to 100 with
  `--limit`. Pass `next_cursor` from the JSON result as `--cursor`. An empty
  value marks the last page.
- A project configured for Todoist returns `unsupported_backend` until its
  [binding](todoist-tracking.md#activate-a-project) is verified.
- A daemon run can use `task update` only to add its own card's pull request
  link, with `--pr-url` alone. See
  [run-scoped credentials](flows.md#flow-control-unattended-execution-and-recovery).

## Launch settings

`shipit project launch` sets the model, reasoning effort, permission and extra
directories of a project's Claude and Codex sessions, per harness, with optional
overrides per phase. It reads and writes `config.json` directly, without the
daemon. See [launch settings](configuration.md#launch-settings) for the allowed
values and how they resolve.

```sh
shipit project launch get
shipit project launch set --harness claude --model opus --effort high --permission plan \
  --add-dir /home/me/dev/shared-docs --add-dir /home/me/dev/api-specs
shipit project launch set --harness claude --phase build --permission acceptEdits
shipit project launch set --harness codex --sandbox workspace-write --approval on-request --effort high
shipit project launch unset --harness codex --phase qa --field sandbox
shipit project launch unset --harness claude --phase build
```

| Command | Arguments |
| --- | --- |
| `project launch get` | Project scope |
| `project launch set` | `--harness claude\|codex`, optional `--phase PHASE`, at least one of `--model`, `--effort`, `--permission` (Claude), `--sandbox` and `--approval` (Codex), repeated `--add-dir DIR`; optional `--revision REVISION` |
| `project launch unset` | `--harness claude\|codex`, optional `--phase PHASE`, repeated `--field FIELD`, optional `--revision REVISION` |

`set` changes only the named fields. Repeated `--add-dir` values replace the
profile's list. `unset --field` clears `model`, `effort`, `permission`,
`sandbox`, `approval` or `add-dirs`; without `--field` it removes the profile.

The result reports the stored `settings`, the `resolved` profile of each harness
and phase, whether anything `changed`, and the configuration's `revision`. Pass
that `--revision` to refuse the change if the file changed since.

| Error | Exit | Meaning |
| --- | --- | --- |
| `launch_setting` | 4 | The value is refused. The message says why |
| `launch_unregistered` | 5 | The project has no entry in the configuration |
| `conflict` | 6 | The configuration changed since `--revision` |
| `configuration_write` | 1 | Shipit cannot safely write the configuration |
| `configuration_write_uncertain` | 7 | The change may have been published. Run `project launch get` |

## Inbox

The inbox is local and works for every registered project, including those that
use Todoist. All commands take project scope.

```sh
shipit --json inbox create --kind decision --message "Review the implementation plan"
shipit --json inbox list --unresolved --unread
shipit --json inbox get --entry-id "$entry"
shipit --json inbox read --entry-id "$entry" --revision 1 --actor "Reviewer"
shipit --json inbox resolve --entry-id "$entry" --revision 2 --actor "Reviewer" --disposition acknowledged
```

| Command | Arguments beyond project scope |
| --- | --- |
| `inbox create` | `--kind KIND --message TEXT`, optional `--task-id ID`, `--action-hint TEXT`, provenance and repeated `--artifact ID:VERSION` |
| `inbox get` | `--entry-id ID` |
| `inbox list` | Optional `--unread`, `--unresolved`, `--limit N` and `--cursor CURSOR` |
| `inbox read` | `--entry-id ID --revision N --actor LABEL` |
| `inbox resolve` | `--entry-id ID --revision N --actor LABEL --disposition acknowledged\|dismissed`, optional `--note TEXT` |

- Kinds are `decision`, `shaping_handoff`, `findings`, `interrupted_run`,
  `integration_failure`, `missed_tad`, `defect` and `notification`.
- Provenance is `--source`, `--author` and `--reference`, as for
  [task evidence](#task-comments-and-artifacts). `--artifact` pins an exact
  version of an artifact of the entry's task.
- Reading and resolving are separate. `get` and `list` change neither. A
  resolution records a disposition; it changes no task and grants no authority.
- Every action needs the entry's current revision, also when repeated. Repeating
  a read returns the first reader. Repeating a resolution with the same actor,
  disposition and note returns the same entry.
- With both filters, an entry must match both. A filtered page can be short or
  empty and still have a `next_cursor`; continue with the same filters until it
  is empty.

After `uncertain_write` or a failed output, check with `inbox get` before you
read or resolve again. After an uncertain create, list the inbox first: a second
create makes a second entry. See [local inbox](inbox.md) for limits.

## Output and exit codes

Results go to stdout and errors to stderr. Text output quotes untrusted text and
omits raw errors from the daemon and other programs. Put `--json` first to get
JSON errors even for malformed arguments that follow.

A successful command prints one JSON object with the
[daemon result fields](daemon.md). Pages always have `items` and `next_cursor`.
Help is text in both modes. An error looks like
`{"error":{"code":"not_found","message":"The requested record was not found in this scope."}}`.

| Exit | JSON error code | Meaning |
| --- | --- | --- |
| 0 | | Success |
| 1 | `configuration_error`, `project_discovery`, `unsupported_backend`, `unsafe_path`, `daemon_in_use`, `protocol_error`, `response_too_large`, `corrupt_store`, `output_error`, `internal_error` | Configuration, startup, protocol, output, or storage failure |
| 2 | `invalid_arguments` | Command or option syntax error |
| 3 | `unavailable`, `daemon_start` | The daemon is unreachable or did not become ready |
| 4 | `invalid_input`, `request_too_large` | Rejected tracking input |
| 4 | `phase_capacity`, `invalid_flow`, `flow_credential_denied` | No free slot in the phase, an invalid flow, or an operation a run's credential does not allow |
| 4 | `interactive_confirmation_required`, `confirmation_declined` | The operation needs a confirmation on a terminal, or you declined it |
| 5 | `not_found` | Record absent in the requested scope |
| 6 | `conflict`, `daemon_busy` | The record already exists or an expected revision, subject or parent differs; or daemon runs are in progress |
| 7 | `uncertain_write`, `daemon_stop_pending`, `daemon_transition` | A write may have committed without a usable reply; or a daemon is starting or shutting down |
| 130 | `canceled` | Interrupted without an uncertain write |

Sections of this page list the codes of their own commands.

The CLI never retries an uncertain write. Read the current records and
revisions to learn the outcome. A signal after dispatch can also end in
`uncertain_write`, because cancellation cannot guarantee a rollback. After
`output_error`, a write may already be committed, so check before retrying.

## Task comments and artifacts

Evidence commands take project scope and `--task-id ID`. An evidence ID resolves
only within its task.

| Command | Additional arguments |
| --- | --- |
| `task comment add` | `--body TEXT`, optional provenance |
| `task comment get` | `--comment-id ID` |
| `task comment list` | Optional `--limit N` and `--cursor CURSOR` |
| `task artifact create` | `--title TITLE --input FILE`, optional provenance |
| `task artifact append` | `--artifact-id ID --title TITLE --input FILE`, optional provenance |
| `task artifact get` | `--artifact-id ID --version N` |
| `task artifact list` | Optional `--limit N` and `--cursor CURSOR` |
| `task artifact versions` | `--artifact-id ID`, optional `--limit N` and `--cursor CURSOR` |
| `task artifact export` | `--artifact-id ID --version N` and either `--output FILE` or `--stdout` |

Record provenance with `--source human|harness|external|unknown` (default
`unknown`), `--author TEXT` and `--reference TEXT`. Comments are append-only.
Artifacts start at version 1, and `append` adds the next version under the same
ID. Comments and artifacts list by ID; versions list oldest first.

**Upload.** `--input` takes a regular file of up to 1 GiB, not a symbolic link.
Empty files are valid. Keep the file unchanged during the upload. The command
makes one attempt; after `uncertain_write`, check the artifacts or versions
before retrying.

**Export to a file.** `--output FILE` verifies the bytes and then publishes the
file, without overwriting an existing entry. The directory must exist, stay in
place and support hard links and sync. The path must be valid UTF-8. The result
has the artifact metadata and the `path`. A failed transfer publishes nothing;
a crash can leave a private `.shipit-export-*` directory.

**Export to stdout.** `--stdout` streams raw bytes, even with `--json`. Only exit
status 0 means that size and digest were verified. After any other status,
discard the bytes you received.

A lone `-` is rejected as a file name. Use `./-`.

| Exit | JSON error code | Meaning |
| --- | --- | --- |
| 1 | `artifact_input`, `artifact_output`, `artifact_content` | File access, staging, or stored content verification failed |
| 1 | `artifact_export_published` | The destination was published before a later failure. Inspect it before retrying |
| 4 | `artifact_too_large`, `invalid_transfer` | The body exceeds the limit, or does not match its declared size and digest |
| 6 | `artifact_destination_exists` | The destination already exists |

## Task relationships

Commands take project scope and `--task-id ID`: the child for parent changes,
the waiting task for dependency changes. All tasks belong to one project.

| Command | Additional arguments |
| --- | --- |
| `task relationship attach` | `--parent-id ID` |
| `task relationship detach` | `--expected-parent-id ID` |
| `task relationship reparent` | `--expected-parent-id ID --parent-id ID` |
| `task relationship add-dependency` | `--prerequisite-id ID` |
| `task relationship remove-dependency` | `--prerequisite-id ID` |
| `task relationship get` | |

- `attach` expects a child without a parent. `detach` and `reparent` check the
  expected parent and return `conflict` when it differs.
- A change that already holds succeeds without writing anything.
- A cycle across parent links and dependencies returns `cycle` (exit 4).
- After an uncertain reply, read the graph before submitting again.

`get` returns the parent, children, prerequisites and dependents from one read.
Its `graph_revision` identifies the parent, children and prerequisites you
reviewed. It advances when any of them changes, even if a later edit restores
the same IDs. Edits that change nothing, and changes to dependents, leave it
alone. The task revision is independent of the graph.

## Split a task

`task split` creates a child and links it in one transaction:

```text
shipit task split --task-id PARENT --revision N --child-id ID --title TITLE --scope TEXT
  --actor LABEL [--plan-artifact-id ID --plan-version N]
```

Choose a new `--child-id` of 32 lowercase hexadecimal characters and keep it
with the request. The child starts queued in the parent's phase, with the scope
as its original report. Its `split` record keeps the original parent, revision,
actor and plan reference. The result has the child as `task` and its current
`parent_id`.

After an uncertain write, read that child ID or repeat the exact request: a
repeat returns the existing child and its current parent. The same ID with a
different request, or a competing graph edit, returns `conflict`.

## Card placement and historical decisions

`shipit task move` places a card by hand. `shipit task report` records a skill's
outcome. Both take the card's current revision and an audit actor. See
[reports and moves](flows.md#move-a-card-or-report-a-skill-result).

These commands read evidence recorded by earlier versions:

| Command | Reads |
| --- | --- |
| `task decision get --task-id ID --version N` | One decision |
| `task decision list --task-id ID` | A task's decisions |
| `tad list --task-id ID [--schedule-id SCHEDULE]` | Monitoring schedules |
| `tad history --task-id ID --schedule-id SCHEDULE --window N` | A window's decisions |
| `project probe-history [RUN_ID]` | An archived deployment probe, or the latest |

### Releasing an interrupted run's claim

When Shipit cannot tell whether an interrupted run's process stopped, it keeps
the run's claim. Check the process yourself, then record that it stopped:

```sh
shipit task decision release-claim --task-id ID --revision N --run-id RUN \
  --actor "Operator" --note "Checked: no process left" --resolve-inbox
```

- `--run-id` is the run in the `interrupted_run` inbox entry.
- `--note` says what you checked, up to 2048 bytes.
- The inbox entry must already be resolved, or `--resolve-inbox` resolves it as
  acknowledged with the same actor and note.

The daemon first looks for processes whose working directory is inside the
run's workspace, with `/proc` on Linux and `lsof` on macOS. For an autopilot run
in main mode it checks the borrowed checkout. It never signals a process,
because it cannot match a PID to the original launch. If it finds any, it writes
nothing and returns `claim_process_live` with each PID and command. Stop them
and retry, or add `--confirm-live` to record the release with them. A check that
cannot run is recorded as `unavailable` and does not block the release.

One transaction releases the claim, resolves the inbox entry when asked, and
writes an immutable record. The card keeps its phase and status and advances its
revision; move a failed card to queued to retry it. The workspace and the
decision version stay as they were. Repeating the same revision, actor and note
returns the recorded release.

| JSON error code | Exit | Meaning |
| --- | --- | --- |
| `claim_run_mismatch` | 6 | The run is not the one of the task's interrupted claim |
| `claim_inbox_unresolved` | 6 | The inbox entry is unresolved and `--resolve-inbox` was not given |
| `claim_process_live` | 6 | Processes run in the workspace and `--confirm-live` was not given |
| `claim_release_recorded` | 6 | The release was already recorded with another revision, actor or note |
| `claim_not_held` | 4 | No interrupted run holds the task's claim |

A stale revision returns `decision_revision` (exit 6). For a run without a card,
use `shipit flow release-claim`.

The socket is restricted to your user, and any of your processes can call these
operations. The actor label is stored for audit and proves nothing. Use decision
commands only for explicit human choices: task reports, artifact provenance and
agent outcomes do not authorize them.

## Native sessions

```sh
shipit session status <task>              # runs and the last handoff
shipit session open <task>                # continue the run's conversation in this terminal
shipit session open --run-id ID <task>    # when several runs qualify
```

Options, including `--project-id ID` or `--repo DIR`, go before the task ID.

`open` continues the conversation of a finished run in the worktree it ran in.
It needs a foreground terminal and Codex 0.174.0 or later, or Claude Code
2.1.337 or later in 2.x, on the daemon's `PATH`. It works on macOS and Linux.

`status` lists up to 32 runs of each kind:

- **Selectable runs**: verified, with their original isolated workspace. You can
  open these.
- **Released runs** (`released_runs` in JSON): finished, workspace gone. Display
  only.
- **Other daemon runs** (`historical_runs`): `running`, `process_uncertain` or
  `continuation_unavailable` in `candidate_details.state`. Display only.

A skill run also shows, when known, its number in the retry series, its outcome
(reported, failed or timed out), `manual` if it was triggered, and a short
reason, such as `run 6/6 · failed` and `exited without a task report`. In JSON
these are the optional `outcome`, `manual`, `attempt`, `limit` and `reason` of
`candidate_details`.

| Error | Exit | Meaning |
| --- | --- | --- |
| `native_cli` | 1 | The daemon found no `codex` or `claude`, or the one it found is too old, has no usable resume options, or took more than 3 seconds to answer `--version` or `--help`. The message says which |
| `native_terminal` | 4 | Not a foreground terminal, or, on macOS, a process with about 1,020 open files, which cannot read the session's keys |
| `native_missing` | 5 | No verified continuation |
| `native_ambiguous` | 6 | Several runs qualify. Pass `--run-id` |
| `native_workspace` | 6 | The run's workspace is unavailable or ambiguous |
| `native_busy` | 6 | Another native session is open or uncertain |
| `native_unsupported` | 4 | The run recorded no usable session identity |
| `native_start_failed`, `native_exit_failed` | 1 | The harness could not start, or exited with a nonzero status |
| `native_ownership_uncertain` | 7 | The harness stopped responding and its end is not confirmed. Shipit keeps the worktree |
| `native_reply_uncertain` | 7 | The outcome is unknown. Check `session status` before opening again |

With `--json`, stdout has a structured status or exit receipt. See
[native execution and ownership](harness-execution.md#native-continuation).

## Review an outside pull request

```sh
shipit task create --title "Review change" --phase qa --pr-url https://github.com/OWNER/REPO/pull/123
```

The URL is card metadata that skills and watchers can use to read provider
evidence. The [example flow](../examples/six-phase/README.md) reviews a GitHub
pull request and tracks its merge and deployment.
