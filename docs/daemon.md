# Local daemon

To start, inspect or stop the daemon from the terminal, see
[daemon lifecycle](cli.md#daemon-lifecycle). The daemon is a process started
from the person's shell. Shipit has no launchd or systemd integration.

## Moving from the user service

Earlier versions ran the daemon as the LaunchAgent
`com.contribyard.shipit` or the systemd user unit `shipit.service`. Shipit
no longer installs, starts, stops or reads either, and `shipit service` is
gone. Nothing removes an old definition for you. One that points at the new
executable fails to start: its `daemon --launchd-identity=…` or
`daemon --systemd-notify` argument is rejected as invalid, and a manager
that restarts it keeps failing. Remove it by hand once.

```sh
# macOS, in the logged-in user's session
launchctl bootout "gui/$(id -u)/com.contribyard.shipit"
rm ~/Library/LaunchAgents/com.contribyard.shipit.plist

# Linux
systemctl --user disable --now shipit.service
rm ~/.config/systemd/user/shipit.service
systemctl --user daemon-reload
```

Do this before upgrading from an executable that has no
`shipit daemon kill`: the installer cannot stop that daemon and refuses
while it answers. Afterwards run `shipit` in a terminal. The data,
configuration and runtime directories are unchanged.

## Directories, lock and socket

`daemon.Run(ctx, Config{DataDir: ..., RuntimeDir: ...})` owns the existing
bbolt store at `DataDir/shipit.db`. Callers supply both directories explicitly.
Use the resolved Shipit data directory for persistent state and a short
user-scoped runtime directory for local connections. The daemon creates missing
directories with mode `0700` and refuses to change permissions on an existing
directory. The runtime directory must be owned by the effective user with mode
`0700`. The data directory must be owned by that user with no group or other
write access. The store independently checks its database and lock files.

Both paths must be clean, absolute filesystem paths without symlink components.
Pass canonical paths when the system exposes a directory through a symlink.
Ancestors must be owned by the effective user or root. Shared writable ancestors
must have the sticky bit, which protects entries owned by the effective user.
The complete socket path is limited to 103 bytes for macOS and Linux.

The data and runtime directories may share a path or be nested. Startup rejects
a directory at or beneath any of the other directory's reserved filenames
(`shipit.db`, `shipit.db.lock`, `shipit.sock`, and `shipit.lock`)
before creating any filesystem entries. This comparison ignores case so the
same configuration rules apply on case-sensitive and case-insensitive volumes.

The daemon holds an exclusive flock on the private `RuntimeDir/shipit.lock`
file and holds the store's existing ownership lock. The runtime lock protects
one endpoint from daemons configured with different data directories. Store
ownership protects one database from daemons configured with different runtime
directories. The lock files persist across exits and the operating system
releases the locks when the process exits.

`RuntimeDir/shipit.sock` is reserved for Shipit. The daemon and client use only
Unix stream sockets. The private runtime directory protects the socket during
creation, and the daemon sets socket mode `0600` before serving. Startup
rejects non-socket and unsafe filesystem entries. To recover from an abrupt
exit, the runtime owner can reclaim a socket at the reserved path only when it
is owned by the effective user, has one link, and a Unix stream connection is
definitively refused. A successful or inconclusive probe leaves the socket
alone. Graceful shutdown cancels active connections, closes the listener, and
unlinks the socket only if the path still refers to the inode it bound. The
store and runtime lock are released after serving ends.

Filesystem permissions are the access control. Clients running as the daemon
user are trusted to use the API. The daemon assumes that root and the same user
keep the selected directories, their ancestors, and lock entries stable during
use. They should reserve the socket path and avoid racing socket replacement
against startup or shutdown. If a replacement already exists when cleanup
checks the path, cleanup leaves it in place.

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
carries a run-scoped flow credential is denied, as for every method an agent
run is not explicitly allowed.

`{"version":1,"method":"daemon.process","params":{}}` returns the daemon's
own account of itself: `pid`, `started_at`, `shipit_version`, `executable`,
`working_dir`, `start` (`automatic` for a daemon that bare `shipit` started
detached from a shell, else `foreground`), `config_dir`, `data_dir`,
`runtime_dir`, `log_file` (empty unless automatic), `active_runs`,
`managed_sessions` and `runs`. The version, executable, working directory,
start kind and log file are what the starting command supplied in
`Config.Start`; the daemon only reports them. `active_runs` counts the daemon
runs between the start of their execution and its return, held in memory.
`managed_sessions` counts those that reached an interactive session on
Shipit's tmux server. `runs` lists at most 32 of them, sorted by run ID,
each with `project_id`, `task_id`, `phase`, `run_id` and `managed_session`.
`Client.Process` checks the reply's shape and rejects one for another
runtime directory, with inconsistent counts, with a version or phase that
is not plain printable text, with a relative path, a path holding NUL or no
data directory, with a task ID that is not one, or whose log file is not
`data_dir/daemon.log` for an automatic start and empty for a foreground
one. A directory name may hold any other character, so a reader that
prints these values must escape them, as `shipit daemon ps` does.

`{"version":1,"method":"daemon.stop","params":{"force":false}}` asks the
daemon to shut down. With runs in progress and `force` false it replies
`{"stopping":false,"pid":N,"active_runs":N,"runs":[…]}` and keeps serving.
Otherwise it replies `"stopping":true`, begins the same graceful shutdown as
an interrupt and keeps the requester's connection open. It closes that
connection after serving ended, the socket was unlinked, the store was
closed and the runtime lock was explicitly unlocked. A concurrent interrupt
or a second stop can end that connection earlier, so its end alone proves
nothing: `Client.Stop` reads until the close and then waits until the
socket path is gone and the runtime lock is free, within the caller's wait;
otherwise it returns `daemon.ErrStopPending`. No signal is sent and no
PID from disk is used, so a stop can only reach the process that answered
on this runtime directory's socket.

A daemon from before these methods answers `unknown_method`.

`Client.RuntimeHeld` says whether a daemon owns the runtime directory. The
daemon holds the exclusive runtime lock from before it opens the store
until after it has removed the socket and closed the store, so a refused or
absent socket alone does not mean that no daemon is there: with the lock
held, one is starting or shutting down. Only a free lock means none. The
question opens the existing lock file read-only, takes the lock shared
without waiting and releases it at once; it creates nothing and refuses a
lock file that is not a private regular file. Because that momentary
shared lock could meet a daemon's own attempt, a daemon asks for its
exclusive lock up to four times, ten milliseconds apart, before it reports
the runtime in use. The `shipit` commands rest on this: "no daemon" is
reported, a daemon is started and an executable is replaced only when the
lock is free.

A daemon never has `SHIPIT_FLOW_CREDENTIAL` in its environment, so no
session it starts later inherits a run's credential. The automatic start
does not pass that variable on. `shipit daemon` started with it replaces
itself (`exec`) with the same command and arguments and an environment that
lacks only that variable, keeping its PID, descriptors and terminal; if
that fails, no daemon runs. Every other variable is inherited unchanged.

An automatically started daemon writes its output to `DataDir/daemon.log`.
`daemon.OpenLog` creates it with mode `0600`, append-only and without
following a symbolic link, after the same directory checks as startup, and
refuses a file that is not regular, not owned by the effective user, linked
more than once or accessible to group or other. The open does not block: a
FIFO at that path is refused whether or not it has a reader.

## Project and task API## Project and task API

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
fields using those defaults for omitted optional fields.

| Method | Required parameters | Optional parameters | Result |
| --- | --- | --- | --- |
| `project.create` | `project_id`, `name` | `description` | Project |
| `project.get` | `project_id` | | Project |
| `project.update` | `project_id`, `revision`, `name` | `description` | Project |
| `project.list` | | `cursor`, `limit` | Project page |
| `task.create` | `project_id`, `title` | `original_report`, `priority`, `labels` | Task |
| `task.get` | `project_id`, `task_id` | | Task |
| `task.update` | `project_id`, `task_id`, `revision`, `title` | `description`, `priority`, `labels` | Task |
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
newline. The inbox list reply limit is 8 MiB. A request larger than 4096 bytes must identify its tracking
`method` within the first 4096 bytes. Put `version` and `method` before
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

The daemon starts, records and ends the background sessions of the
overview's dispatches and conversation resumes, on the tmux server at
`RuntimeDir/tmux.sock`. They are not daemon runs: `daemon ps` does not
count them, shutdown and `daemon kill` leave them running, and startup
recovery does not touch them. Three methods serve them. A run-scoped flow
credential is denied all three with `flow_credential_denied`.

- `dispatch.start` takes `project_id`, `task_id`, `harness` (`claude` or
  `codex`), `kind` (`dispatch` or `resume`), `phase`, `dir` and, for a
  dispatch, `prompt`, `dispatch_token` and an optional `skill`; for a
  resume, `conversation`. The whole prompt travels in the request: the
  method accepts a request of up to 1 MiB like the other long-input
  methods, and the prompt itself is bounded to 96 KiB, with or without a
  skill, below the operating system's limit on one argument. Every other
  method keeps its frame bound. The reply is the session's record. The
  daemon answers `not_found` for a missing task, `conflict` when a
  resume's phase is not the task's, `dispatch_directory` when Git does not
  confirm `dir` as the top level of a working tree of the project,
  `dispatch_launch` when a configured extra directory is missing,
  `dispatch_harness` when the harness is not on the daemon's `PATH`,
  `dispatch_prompt` when the prompt is longer than 96 KiB (a request that
  is otherwise not one is `invalid_input`), `dispatch_tmux` when the
  daemon has no tmux 3 or later on its `PATH` or cannot use it, and
  `dispatch_host` when tmux did not answer in time, could not be asked or
  refused. It derives the command line, the launch settings and the
  environment itself; the request cannot name an executable, an argument
  other than the prompt or the conversation ID, or a variable.
- `dispatch.end` takes `session`, a name on Shipit's tmux server, ends it
  and replies with `session` and, for a dispatch session, its closed
  `record`. `not_found` means that tmux said so: the server has no such
  session, or no server listens on the socket. The session's record, if
  open, is then closed on the evidence described under
  [When a record is closed](#when-a-record-is-closed), and when that
  evidence is missing the answer is `dispatch_host` and the record stays
  open. A tmux that could not be asked (not on `PATH`, a socket that
  refuses the daemon, no answer in time) is `dispatch_host` and concludes
  nothing.
- `dispatch.list` takes `project_id` and `task_id` and replies with
  `sessions`, the task's records newest first, at most 100, and `more`.

### Bounds

A start and an end have a 30-second budget on both sides in place of the
usual 2 seconds, since the daemon asks Git, probes the harness and runs
tmux. Within it every tmux command the daemon runs has its own deadline: 5
seconds for the list of sessions and for the end of one, 10 seconds for
the start of one, and 2 seconds for `tmux -V`. A tmux client that does not
answer by then is killed, and what it left running with its output open
is not waited for.

One turn orders every start, end and look at tmux, so a record is never
closed for a session that is being started. Whoever holds the turn asks
tmux only within those deadlines, and whoever waits for it gives up when
its request's context ends, answering `dispatch_host`. The daemon works on
or keeps waiting at most 4 starts and ends at once and answers another
with `dispatch_busy` at once, so a tmux server that does not answer holds
at most 4 of the daemon's 16 request slots, each for at most the budget.
Every other method, `daemon ps` and `daemon kill` are served meanwhile;
stopping the daemon cancels the tmux commands in progress, except the
start of a session, which finishes within its 10 seconds.

### A start that fails or is abandoned

Until tmux is asked to create the session, a start follows its request: a
request that ends leaves nothing. From then on it does not. The tmux
command runs on a context of the daemon's own, and the session it created
is recorded even when the request ended meanwhile; the client then sees
`daemon.ErrUncertainWrite` or its own deadline, and the session is in the
records.

A start that reports failure leaves no session:

- When tmux was asked for the session and its client failed or did not
  answer in 10 seconds, the session may exist. The launch file is removed,
  so a session that had not read it yet exits by itself, and the daemon
  looks at tmux at once: a session under the name the start chose, with
  the start's labels and directory and without a record, is ended. When
  tmux cannot be asked then, the watch below looks again every 2 seconds
  until tmux answers, and stops after three looks that did not show the
  session. tmux saying `duplicate session`, or no tmux to run, created
  nothing.
- A session that was created and cannot be recorded is ended the same
  way, at once or by the watch.

The dispatch token recognises the same dispatch asked again, as after a
lost reply. Before it starts a session for a dispatch, the daemon looks
for one with the request's token and the same project, task, harness,
phase, skill and directory: an open record of it is the reply, and a live
session with those labels and no record, which an earlier start created
and could neither record nor end, is recorded and is the reply. No second
session is started. A request that differs in any of those is another
dispatch, and a resume, which has no token, always starts a session.

### Environment

The session's environment is the daemon's own with four changes. Every
variable whose name starts with `SHIPIT_` is removed, as for a phase
script, except the five directory overrides `SHIPIT_CONFIG_DIR`,
`SHIPIT_DATA_DIR`, `SHIPIT_RUNTIME_DIR`, `SHIPIT_CLAUDE_CONFIG_DIR` and
`SHIPIT_CODEX_HOME`. The first three are then set to the configuration,
data and runtime directories this daemon runs with, wherever it got them:
its `--config-dir`, `--data-dir` and `--runtime-dir` options, its
environment or the defaults. A `shipit` command run inside the session
therefore reaches this daemon and its stores, as a daemon run's harness
does. So a session never has a run-scoped
`SHIPIT_FLOW_CREDENTIAL`, a released-build token `SHIPIT_BUILD_TOKEN_*` or
any other variable the daemon reads for itself. `PWD` and `OLDPWD` are
replaced by `PWD` set to the session's directory. The harness command adds
what it adds today (`CLAUDE_CODE_DISABLE_AGENT_VIEW=1` for Claude). The
probes the daemon runs before a start, such as Codex's `-c … features
list`, get the same rule: no `SHIPIT_` variable but the overrides.

The same rule, `sessionhost.Environment`, applies to every tmux client
Shipit runs, in the daemon and in the overview. tmux copies the
environment of the client that starts its server into the server's global
environment, which every pane and the `shipit session-exec` launcher start
with, so no `SHIPIT_*` variable but the five overrides reaches the server.
Before it creates a session Shipit also removes such variables from the
global environment of a server that is already running (`set-environment
-g -u`), because a server started by an earlier version, or from a shell
that exported a build token, lives as long as its sessions. Panes that
were already running keep what they started with. The harness of a daemon
run still gets exactly the environment of its launch file and the pane's
`TERM`, `TMUX` and `TMUX_PANE`. The daemon's working
directory is not the session's.

### Records

A record is stored under `tracking.dispatch_sessions.<project>` with the
key `<task>/<start in nanoseconds>-<session>`, and an index of the open
records by session name under `tracking.dispatch_sessions_open`; each
write carries an event in the audit namespace `tracking.dispatch_sessions`,
which wakes the project's change waits and which metrics and the workflow
do not read. Besides what the request named, a record holds `server_pid`,
the process ID of the tmux server the session was started on, which tmux
reports when it creates the session (`new-session -P -F '#{pid}'`).

### When a record is closed

Every 2 seconds, once at startup and before it starts a session, the
daemon reads the open records and, only when there are any or a failed
start is still looked for, asks tmux for the sessions of the server at the
socket, each with that server's process ID. A record is closed, as
`exited` when this daemon process had seen the session running and as
`unobserved` otherwise, on one of two pieces of evidence and nothing else:

1. The tmux server the session was started on answered with its sessions
   and the session is not among them. The answer is that server's when
   the process ID tmux reports is the record's `server_pid`.
2. The process `server_pid` runs no more: the system has no such process
   (`kill(pid, 0)` fails with `ESRCH`), or only the entry of one that
   exited and was not collected yet (state `Z` in Linux's `/proc`). The
   server then ran no session any more, whatever tmux says or fails to
   say. This is how the usual end is seen: a tmux server exits with its
   last session and removes its socket.

It concludes nothing when tmux cannot be asked. That covers tmux missing
from the daemon's `PATH`, a tmux that fails or does not answer in 5
seconds, a socket that refuses the daemon, and also the two answers that
mean "no server here": a socket path that does not exist and `no server
running on …`. A missing socket is what a server that ended leaves, and
also what a live server has after its socket file was removed, for example
by a cleaner of temporary files, so by itself it is not evidence; the
server's process is. A listing by another server process, one that was
started at the same socket later, says nothing about the sessions of the
first either. A reused process ID can only keep a record open, never close
one: a record whose server ended while the machine restarted stays open
until the process that now has the ID exits.

A record without `server_pid`, which only a daemon built before the field
existed wrote, takes any server's listing as its own and has no process to
look for: it stays open until a server at the socket lists its sessions
without it, or its name is given to a new session.

The overview's listing is not changed by any of this. `sessionhost.Tmux`'s
`List` still shows no sessions when the socket is missing or cannot be
connected to; the daemon uses `Sessions` and `Kill`, which keep the three
answers apart.

Two more things close a record. `dispatch.end` closes it as `overview`
after tmux ended the session. An end that tmux did not answer in time may
still be carried out by the server later; the watch then closes the record
as `exited`. And recording a session whose name has a record still open
closes that record as `unobserved`: the server at the socket gave the
name to a new session, since tmux names one live session at a time, the
new one with the highest live number plus one.

## Project change waits

`project.changes.wait` lets a client such as the overview learn that a
project changed without polling. Its parameters are `project_id` and an
optional `after` watermark. The reply is `{"watermark":N,"changed":B}`, where
`watermark` is the committed event head that metrics report as
`source_watermark`: the latest event ID, ignoring derived metric checkpoints.

- Without `after`, the daemon replies at once with the current watermark and
  `changed` false. Use that reply as the first `after`.
- With `after`, the daemon replies as soon as a committed event after it may
  concern the project, with `changed` true. Otherwise it replies after 25
  seconds with `changed` false and the current watermark. An `after` beyond
  the log, for example after the store was restored, and a backlog of more
  than 4,096 events reply `changed` true at once.
- An event concerns a project when its `project_id` (or the `Project` of a
  Todoist sync event) names it. An event that names no project concerns
  every project, so a wait can report a change that leaves the project as it
  was, but never misses one.

The wait only reads. Commits wake it; it reads only the events committed
since its last check, never the database on a timer. A connection carries
one request, so it holds one wait. The daemon holds at most 8 waits at once
and answers another with `wait_limit`. A held wait gives its request slot
back, so waits never delay other calls. Closing the connection or stopping
the daemon ends the wait. The client allows 27 seconds for the reply.

There is no separate capability handshake. A daemon from before this method
answers `unknown_method`, which the client reports as
`daemon.ErrUnknownMethod`; callers then keep polling.

## Task evidence

The version 1 transport also supports these one-request calls. The evidence
methods use the tracking JSON envelope and metadata frame limits. List
items and cursor strings are required and cursors are opaque to the client.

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
| `project.probe.show` | Optional `id` | Archived deployment probe |
| `tad.inspect` | Optional `schedule_id` | Historical monitoring evidence |
| `tad.history` | `schedule_id`, `window`, optional `limit` and `cursor` | Historical window decision page |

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
