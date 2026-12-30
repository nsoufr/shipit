# Local daemon

This page describes the daemon's directories, socket protocol and API, for
people who change Shipit or write a client. To start, inspect or stop the
daemon, see [daemon lifecycle](cli.md#daemon-lifecycle).

The daemon is a process started from a person's shell. It has no launchd or
systemd integration.

## Moving from the user service

v0.5.0 and earlier ran the daemon as the LaunchAgent `com.contribyard.shipit` or
the systemd user unit `shipit.service`. Nothing removes that definition for
you; the README has [the commands](../README.md#moving-from-the-user-service).
Left in place, it fails to start with a newer executable, which rejects its
`daemon --launchd-identity=…` or `daemon --systemd-notify` argument as invalid.

## Directories, lock and socket

`daemon.Run(ctx, Config{DataDir: ..., RuntimeDir: ...})` owns the bbolt store at
`DataDir/shipit.db` and serves clients at `RuntimeDir/shipit.sock`. The caller
supplies both directories.

- The daemon creates missing directories with mode `0700` and never changes the
  permissions of an existing one.
- The runtime directory must belong to the effective user with mode `0700`. The
  data directory must belong to that user, without write access for others.
- Both paths must be clean, absolute and without symlink components. Pass
  canonical paths when the system exposes a directory through a symlink.
- Ancestors must belong to the effective user or root. Ancestors that others can
  write need the sticky bit.
- The socket path is limited to 103 bytes.
- The two directories may be the same or nested, but not at or beneath the
  other's reserved names (`shipit.db`, `shipit.db.lock`, `shipit.sock`,
  `shipit.lock`), compared without case. Startup checks this before it creates
  anything.

The daemon holds an exclusive flock on `RuntimeDir/shipit.lock` and the store's
own ownership lock. The first keeps one endpoint from two daemons with different
data directories, the second one database from two daemons with different runtime
directories. The lock files stay after an exit; the operating system releases
the locks.

The daemon sets socket mode `0600` before serving. Startup rejects entries at the
socket path that are not a safe socket. After an abrupt exit, the lock's owner
reclaims a socket only if it belongs to the effective user, has one link, and
definitively refuses a connection. Graceful shutdown cancels active connections,
closes the listener, and unlinks the socket only if the path still refers to the
inode it bound. The store and the runtime lock are released after serving ends.

Filesystem permissions are the access control: clients running as the daemon's
user are trusted to use the API. The daemon assumes that root and that user keep
the directories, their ancestors and the lock files stable while it runs, and do
not replace the socket during startup or shutdown.

## Health protocol

Startup finishes [execution recovery](project-execution.md#startup-recovery)
before opening the listening socket. A client that started the daemon waits
for the ordinary health reply; there is no separate readiness notification.

`daemon.Client{RuntimeDir: ...}.Health(ctx)` performs a typed compatibility
and readiness check. Each connection carries a single request and response.
Both are UTF-8 JSON objects terminated by a newline, with a maximum size of
4096 bytes per frame including the newline. Field names are case sensitive.
Extra or duplicate fields are invalid. The daemon uses a two-second I/O
deadline per connection and handles up to 16 connections at a time. Canceling
the caller's context interrupts connection I/O.

A version 1 request is `{"version":1,"method":"health"}`. The successful
response is `{"version":1,"status":"ready"}`. A response with an error
contains the daemon's version and an `error` code.

| Code | Meaning |
| --- | --- |
| `invalid_request` | The frame or request shape is invalid. |
| `unsupported_version` | The request names a positive version the daemon does not support. |
| `unknown_method` | The requested method is unavailable in the specified version. |

An interrupted or expired connection can close without a response. The client
reports `ErrUnavailable` for a missing or unreachable daemon, `ErrUnsafePath`
for an unsafe socket or path, and `ErrProtocol` when the peer's reply fails the
version 1 health handshake. A caller cancellation or deadline during a call
returns the corresponding context error.

## Process and stop

Two methods let a client see and stop the daemon that answers on the socket.
They use the version 1 tracking envelope and take no project. A request that
carries a run-scoped flow credential is denied.

### `daemon.process`

`{"version":1,"method":"daemon.process","params":{}}` returns `pid`,
`started_at`, `shipit_version`, `executable`, `working_dir`, `start`
(`automatic` when `shipit` started it detached from a shell, else `foreground`),
`config_dir`, `data_dir`, `runtime_dir`, `log_file` (empty unless automatic),
`active_runs`, `managed_sessions` and `runs`.

- The version, executable, working directory, start kind and log file are what
  the starting command supplied in `Config.Start`.
- `active_runs` counts the daemon runs between the start of their execution and
  its return, held in memory. `managed_sessions` counts those that reached an
  interactive session on Shipit's tmux server.
- `runs` lists at most 32 of them by run ID, each with `project_id`, `task_id`,
  `phase`, `run_id` and `managed_session`.

`Client.Process` rejects a reply for another runtime directory, with inconsistent
counts, a version or phase that is not plain printable text, an invalid path or
task ID, or a log file that does not fit the start kind. A directory name may
hold any character but NUL, so escape these values before printing them, as
`shipit daemon ps` does.

### `daemon.stop`

`{"version":1,"method":"daemon.stop","params":{"force":false}}` asks the daemon
to shut down. With runs in progress and `force` false, it replies
`{"stopping":false,"pid":N,"active_runs":N,"runs":[…]}` and keeps serving.
Otherwise it replies `"stopping":true`, shuts down as on an interrupt, and closes
the requester's connection last, after the runtime lock is unlocked. That
connection can also end earlier, so its end proves nothing: `Client.Stop` then
waits until the socket is gone and the lock is free, or returns
`daemon.ErrStopPending`. No signal is sent and no PID from disk is used.

### The runtime lock

`Client.RuntimeHeld` says whether a daemon owns the runtime directory. A daemon
holds the lock from before it opens the store until after it has removed the
socket and closed the store. With the lock held and no answer, a daemon is
starting or shutting down. Only a free lock means that there is none. The
`shipit` commands rely on this: they report "no daemon", start one, or replace
the executable only when the lock is free.

The question opens the existing lock file read-only, takes the lock shared
without waiting and releases it at once. It creates nothing and refuses a lock
file that is not a private regular file. Because that can meet a daemon's own
attempt, a daemon tries its exclusive lock up to four times, ten milliseconds
apart, before it reports the runtime in use.

### Environment and log

A daemon never has `SHIPIT_FLOW_CREDENTIAL` in its environment, so no session it
starts inherits a run's credential. The automatic start does not pass it on.
`shipit daemon` started with it replaces itself (`exec`) with the same command
without that variable, keeping its PID, descriptors and terminal; if that fails,
no daemon runs. Every other variable is inherited unchanged.

An automatically started daemon writes to `DataDir/daemon.log`. `daemon.OpenLog`
creates it with mode `0600`, append-only, after the same directory checks as
startup. It refuses a symbolic link and a file that is not regular, not owned by
the effective user, linked more than once or accessible to others. The open does
not block, so a FIFO is refused at once.

## Project and task API

An in-process caller uses the context-aware project and task methods on
`daemon.Client`. These methods take the same IDs, drafts, revisions and page
requests as [local tracking](tracking.md). The daemon owns the open store
and invokes the local tracking backend. Results belong to the caller,
including the labels and items slices.

Tracking uses the existing version 1 envelope and adds a `params` object.
For example, this request lists the first 10 projects.

```json
{"version":1,"method":"project.list","params":{"limit":10}}
```

Use the exact method and parameter names below. A frame carries one JSON
object terminated by a newline. Unknown or duplicate members, null
parameters, invalid UTF-8 and malformed JSON are rejected. Omit optional
parameters to use the local defaults. An update replaces all editable
fields using those defaults for omitted optional fields, except `pr_url`: an
omitted link is kept and an empty one clears it.

| Method | Required parameters | Optional parameters | Result |
| --- | --- | --- | --- |
| `project.create` | `project_id`, `name` | `description` | Project |
| `project.get` | `project_id` | | Project |
| `project.update` | `project_id`, `revision`, `name` | `description` | Project |
| `project.list` | | `cursor`, `limit` | Project page |
| `task.create` | `project_id`, `title` | `original_report`, `phase`, `pr_url`, `priority`, `labels` | Task |
| `task.get` | `project_id`, `task_id` | | Task |
| `task.update` | `project_id`, `task_id`, `revision`, `title` | `description`, `pr_url`, `priority`, `labels` | Task |
| `task.list` | `project_id` | `cursor`, `limit` | Task page |

A successful tracking reply contains `version` and a typed `result` object.
Project and task results always include a description string, even when
empty. Task results also include the original report string and a labels
member. The labels value may be null or an array. A page contains the
`items` array and the `next_cursor` string, including on the final page.
Pass nonempty cursors back unchanged.

The client checks returned IDs against the request, including each task's
project on a task page. Creation returns revision 1. An update returns the
revision immediately after the one supplied. The daemon generates the task
ID on create. A project page can include different project IDs.

An error reply contains `version` and the `error` code. Tracking requests
are limited to 1 MiB and tracking responses to 4 MiB, both including the
newline. The inbox list reply limit is 8 MiB. A request larger than 4096
bytes must identify its tracking `method` within the first 4096 bytes. Put `version` and `method` before
`params` to meet that requirement. The health frame limit remains 4096
bytes. Use a smaller `limit` when a page exceeds the response budget. A
single legacy record can itself exceed the budget. The daemon returns an
explicit error when it cannot fit a result and never truncates data.

| Additional code | Go error | Meaning |
| --- | --- | --- |
| `request_too_large` | `daemon.ErrRequestTooLarge` | The tracking request exceeds its frame limit. |
| `response_too_large` | `daemon.ErrResponseTooLarge` | The result exceeds its frame limit. |
| `invalid_input` | `tracking.ErrInvalid` | Local tracking rejected an ID, draft, revision or page request. |
| `not_found` | `tracking.ErrNotFound` | The record is absent in the requested scope. |
| `conflict` | `tracking.ErrConflict` | The project exists or the expected revision is stale. |
| `corrupt_store` | `store.ErrCorrupt` | A persisted tracking record failed validation. |
| `internal_error` | `daemon.ErrServer` | The operation or its response failed unexpectedly. |

For tracking calls, the three health error codes map to
`daemon.ErrInvalidRequest`, `daemon.ErrVersion`, and
`daemon.ErrUnknownMethod`, respectively. The client also reports
`daemon.ErrUnavailable`, `daemon.ErrUnsafePath`, and `daemon.ErrProtocol`
for local transport and protocol failures.

A failed dial or a write that did not send a complete request frame cannot
dispatch a mutation. The daemon checks its own context before dispatch.
When the complete mutation frame may have reached the daemon, a lost or
invalid reply or caller cancellation can leave the outcome unknown.
The client reports `daemon.ErrUncertainWrite` in that case, and also when
a mutation receives `internal_error` or `response_too_large`. The
underlying error remains available through `errors.Is`. The client
attempts each operation once. After dispatch, disconnecting or canceling
the caller does not guarantee rollback. Read the current records and
revision to reconcile an uncertain write before deciding whether to
submit another change.

## Dispatch sessions

The daemon starts, records and ends the background sessions of the overview's
dispatches and conversation resumes, on the tmux server at
`RuntimeDir/tmux.sock`. They are not daemon runs: `daemon ps` does not count
them, shutdown and `daemon kill` leave them running, and startup recovery does
not touch them. A run-scoped flow credential is denied all four methods with
`flow_credential_denied`.

**`dispatch.start`** takes `project_id`, `task_id`, `harness` (`claude` or
`codex`), `kind` (`dispatch` or `resume`), `phase` and `dir`. A dispatch adds
`prompt`, `dispatch_token` and an optional `skill`; a resume adds
`conversation`. The request is limited to 1 MiB and the prompt to 96 KiB, below
the operating system's limit on one argument. The daemon derives the command
line, launch settings and environment itself: a request cannot name an
executable, a variable, or an argument other than the prompt or conversation ID.
The reply is the session's record.

| Code | Meaning |
| --- | --- |
| `not_found` | The task does not exist |
| `conflict` | A resume's phase is not the task's |
| `invalid_input` | The request is otherwise not a valid one |
| `dispatch_directory` | Git does not confirm `dir` as the top level of a working tree of the project |
| `dispatch_launch` | A configured extra directory is missing |
| `dispatch_card_tools` | The launch profile sets `shipit_mcp` and the harness cannot take [the server](mcp.md#refused-launches) |
| `dispatch_card_server` | The launch profile sets `shipit_mcp` and the server [cannot be written on a command line](mcp.md#refused-launches) |
| `dispatch_harness` | The harness is not on the daemon's `PATH` |
| `dispatch_prompt` | The prompt is longer than 96 KiB |
| `dispatch_tmux` | The daemon has no usable tmux 3 or later on its `PATH` |
| `dispatch_host` | tmux did not answer in time, could not be asked or refused |
| `dispatch_busy` | The daemon already works on or keeps waiting 4 starts and ends |
| `run_busy` | A resume's conversation is open in a session that reopened its run |

**`dispatch.open_run`** takes `project_id`, `task_id`, `run_id` and the reviewed task
`revision`, and [reopens the ended run](harness-execution.md#reopening-an-ended-run).
The reply is the session's record, with the run in `run`; asked again while that
session runs, it is the same record. Besides the codes above:

| Code | Meaning |
| --- | --- |
| `conflict` | The task is no longer at the reviewed revision |
| `run_busy` | A run occupies the card, or the conversation is open in another session |
| `run_missing` | The run has not ended for certain, or has no verified conversation |
| `run_workspace` | The run's workspace is not ready, or is not the one Shipit made |
| `run_process` | The harness still runs in the workspace |
| `run_harness` | The harness is not a supported release or lacks the resume form |

**`dispatch.end`** takes `session`, a name on Shipit's tmux server, ends it, and
replies with `session` and, for a dispatch session, its closed `record`.
`not_found` means that tmux said so: the server has no such session, or no
server listens on the socket. An open record is then closed only on the evidence
under [When a record is closed](#when-a-record-is-closed); without it the answer
is `dispatch_host` and the record stays open. A tmux that could not be asked is
`dispatch_host` too.

The open record of a [reopened run](harness-execution.md#reopening-an-ended-run)
holds the card, so a person can end it without that evidence. When tmux said that it
has no such session, or that no server listens, the daemon looks for processes in the
run's checkout and closes the record as `overview` if there are none. If any process
works there, or the look fails, the answer is `run_process` and the record stays open.

**`dispatch.list`** takes `project_id` and `task_id` and replies with `sessions`,
the task's records newest first, at most 100, and `more`.

### Bounds

A start and an end have a 30-second budget on both sides instead of the usual 2
seconds. Within it, each tmux command has its own deadline: 5 seconds to list
sessions or end one, 10 seconds to start one, 2 seconds for `tmux -V`. A tmux
client that does not answer by then is killed.

One turn orders every start, end and look at tmux, so a record is never closed
for a session that is being started. A request that waits for the turn gives up
with `dispatch_host` when its context ends. At most 4 starts and ends hold or
wait for the turn, of the daemon's 16 request slots, so `daemon ps`, `daemon
kill` and every other method are served even when tmux does not answer. Stopping
the daemon cancels the tmux commands in progress, except the start of a session,
which finishes within its 10 seconds.

### A start that fails or is abandoned

Until tmux is asked to create the session, a request that ends leaves nothing.
From then on the daemon finishes on its own context and records the session, even
when the request ended. The client then sees `daemon.ErrUncertainWrite` or its
own deadline.

A start that reports failure leaves no session:

- When tmux failed or did not answer in 10 seconds, the session may exist. The
  daemon removes the launch file, so a session that had not read it exits by
  itself, and looks at tmux at once. It ends a session with the start's name,
  labels and directory and without a record. When tmux cannot be asked, the
  daemon looks again every 2 seconds, until three looks did not show the session.
  tmux saying `duplicate session`, or no tmux to run, created nothing.
- A session that was created and cannot be recorded is ended the same way.

The dispatch token recognises the same dispatch asked again, as after a lost
reply. When an open record or a live unrecorded session has the request's token
and the same project, task, harness, phase, skill and directory, that session is
the reply and no second one starts. A resume has no token and always starts a
session, except that a run has at most one.

### Environment

A session gets the daemon's environment with these changes:

- Every variable whose name starts with `SHIPIT_` is removed, except the
  directory overrides `SHIPIT_CONFIG_DIR`, `SHIPIT_DATA_DIR`,
  `SHIPIT_RUNTIME_DIR`, `SHIPIT_CLAUDE_CONFIG_DIR` and `SHIPIT_CODEX_HOME`. A
  session therefore never has `SHIPIT_FLOW_CREDENTIAL` or a
  `SHIPIT_BUILD_TOKEN_*`.
- The first three are set to the directories this daemon runs with, so a `shipit`
  command inside the session reaches the same daemon.
- `PWD` is the session's directory, and `OLDPWD` is removed.
- The harness command adds its own variables
  (`CLAUDE_CODE_DISABLE_AGENT_VIEW=1` for Claude, and
  `CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1` when it reopens a run).
- With `shipit_mcp` in the launch profile, the command line also registers the
  [card tools](mcp.md#registration) of the session's card in scope `session`.
  The server gets the daemon's configuration and runtime directories as
  arguments and no credential.

The probes that the daemon runs before a start follow the same `SHIPIT_` rule,
and so does every tmux client that Shipit runs, in the daemon and in the overview
(`sessionhost.Environment`). tmux copies the environment of the client that
starts its server into the server, and every pane starts with it. Before it
creates a session, Shipit also removes such variables from a server that is
already running (`set-environment -g -u`). Panes that were already running keep
what they started with.

The harness of a daemon run gets exactly the environment of its launch file, plus
the pane's `TERM`, `TMUX` and `TMUX_PANE`.

### Records

A record is stored under `tracking.dispatch_sessions.<project>` with the key
`<task>/<start in nanoseconds>-<session>`. `tracking.dispatch_sessions_open`
indexes the open records by session name. Each write carries an event in the
audit namespace `tracking.dispatch_sessions`, which wakes the project's change
waits; metrics and the workflow do not read it. Besides what the request named, a
record holds `server_pid`, the process ID of the tmux server the session was
started on.

The record of a reopened run also has `run`, and is written before its session
starts, without `server_pid` until tmux shows the session.
`tracking.dispatch_sessions_run` points from a card to the last such record. The card
and the run's workspace are held while that record is open.

### When a record is closed

At startup, every 2 seconds and before it starts a session, the daemon reads the
open records. Only when there are any, or a failed start is still looked for, it
asks tmux for its sessions. A record is closed on one of two pieces of evidence:

1. The tmux server the session was started on answered, and the session is not
   in its list. The server is the same when its process ID is the record's
   `server_pid`.
2. The process `server_pid` no longer runs: `kill(pid, 0)` fails with `ESRCH`, or
   the system shows it as exited but not collected. This is the usual end, because a
   tmux server exits with its last session.

   The process ID can also belong to another process by now, as after a restart of the
   computer. The daemon tells them apart by the command line, from `/proc` on Linux and
   `/bin/ps` on macOS. Shipit's server keeps the arguments it was started with, which
   name its socket, `tmux.sock`. A command line without it, and without the title that
   tmux gives a server, is another process, and the server is gone. Start times are not
   used: the clock can change, and the record of a reopened run is older than its
   server.

The record is `exited` when this daemon process had seen the session running, and
`unobserved` otherwise.

Nothing else is evidence. That covers tmux missing from the daemon's `PATH`, a
tmux that fails or does not answer in 5 seconds, a socket that refuses the
daemon, a list from another server process, a missing socket, which a live
server also has after something removed its socket file, and a command line that
cannot be read. A record without `server_pid`, from an earlier build,
takes any server's list as its own.

More things close a record:

- `dispatch.end` closes it as `overview` after tmux ended the session. If tmux
  did not answer in time and ends it later, the record is closed as `exited`.
- `dispatch.end` also closes the record of a reopened run whose session tmux does not
  find, when no process works in the run's checkout.
- Recording a session whose name has an open record closes that record as
  `unobserved`, because tmux gave the name to a new session.
- The record of a reopened run without `server_pid` is closed when tmux refused the
  start, or after three answers from tmux that do not list its session.

A record that stays open without its session blocks something only when it is of a
reopened run: autopilot admits no run of the card, the run does not open again and its
workspace is not removed. This lasts as long as a process at `server_pid` can be a
tmux server of Shipit, or cannot be read. `task.runs` then returns the record in
`lost_session`, and the overview
[offers to end it](overview.md#reopen-an-autopilot-run).

`sessionhost.Tmux`'s `List`, which the overview uses, shows no sessions when the
socket is missing or cannot be connected to. The daemon uses `Sessions` and
`Kill`, which keep these answers apart.

## Project change waits

`project.changes.wait` lets a client such as the overview learn that a project
changed without polling. It takes `project_id` and an optional `after`
watermark, and replies `{"watermark":N,"changed":B}`. The watermark is the latest
committed event ID, ignoring derived metric checkpoints; metrics report it as
`source_watermark`.

- Without `after`, the daemon replies at once with the current watermark and
  `changed` false. Use it as the first `after`.
- With `after`, it replies as soon as a later event may concern the project, with
  `changed` true, or after 25 seconds with `changed` false. An `after` beyond the
  log, as after a restore, or a backlog of more than 4,096 events replies
  `changed` true at once.
- An event concerns a project when its `project_id` (or the `Project` of a
  Todoist sync event) names it. An event that names no project concerns all of
  them, so a wait can report a change that is not there but never misses one.

The wait only reads, and commits wake it. A connection holds one wait. The
daemon holds at most 8 waits at once and answers another with `wait_limit`. A
held wait gives its request slot back, so it never delays other calls. Closing
the connection or stopping the daemon ends it. The client allows 27 seconds for
the reply. A daemon without this method answers `unknown_method`
(`daemon.ErrUnknownMethod`), and callers keep polling.

## Other methods

`daemon.Client` and the CLI also use these methods. Their behavior is described
with the feature:

| Methods | See |
| --- | --- |
| `flow.show`, `flow.accept`, `flow.run`, `flow.trigger`, `flow.autopilot.toggle`, `flow.script.restart`, `flow.watchers.run`, `flow.release_claim` | [Project flows](flows.md) |
| `project.onboard`, `project.repository.get` | [Repository onboarding](cli.md#repository-onboarding) |
| `project.execution.get`, `project.execution.enable`, `project.execution.pause` | [Execution control](project-execution.md#typed-daemon-api) |
| `task.runs`, `dispatch.open_run` | [Reopening an ended run](harness-execution.md#reopening-an-ended-run) |
| `overview.snapshot`, `task.pin.set` | [Overview](overview.md) |
| `metrics.query`, `usage.runs` | [Metrics](metrics.md), [harness usage](harness-usage.md) |
| `todoist.*` | [Todoist tracking](todoist-tracking.md) |

Each card of `overview.snapshot` carries `updated_at`, the task's last update,
read with the card; a daemon from before Task 83 omits it, and the overview keeps
task ID order. The snapshot carries `open_inbox`, the project's number of
unresolved inbox entries, counted in the same transaction and under the same
2,000-record bound as `phase_counts`; it is omitted when the bound is hit or the
read fails, and by older daemons, and the overview then treats it as unknown.

## Task evidence

Evidence methods use the tracking JSON envelope and frame limits. List items and
cursor strings are required, and cursors are opaque to the client.

| Method | Parameters in addition to `project_id` and `task_id` |
| --- | --- |
| `comment.add` | `body`, optional `provenance` |
| `comment.get` | `comment_id` |
| `comment.list` | Optional `limit` and `cursor` |
| `artifact.create` | `title`, `size`, `sha256`, optional `provenance` |
| `artifact.append` | `artifact_id`, `title`, `size`, `sha256`, optional `provenance` |
| `artifact.get_version` | `artifact_id`, `version` |
| `artifact.list` | Optional `limit` and `cursor` |
| `artifact.list_versions` | `artifact_id`, optional `limit` and `cursor` |
| `artifact.export` | `artifact_id`, `version` |

`provenance` is an object with `source`, `author` and `reference` fields.
Omitted or empty sources default to `unknown`. A comment result contains
`id`, `project_id`, `task_id`, `body`, `provenance` and `recorded_at`.
Artifact metadata contains `id`, `project_id`, `task_id`, `version`,
`title`, `provenance`, `recorded_at`, `size` and `sha256`. Each page
contains records in ascending ID or version order as specified by the method.
Artifact history versions are consecutive and recorded times are
nondecreasing. Blob locations are private to the daemon.

An upload declares a byte count from 0 through 1 GiB and a 64-character
lowercase hexadecimal SHA-256. After the local operation accepts the scope and
begins its content read, the daemon replies with
`{"version":1,"status":"upload_ready"}` followed by LF. A client sends
exactly the declared bytes, then the ASCII line
`shipit-artifact-complete` followed by LF, and closes its write half.
The daemon requires the declared byte count, matching digest, exact completion
line and EOF before allowing the existing file and bbolt publication to
complete. Its final reply carries the committed version or a tracking error.
An incomplete upload never publishes a reference. If a socket write fails
before sending the completion line, the client checks for a pending
rejection within the socket progress deadline. A lost or invalid final
reply after completion can leave the write uncertain. The client makes no
automatic retry.

An export replies with an ordinary result frame carrying the requested
version metadata or an error frame. A successful header is followed by
exactly `size` bytes, the same completion line and EOF. The daemon verifies
the file before its response and checks the streamed bytes again before
sending completion. The typed client binds metadata to the requested task,
artifact and exact version. It checks the response length, digest and
completion. A caller must stage any bytes until success is returned. Both
sides retain prefetched bytes across the JSON and binary boundary.

A transfer uses a two-minute overall budget and a two-second socket
progress deadline during streaming. The wait for the first byte of an export
result uses the overall budget so the daemon can verify a large local file.
Blocking I/O in a typed caller's supplied reader or writer follows that
reader or writer's own cancellation behavior. An upload reader can return
transient empty reads. The client stops after repeated empty reads without
progress. The fixed body ceiling is separate from the 1 MiB request and
4 MiB response metadata ceilings.

The evidence transport also returns `invalid_transfer` for upload byte,
digest or completion mismatches, `artifact_too_large` for bodies above
the size ceiling, and `artifact_content` when the referenced private
file cannot be stored or verified.

## Task relationships, card positions, and historical decisions

These methods use the version 1 metadata envelope and take `project_id`.
Task-scoped methods also take `task_id`. A split identifies its parent with
`parent_id`.

| Method | Additional parameters | Result |
| --- | --- | --- |
| `relationship.attach` | `parent_id` | Relationship acknowledgement |
| `relationship.detach` | `expected_parent_id` | Relationship acknowledgement |
| `relationship.reparent` | `expected_parent_id`, `parent_id` | Relationship acknowledgement |
| `relationship.add_dependency` | `prerequisite_id` | Relationship acknowledgement |
| `relationship.remove_dependency` | `prerequisite_id` | Relationship acknowledgement |
| `relationship.get` | | Relationship snapshot |
| `task.split` | `parent_id`, `parent_revision`, `child_id`, `title`, `scope`, `actor`, optional `shared_plan` | Child and current parent |
| `task.move` | `revision`, `actor`, `phase`, `status`, optional `summary` | Card and audit receipt |
| `task.report` | `revision`, `actor`, `status`, `summary`, optional `phase`, `destination_status`, and `run_id` | Card and audit receipt |
| `decision.get` | `version` | Historical decision |
| `decision.list` | Optional `limit` and `cursor` | Historical decision page |

A relationship acknowledgement echoes the project, task, method and
applicable IDs. It also succeeds when the requested relationship already
holds. A relationship snapshot includes the optional `parent_id` and the
sorted arrays `child_ids`, `dependency_ids` and `dependent_ids`. A
graph cycle returns `cycle`.

Moves and reports commit timing, the actor label, run identity when
supplied, and previous and new positions atomically with the card.
The daemon checks the requested destination against the effective flow.
Filesystem ownership and socket permissions establish the same-user
boundary. An actor is an audit label.

Historical decisions retain their version, reviewed task revision,
actor, plan, PR and record time. Pages return consecutive versions in
ascending order. The client checks record scope, version order, and reviewed
revision order.

## Inbox API

The typed `daemon.Client` exposes `CreateInboxEntry`, `GetInboxEntry`,
`ListInboxEntries`, `AcknowledgeInboxEntry`, and `ResolveInboxEntry`. The
same private socket and daemon-owned local store serve every project,
including projects configured with another tracking backend.

| Method | Required parameters beyond `project_id` | Optional parameters |
| --- | --- | --- |
| `inbox.create` | `kind`, `message` | `provenance`, `task_id`, `action_hint`, `artifacts` |
| `inbox.get` | `entry_id` | |
| `inbox.list` | | `unread`, `unresolved`, `limit`, `cursor` |
| `inbox.read` | `entry_id`, `revision`, `actor` | |
| `inbox.resolve` | `entry_id`, `revision`, `actor`, `disposition` | `note` |

An artifact reference contains `id` and a positive `version`. Each
reference identifies a version of an artifact belonging to `task_id`.
An entry result includes its `id`, `project_id`, immutable draft,
`revision`, `created_at`, and `updated_at`. After an action has been
recorded, its `read` or `resolution` receipt contains `actor`, `at`, and
`revision`. A resolution also carries `disposition` and the supplied
`note` when nonempty. Omit absent optional members. Inbox requests and
results reject explicit nulls, including in nested members.

Lists return an `items` array and a `next_cursor` string. The cursor
binds the project and both filter flags. A filtered page can be short
or empty and still return a cursor. All inbox frames use the usual
tracking limits except `inbox.list`, which allows an 8 MiB reply
including the newline. One row can hold 13,056 bytes of bounded text.
With six-byte JSON escaping, both receipts, sixteen references with
20-digit versions, and all fixed fields, a row can occupy 80,097 bytes.
A full page with its cursor and envelope fits in 8,009,975 bytes.

The client checks the entry scope and identity, the request's exact
draft context on create, and receipt history on edits. Create starts
at revision 1. An edit advances by one with the requested receipt, or
can return the same revision on a documented no-op. A read replay
retains the first reader even when the replay supplies a different
actor. A resolution replay must echo the requested disposition, actor
and note. All edits require the current expected revision. An invalid
or lost result after dispatch can yield `daemon.ErrUncertainWrite`.
The client makes one attempt. See [local inbox semantics](inbox.md)
for history and [CLI recovery](cli.md#inbox) for reconciliation.

## Daily reports

These daemon methods use the project IDs and local calendar policy described in
[Daily reports](daily-reports.md).

| Method | Required parameters | Optional parameters | Result |
| --- | --- | --- | --- |
| `report.daily` | `project_id` | `date`, `timezone` | Daily report |
| `report.daily.schedule.get` | `project_id` | | Schedule state |
| `report.daily.schedule.change` | `project_id`, `action` | `local_time` and `timezone` for `set` | Schedule state |
| `report.daily.published` | `project_id`, `entry_id` | | Original published report |

The schedule actions are `set`, `enable`, and `disable`. Both time and timezone
are required for `set`. An unconfigured schedule has version zero. The
published view takes the ID of the linked inbox notification.
