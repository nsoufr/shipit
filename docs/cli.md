# Shipit command line

Run `shipit help` for the command list and `shipit task update --help` for
the arguments to a specific command. Put global options before the command
and command options after its action. Quote text containing whitespace.
Use the `--option=value` form when a value begins with a dash. A dash-leading
token following an option that takes a value is rejected as ambiguous.

## Project flows

Use `shipit flow show` to inspect the effective definition and repository
candidate, `shipit flow validate` to check the candidate and its files, and
`shipit flow accept --digest SHA256` to record acceptance of that review.
The commands support `--repo DIR`, `--project-id ID`, and the global `--json`
flag. For each declared autopilot, `show` displays whether it is on, off,
or paused for flow trust. Toggle it with **Shift+A** on the board. See
[project flows](flows.md) for the schema and acceptance lifecycle.

Use `shipit flow run --project-id ID --phase NAME --input JSON [--task-id ID]`
to admit an invocation of a scripted phase’s autopilot skill. Input is a JSON
object of up to 16 KiB. The JSON receipt contains `run_id`. A full phase
returns `phase_capacity`. See
[phase script supervision](flows.md#supervise-a-phase-script) for the script
environment and shared phase limits.

Use `shipit flow trigger --phase NAME --task-id ID`, `shipit flow script
restart --phase NAME` and `shipit flow watchers run --phase NAME [--task-id ID]`
to start a declared automation by hand now. Each takes `--project-id ID` or
`--repo DIR`, an optional `--actor LABEL` (default `cli`) and an interactive
confirmation. Their JSON receipts are `{"run_id"}`, `{"phase","stopped"}` and
`{"started","running"}`. See
[trigger automations by hand](flows.md#trigger-automations-by-hand).

A phase watcher runs its own check for a card. It can use the same
`task report` and `task move` commands as a skill. See
[phase watchers](flows.md#watch-cards-in-a-phase) for arguments, logs and
failure notices.

## Daemon and directories

```sh
shipit daemon
shipit health
```

Bare `shipit` on a terminal starts the daemon for you; see
[Daemon lifecycle](#daemon-lifecycle). You can also
run `daemon` in a foreground process and use `health` from another process to
check readiness. An interrupt or termination signal gracefully shuts down the
daemon and releases its socket and database. A graceful exit reports the
stopped state. Ordinary commands use the configured Unix socket and leave
database ownership to the daemon.

Configuration and data paths follow the [existing precedence](configuration.md).
Use `--config-dir DIR` for the directory containing `config.json` and
`--data-dir DIR` for the persistent database directory. Both flags precede
their corresponding Shipit environment overrides. Configuration defaults to local tracking when the file is absent.
The onboarding command can publish the initial file and update named routes. The daemon creates the
data and runtime directories as needed. Use canonical, absolute daemon
paths without symbolic-link components. Relative configuration and data
overrides resolve from the process working directory.

The runtime directory uses the first available source in this order.

1. `--runtime-dir DIR`
2. `SHIPIT_RUNTIME_DIR`
3. `$XDG_RUNTIME_DIR/shipit` when `XDG_RUNTIME_DIR` is absolute
4. `shipit-<effective user ID>` under the canonical system `/tmp` path

The runtime flag and Shipit runtime environment override require an absolute
path. The runtime directory must be private to the user and short enough for
the Unix socket. Use the same runtime directory for the daemon and its clients.
Use separate runtime and data directories to isolate daemon instances. The
[daemon documentation](daemon.md) describes path ownership and socket limits.

## Repository onboarding

Run `shipit init` inside a Git worktree, or supply `--repo DIR`. All linked
worktrees share one project. The daemon creates the local project when it
is absent, using the name derived from Git's common directory or `--name`.
The project also records the canonical Git common directory as its source.
Repeating initialization preserves that association, the saved project name,
tasks, and execution state. New projects start paused.

```sh
shipit init --role build=codex --role qa=claude-code:example-model
shipit --json init --repo /work/example --skill-target codex
```

Tracking defaults to local. Use `--backend local` to select it explicitly.
A selected Todoist backend produces an unsupported-backend error. Role
routing inherits the saved global settings. Use repeated
`--role ROLE=HARNESS[:MODEL]` options for project routes and
`--global-role ROLE=HARNESS[:MODEL]` options for global routes. Each named
route replaces that route in its scope. The omission of a model selects
the harness default, and a supplied model is retained exactly. Route
settings use the harness name `claude-code`.

Shipit first contacts the daemon at the selected runtime directory. On an
interactive terminal, with no daemon there, init starts one from your shell
exactly as bare `shipit` does: the same detached start, the same wait and
the same errors (see [Automatic start](#automatic-start)). It does so after
its own checks of the worktree, the options and the configuration, and
then proceeds. "Interactive terminal" means the same as for bare `shipit`:
standard output is a terminal, and standard input is a terminal with a
known window size whose foreground process group is init's. `--json` does
not change that. Anywhere else init starts nothing: with no daemon it
exits 3 with `No Shipit daemon is running for the selected directories.
Run shipit in a terminal to start it, then rerun init.`, and while a daemon
is starting or shutting down it exits 7 with code `daemon_transition`. The
daemon verifies its own directory settings before configuring or
registering the project.

By default init attempts the project skill install for both Codex and
Claude. Use repeated `--skill-target codex` or `--skill-target claude`
options to narrow the request. Each harness accepts an absolute trusted
executable override and a pair of absolute skill and legacy directory
overrides. See `shipit init --help` for their names. The backup location
defaults to `skill-backups` under the Shipit data directory and accepts
an absolute `--skill-backup-dir` override. Shipit confines setup writes
to user directories outside the repository and reports unavailable or
incompatible harnesses. Conflicting skills are handled as in
`shipit skills sync`: on a terminal without `--json`, init asks whether to
replace (after a backup) or keep each one; `--replace-conflicts` or
`--keep-conflicts` answers them all; otherwise they are left unchanged and
reported, and init is `partial`. See [Personal skills](skills.md).

With `--json`, init emits a versioned receipt containing the project
ID, registration, Git source, effective configuration and execution state, daemon
and skill results, and next steps as each becomes known. Success is
`complete` on stdout. An error after discovery includes the same
receipt under `onboarding` alongside the coded `error` on stderr. For
example, `partial` may include a working local project and unavailable
or conflicting skills. An interrupted write may report `uncertain`.
Rerun with the same directories and options to reconcile a partial or
uncertain onboarding. Configuration publication may survive if
registration is interrupted.

## Daemon lifecycle

The daemon is an ordinary process that you start from your shell. Shipit
installs no launchd or systemd service.

```sh
shipit                     # starts the daemon when none is running, then the overview
shipit init                # in a worktree: starts it too, then registers the project
shipit daemon ps           # the daemon that answers for the runtime directory
shipit --json daemon ps
shipit daemon kill         # ask it to shut down and wait until it is gone
shipit daemon kill --force # also while daemon runs are in progress
shipit daemon              # run the daemon in the foreground instead
```

### Automatic start

Bare `shipit` and `shipit init` on an interactive terminal check the
runtime socket. When no daemon listens there (the socket is absent or
refuses connections), the command starts its own executable as `daemon`
with the same resolved `--config-dir`, `--data-dir` and `--runtime-dir`,
waits up to 30 seconds for a daemon to answer `health`, and goes on: bare
`shipit` opens the overview and init registers the project.

An interactive terminal is one a person is at: standard output is a
terminal, and standard input is a terminal with a known window size whose
foreground process group is the command's. Bare `shipit` starts the daemon
only after these checks, which are the ones the overview needs to open, so
a `shipit` that cannot open the overview (exit 4) leaves no daemon behind.

- When the start begins, one line goes to standard error if that is a
  terminal, before the overview's first frame and apart from any `--json`
  result: `Starting the Shipit daemon. Its log is <data dir>/daemon.log.`

- The daemon runs in its own session, without a controlling terminal, so
  closing the terminal, its hangup and Ctrl-C in the overview do not reach
  it. Its standard input is the null device. It gets no other open
  descriptor of the shell: one left open as in `shipit 3>file` does not
  reach it.
- Its standard output and error are appended to `daemon.log` in the data
  directory. Shipit creates the file with mode `0600` and refuses a file
  that is not a regular file owned by you, has more than one link or is
  accessible to group or other. Such a file, a FIFO included, is refused
  at once with `The daemon data directory, runtime directory or socket
  path is unsafe.` (exit 1), and nothing is started. Shipit does not rotate
  or truncate the log.
- It inherits the starting shell's working directory and its environment,
  with one exception: `SHIPIT_FLOW_CREDENTIAL`, the run-scoped credential
  of an agent session, is dropped, so a daemon never carries a run's
  credential into the sessions it starts. `PATH` and every other variable
  are the shell's, so harness sessions find the tools your shell finds. To
  change the daemon's environment, stop it and run `shipit` from a shell
  that has the new one.
- The single-instance runtime lock says whether a daemon owns the runtime
  directory. A daemon holds it from before it opens the database until
  after it has removed its socket and closed the database. While the lock
  is held and nothing answers, a daemon is starting or shutting down: the
  command starts nothing against it and waits. Once the lock is free and
  still nothing answers, it starts the daemon, without waiting out the 30
  seconds.
- When two terminals start at once, the lock admits one daemon. The other
  started process exits with status 75 and its shell waits for the first
  daemon and uses it. Should that daemon be gone again before it answers,
  the shell starts the daemon itself, at most three times in one command.
- When the daemon does not become ready, `shipit` exits 3 with
  `The Shipit daemon did not become ready. See <data dir>/daemon.log.`
  (JSON code `daemon_start`) and opens nothing.

Only bare `shipit` and `shipit init` on an interactive terminal start a
daemon. Every other command, and these two anywhere else, leave it alone: a
command that needs the daemon exits 3 with `The local daemon is
unavailable. Run shipit in a terminal to start it.` An overview that loses
its daemon shows `daemon disconnected` and does not start another.

An agent session, a process that carries a run-scoped flow credential
(`SHIPIT_FLOW_CREDENTIAL`), may start the daemon under the same rules, and
may run `shipit daemon`. The daemon then has that session's environment
(its `PATH` and any sandbox variables) without the credential. `shipit
daemon --detached` is the internal hand-off of the automatic start: run by
hand it is an invalid argument (exit 2), because the daemon would report a
log file that it does not write.

### `shipit daemon ps`

`ps` asks the daemon that answers on the runtime socket to describe
itself (`daemon.process`). Nothing is read from a PID file. The text output
shows a value that holds a control or formatting character as a quoted Go
string with that character escaped, for example
`Started in   "/work/odd\x1b[2Kname"`, so what the daemon reports cannot
forge lines on the terminal. `--json` carries the exact values, encoded.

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

A foreground daemon reads `in the foreground` and
`Log          none: its output goes to its own terminal`. With no run the
last line is `Daemon runs  none in progress`. `--json` prints one object:
`status` (`running`), `pid`, `started_at`, `shipit_version`, `executable`,
`working_dir`, `start` (`automatic` or `foreground`), `config_dir`,
`data_dir`, `runtime_dir`, `log_file` (empty for a foreground daemon),
`active_runs`, `managed_sessions` and `runs`. `active_runs` counts the
daemon runs that have started and not settled, `managed_sessions` those
whose harness is an interactive session on Shipit's tmux server, and `runs`
names up to 32 of them with `project_id`, `task_id`, `phase`, `run_id` and
`managed_session`. The sessions the daemon starts for the overview's
dispatches and resumes are not daemon runs and are not counted.

When no daemon is running, `ps` exits 3, the status of every unavailable
daemon, with `No Shipit daemon is running for <runtime dir>. Run shipit in
a terminal to start it.` (JSON code `unavailable`). It says so only when
the runtime lock is free. While a daemon holds the lock and does not
answer, `ps` exits 7 with `A Shipit daemon holds <runtime dir> and does not
answer: it is starting or shutting down. Try again in a moment.` (JSON code
`daemon_transition`).

### `shipit daemon kill`

`kill` sends the daemon that answers on the runtime socket a shutdown
request (`daemon.stop`) and waits up to 60 seconds until it is gone: the
daemon closes the connection only after it released the socket, the
database and the runtime lock, and `kill` returns only once that lock is
free. Shipit never signals a process and never uses a PID read from disk,
so it can only stop the daemon that answered. When nothing answers while a
daemon holds the lock, one is starting or shutting down: `kill` waits
within the same 60 seconds, stops a daemon that becomes ready, and reports
"no daemon" only after the lock was released.

| Outcome | Exit | Output |
| --- | --- | --- |
| Stopped | 0 | `Stopped the Shipit daemon (PID N).` JSON `{"status":"stopped","runtime_dir":…,"pid":N}` |
| No daemon | 0 | `No Shipit daemon is running for <runtime dir>.` JSON `{"status":"not_running","runtime_dir":…}` |
| A daemon was starting or shutting down and is gone | 0 | `No Shipit daemon is running for <runtime dir>. One that was starting or shutting down has released the runtime directory.` JSON adds `"waited":true` |
| Runs in progress | 6 | `The Shipit daemon (PID N) has 1 run in progress: build · task … · run …. Let it finish, or rerun with --force to interrupt it.` JSON error code `daemon_busy` with the same `runs` array as `ps` |
| Still shutting down after the wait | 7 | JSON error code `daemon_stop_pending`. Check `shipit daemon ps` before starting another. The same when a daemon that never answered still holds the lock: `A Shipit daemon still holds <runtime dir> and does not answer: it is starting or shutting down.` |

With `--force` the daemon shuts down as it does on an interrupt while its
runs are in progress. The output adds `N daemon runs were interrupted; the
next daemon reconciles them when it starts.` and the JSON carries
`interrupted_runs`. The next daemon's
[startup recovery](project-execution.md#startup-recovery) settles those
runs before it serves. The sessions the daemon started for the overview's
dispatches on Shipit's tmux server are not daemon runs and keep running,
with or without `--force`; the next daemon finds them, and closes the
records of those that ended meanwhile (see
[the daemon owns the sessions](overview.md#the-daemon-owns-the-sessions)).

`shipit daemon` without a subcommand runs the daemon in the foreground
until an interrupt or termination signal, as before, and `daemon kill`
stops it the same way.

## Projects and tasks

Scoped commands accept either `--project-id ID` or `--repo DIR`. Without
either, Shipit discovers the project from the current Git worktree. Linked
worktrees resolve to the same project. Project IDs are 64 lowercase hexadecimal
characters. Task IDs are 32 lowercase hexadecimal characters generated by
the daemon. Configurations that select Todoist for the project return
`unsupported_backend` for scoped tracking commands. `project list` reads the
local registry. Project execution control follows the same scope rules and
works with any tracking backend. See [project execution](project-execution.md)
for the `get`, `enable` and `pause` commands.

| Command | Arguments |
| --- | --- |
| `project create` | `--name NAME`, optional `--description TEXT` |
| `project get` | Project scope |
| `project update` | `--revision N`, one or both of `--name NAME` and `--description TEXT` |
| `project list` | Optional `--limit N` and `--cursor CURSOR` |
| `task create` | `--title TITLE`, optional `--original-report TEXT`, `--priority N`, and repeated `--label LABEL` |
| `task get` | `--task-id ID` |
| `task update` | `--task-id ID`, `--revision N`, and at least one editable field |
| `task list` | Optional `--limit N` and `--cursor CURSOR` |

Project scope applies to every row except `project list`. Task creation
copies the original report to the initial description. Task updates accept
`--title`, `--description`, `--pr-url`, `--priority`, and `--label` or
`--clear-labels`. Priorities run from 1 (highest) to 4 (lowest and default).
Repeat `--label` to send the complete replacement label list. Use
`--description=` to clear the description and `--pr-url=` to clear the pull
request link. The original report is immutable.

Updates use the supplied revision from a previous result. Shipit reads
the record, checks that revision, merges only the fields named on the
command line, and submits one compare-and-swap update. If the revision
is already stale or a concurrent edit wins, Shipit returns `conflict`.
Read the current record before submitting another edit.

A daemon run can use `task update` only to add the pull request link of its
own card, with `--pr-url` alone. See
[run-scoped credentials](flows.md#flow-control-unattended-execution-and-recovery).

A list returns one page in ascending ID order. Page size defaults to 50
and accepts 1 through 100. Use the returned `next_cursor` value as
`--cursor` for the next page. An empty value marks the last page.
Use the JSON value to pass arbitrary cursor text unchanged.

## Launch settings

`shipit project launch` reads and changes how the overview starts a
registered project's Claude and Codex sessions: model, reasoning effort,
permission and extra directories, per harness with optional per-phase
overrides. See [launch settings](configuration.md#launch-settings) for the
allowed values and resolution order. The commands read and write
`config.json` directly, without the daemon, and take project scope.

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

`set` changes only the named fields of the harness default, or of the phase
override with `--phase`. Repeated `--add-dir` values replace the profile's
list, deduplicated in order. `unset --field` clears `model`, `effort`,
`permission`, `sandbox`, `approval` or `add-dirs`; without `--field` it
removes the whole profile. A result reports the stored `settings`, the
`resolved` profile of each harness and phase, whether the command
`changed` anything, and the configuration's `revision`, a digest of its
exact content. Passing that `--revision` refuses the change with
`conflict` (exit 6) when the file changed since. A refused value returns
`launch_setting` (exit 4), naming why; a project without a configuration
entry returns `launch_unregistered` (exit 5); and a configuration Shipit
cannot safely write returns `configuration_write` (exit 1).

## Inbox

All inbox commands use `--project-id ID`, `--repo DIR`, or the current
Git worktree for scope. The inbox is available from the local daemon
for any registered project, including projects configured for Todoist.

| Command | Arguments beyond project scope |
| --- | --- |
| `inbox create` | `--kind KIND --message TEXT`, optional `--task-id ID`, `--action-hint TEXT`, provenance and repeated `--artifact ID:VERSION` |
| `inbox get` | `--entry-id ID` |
| `inbox list` | Optional `--unread`, `--unresolved`, `--limit N` and `--cursor CURSOR` |
| `inbox read` | `--entry-id ID --revision N --actor LABEL` |
| `inbox resolve` | `--entry-id ID --revision N --actor LABEL --disposition acknowledged\|dismissed`, optional `--note TEXT` |

Inbox IDs are 32 lowercase hexadecimal characters. Kinds are `decision`,
`shaping_handoff`, `findings`, `interrupted_run`, `integration_failure`,
`missed_tad`, `defect` and `notification`. Supply `--source`, `--author`
and `--reference` for provenance as in task evidence commands.
Each `--artifact` value pins an exact committed version of an artifact
on the entry's `--task-id`. The same artifact can appear at distinct
versions. See [local inbox](inbox.md) for input bounds.

Get and list leave both receipts untouched. Filters combine when both are
enabled. Pages contain up to the requested limit, which defaults to 50
and accepts 1 through 100. Pass the JSON `next_cursor` back unchanged with
the same project and filters. Keep going until the cursor is empty, even
when a filtered page has no entries.

Use the current inbox revision for each action, including replays.
An accepted read records the first reader. A read replay at the current
revision returns that original actor and time. An accepted resolution
records a disposition. Repeat the exact actor, disposition and note at
the current revision to retrieve the same resolution. To find the
current revision after a conflict, use `inbox get`. Read and resolution
remain independent. Recording a disposition leaves the task's workflow
and authorization unchanged. The action hint is display text.

After `uncertain_write` or a result output failure, reconcile a read or
resolution with `inbox get` before submitting another operation. After an
uncertain create, list the project's inbox and compare the message,
provenance and pinned references. Each successful creation gets a new
ID, so a second create can duplicate an entry that already committed.

```sh
shipit --json inbox create --kind decision --message "Review the implementation plan"
shipit --json inbox list --unresolved --unread
shipit --json inbox get --entry-id "$entry"
shipit --json inbox read --entry-id "$entry" --revision 1 --actor "Reviewer"
shipit --json inbox resolve --entry-id "$entry" --revision 2 --actor "Reviewer" --disposition acknowledged
```

## Output and exit codes

Command results go to stdout and errors go to stderr. Human results quote
untrusted text and omit raw errors from the daemon and local dependencies.
Pass `--json` first to get JSON diagnostics even for malformed subsequent
arguments. A successful command returns a single JSON object using the
[daemon result fields](daemon.md). Pages always contain `items` and
`next_cursor`. `version` returns a `version` string and the foreground
daemon returns `{"status":"stopped"}` when it exits cleanly. Help is text in
both modes. A failed command returns a JSON object such as
`{"error":{"code":"not_found","message":"The requested record was not found in this scope."}}`.

| Exit | JSON error code | Meaning |
| --- | --- | --- |
| 0 | | Success |
| 1 | `configuration_error`, `project_discovery`, `unsupported_backend`, `unsafe_path`, `daemon_in_use`, `protocol_error`, `response_too_large`, `corrupt_store`, `output_error`, `internal_error` | Configuration, startup, protocol, output, or storage failure |
| 2 | `invalid_arguments` | Command or option syntax error |
| 3 | `unavailable` | The local daemon is unreachable |
| 4 | `invalid_input`, `request_too_large` | Rejected tracking input |
| 5 | `not_found` | Record absent in the requested scope |
| 6 | `conflict` | Record already exists or an expected revision, subject or parent differs |
| 7 | `uncertain_write`, `daemon_stop_pending`, `daemon_transition` | A write may have committed without a usable reply; or a daemon is starting or shutting down and its outcome is not known yet |
| 130 | `canceled` | Command interrupted without an uncertain write |

An uncertain write is never retried by the CLI. Read the current records
and revisions to reconcile the outcome. A signal after dispatch can produce
`uncertain_write` because cancellation cannot guarantee rollback.

Failure or interruption while writing a completed result returns
`output_error`. A tracking write can already be committed at that point.
Check the current records before retrying. On interruption, Shipit gives
diagnostics and the foreground daemon's stopped result a brief window to
reach the reader before exiting.

```sh
shipit --json project create --name "Application"
shipit --json task create --title "Fix test failure" --original-report "CI fails on Linux" --priority 2 --label ci
shipit --json task list --limit 10
```

## Task comments and artifacts

All evidence commands take the project scope and `--task-id ID`. An evidence
ID resolves only within its task. Commands use the same configuration and
backend rules as task commands.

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

Use `--source human|harness|external|unknown`, `--author TEXT` and
`--reference TEXT` to record provenance when available. The source defaults
to `unknown`. Comments are append-only. Artifacts start at version 1 and
append allocates the next committed version under the same artifact ID.
Comments and latest artifact metadata list by ID. Artifact history lists
oldest first. Each list uses its own continuation cursors.

An upload takes a regular file and rejects a symbolic link in its final path
component. Shipit computes the file's size and SHA-256, then streams the same
opened file. Keep it stable through the upload. Zero-byte files are valid.
The transfer limit is 1 GiB. An `uncertain_write` after upload completion
requires reconciling the task's artifacts or version history before retrying.
The command makes one attempt.

Export retrieves one exact version. With `--output FILE`, it creates a private
staging file, verifies the received bytes, and publishes the destination
without overwriting any existing directory entry. The destination directory
must exist and support
hard links and file and directory sync. Keep the directory in place during the
export. The result includes the artifact metadata and the destination
`path`. Use a valid UTF-8 destination path so the receipt identifies the
published file exactly. Artifact bytes go only to the destination file.

With `--stdout`, export streams raw bytes to stdout even when `--json` is set.
The exit status is the success receipt. Shipit verifies the size, digest, and
transfer completion before returning zero. A verification failure exits
nonzero and reports an error on stderr, in JSON when requested. Discard any
bytes already received on a failed export. Choose exactly one output mode.

A lone `-` is rejected for input and output. Use an explicit path such
as `./-` for a file with that name.

| Exit | JSON error code | Meaning |
| --- | --- | --- |
| 1 | `artifact_input`, `artifact_output`, `artifact_content` | File access, staging, or stored content verification failed |
| 1 | `artifact_export_published` | The destination was published before a subsequent failure. Inspect it before retrying. |
| 4 | `artifact_too_large`, `invalid_transfer` | An upload exceeded the body limit or failed the exact body checks. A stored body may also exceed the export limit. |
| 6 | `artifact_destination_exists` | An entry already occupies the requested destination |

An interrupted or corrupt transfer leaves the requested export destination
unpublished. A crash can leave a private `.shipit-export-*` staging directory.

## Task relationships

Commands take a project scope and `--task-id ID`. For parent changes, that ID
identifies the child. For dependency changes, it identifies the task that
waits on the prerequisite.

| Command | Additional arguments |
| --- | --- |
| `task relationship attach` | `--parent-id ID` |
| `task relationship detach` | `--expected-parent-id ID` |
| `task relationship reparent` | `--expected-parent-id ID --parent-id ID` |
| `task relationship add-dependency` | `--prerequisite-id ID` |
| `task relationship remove-dependency` | `--prerequisite-id ID` |
| `task relationship get` | |

Every referenced task belongs to the project. A parent change checks the
expected parent when the desired link state differs from the current one.
Attach expects an unattached child. An operation whose desired link state
already holds succeeds without changing the graph or writing an audit event.
An accepted write acknowledges the requested action and IDs. After an
uncertain reply, read the graph and verify the requested link before
resubmitting a change. A later edit can change the relationship again.
Get returns the current parent, children, prerequisites and dependents from
one graph read. Use its `graph_revision` to identify the reviewed parent, children and
prerequisites. Changes to those relationships advance a
task-local generation even if a later edit restores the same IDs. No-op
edits and changes to incoming dependents leave the review revision alone.
The task revision remains independent of graph edits.
Completion cycles across parent links and dependencies return `cycle`
with exit code 4.

## Split a task

Use `task split` to create and link a child in one transaction. Supply project
scope and these arguments.

```text
--task-id PARENT --revision N --child-id ID --title TITLE --scope TEXT
--actor LABEL [--plan-artifact-id ID --plan-version N]
```

Choose a fresh 32-character lowercase hexadecimal `--child-id` and retain it
with the request. The child starts queued in the parent's recorded phase. Its
original report is the supplied scope. The `split` record preserves the
original parent, revision, actor, and any supplied plan reference.

Read the result's `task` and `parent_id` for the child and its current parent.
After an uncertain write, read that child ID or repeat the exact request.
Replay returns the existing child and current parent, including subsequent
task edits or a changed relationship. Reusing the ID with a different
request returns `conflict`. A competing graph edit can also return
`conflict`. Read the current parent and graph before retrying.

## Card placement and historical decisions

Use `shipit task move` for manual placement and `shipit task report` for
skill outcomes. Both take the current card revision and an audit actor.
See [reports and moves](flows.md#move-a-card-or-report-a-skill-result).

Use `shipit task decision get --task-id ID --version N` or
`shipit task decision list --task-id ID` to read earlier decisions. Use
`shipit tad list --task-id ID` and `shipit tad history --task-id ID
--schedule-id SCHEDULE --window N` for earlier monitoring evidence.
Use `shipit project probe-history [RUN_ID]` to read an archived deployment
probe. Run it from the registered repository or pass `--repo DIR` or
`--project-id ID`. Omit the run ID to see the current archive head.

### Releasing an interrupted run's claim

`task decision release-claim` records the operator's attestation that the
process of an interrupted card run has stopped. Use the exact `--run-id`
from the interrupted-run inbox entry. The required `--note` records what
the operator checked (up to 2048 bytes). The run's
`interrupted_run` inbox entry must already be resolved, or `--resolve-inbox`
resolves it as acknowledged with the same actor and note in the same
transaction.

Before writing, the daemon checks for processes whose working directory is
inside the run's workspace, using `/proc` on Linux and `lsof` on macOS.
For an autopilot run in main mode, the check covers the borrowed checkout.
The run recorded no process group or start time, so Shipit cannot match a PID to the original launch and never signals any
process. When processes are found, the command records nothing and returns
`claim_process_live` listing each PID and command. Stop them and retry, or
add `--confirm-live` to record the release anyway with the observed
processes. A check that cannot run is recorded as `unavailable` and does not
block the attestation.

One transaction releases the claim, resolves the inbox entry when requested,
and writes an immutable record with the actor, note, time, process check,
live-process confirmation and inbox entry. The card keeps its phase and
status and advances its revision. Move a failed card to queued when it is
ready to retry.

The command preserves the workspace and the human decision version.
Repeating the same `--revision`, actor and note returns the recorded release
without checking again. Any other input for a released run returns `conflict`.

| JSON error code | Meaning |
| --- | --- |
| `claim_run_mismatch` | The supplied run differs from the task's interrupted claim. |
| `claim_inbox_unresolved` | The run's `interrupted_run` entry is unresolved and `--resolve-inbox` was not given. |
| `claim_process_live` | Processes are running in the run's owned workspace and `--confirm-live` was not given. Nothing was written. |

A task without an eligible interrupted run returns a claim error. A stale
revision returns `conflict`. All three specific codes use exit code 6.

The local socket is restricted to the daemon's user. Any process running
as that user can invoke these operations. The actor label is stored for
audit and carries no proof of identity or human involvement. Invoke
decision commands only for explicit human choices through a trusted
path. Task reports, artifact provenance, and agent outcomes do not
authorize decisions.

## Native sessions

Use `shipit session status <task>` to inspect the task's managed runs and last
native handoff. A phase run appears once the daemon records launch intent.
The stable run ID follows it from running to a finished outcome or an
uncertain process state. A verified continuation in an original, ready
isolated workspace appears under Selectable runs. Released workspaces are
display-only (`released_runs` with `--json`). Other daemon runs are also
display-only (`historical_runs`), with `state` in their `candidate_details`
showing `running`, `process_uncertain` or `continuation_unavailable`.
Each list shows up to 32 runs. Upgrade the CLI and daemon together.
Each listed flow skill run shows, when known, its run number in its retry
series, its outcome (reported, failed or timed out), `manual` for a
triggered run and a short reason, for example `run 6/6 · failed` followed by
`exited without a task report`. With `--json` these are the optional
`outcome`, `manual`, `attempt`, `limit` and `reason` members of each run's
`candidate_details`; older daemons omit them. Run `shipit session open <task>` from a
foreground terminal to continue the conversation in the run's owned worktree.
Use `--run-id ID` before the task ID when multiple runs qualify. Both
commands accept `--project-id ID` or `--repo DIR` before the task ID.
The native UI uses the controlling terminal. `--json` returns a structured
status or exit receipt on stdout. Opening needs Codex 0.174.0 or later, or
Claude Code 2.1.337 or later in 2.x, on the daemon's PATH, with the resume
options Shipit uses in its help. Both failures are `native_cli` (exit 1): one
message names these releases, the other says that the daemon found no `codex`
or `claude`. The first also covers a CLI whose `--version` or `--help` fails or
takes more than 3 seconds, which the daemon's reply does not tell apart from an
older one. On macOS a process that already holds about 1,020 open files cannot
read the session's keys, so the opening is refused (`native_terminal`, exit 4)
before the daemon is asked. If an opening loses its reply, check status
before trying again. [Native execution and ownership](harness-execution.md#native-continuation)

## Review an outside pull request

Create a generic card with the PR's HTTPS URL and the phase you choose.

```sh
shipit task create --title "Review change" --phase qa --pr-url https://github.com/OWNER/REPO/pull/123
shipit task update --task-id ID --revision N --pr-url https://github.com/OWNER/REPO/pull/456
```

The URL is card metadata. Skills and watchers can use it to read provider
evidence. The [example flow](../examples/six-phase/README.md) shows how to
review and track a GitHub pull request and its deployment.
