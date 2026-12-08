# Local daemon

To start or query the daemon from the terminal, see the [command-line documentation](cli.md).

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
before opening the listening socket or notifying a service manager.

The Linux systemd unit uses a separate startup notification from the
daemon process. See the [systemd readiness contract](systemd.md#readiness).
The macOS launchd adapter uses a separate version 1
`{"version":1,"method":"service.identity"}` request. A managed daemon returns
`version`, `pid` and `id` after the data store and socket are ready.
This retains the ordinary health contract for all clients. See the [launchd
readiness contract](launchd.md#lifecycle-and-readiness).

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

## Task relationships and workflow

These additional methods use the same version 1 metadata envelope, bounds,
and transport errors. All methods take `project_id`. Every method except
external review creation also takes `task_id`.

| Method | Additional parameters | Result |
| --- | --- | --- |
| `relationship.attach` | `parent_id` | Relationship acknowledgement |
| `relationship.detach` | `expected_parent_id` | Relationship acknowledgement |
| `relationship.reparent` | `expected_parent_id`, `parent_id` | Relationship acknowledgement |
| `relationship.add_dependency` | `prerequisite_id` | Relationship acknowledgement |
| `relationship.remove_dependency` | `prerequisite_id` | Relationship acknowledgement |
| `relationship.get` | | Relationship snapshot |
| `workflow.create_external_review` | `title`, `pr`. Optional `original_report`, `priority`, and `labels` | Task |
| `workflow.step` | `revision`, `step`, and applicable `plan` and `pr` | Task |
| `workflow.observe_pr` | `revision`, `pr` | Task |
| `decision.record` | `revision`, `action`, `actor`, and applicable `plan` and `pr` | Decision receipt |
| `decision.get` | `version` | Decision |
| `decision.list` | Optional `limit` and `cursor` | Decision page |

An acknowledgement echoes the project, task, action (the wire method name)
and applicable relationship IDs. It acknowledges success for both graph
changes and requests whose desired state already holds. A snapshot contains
the project and task, an optional `parent_id`, and the sorted arrays
`child_ids`, `dependency_ids`, and `dependent_ids`. Missing links yield
empty arrays.

A `plan` object carries `artifact_id` and positive `version`. A `pr`
object carries `identity` and `revision` (the PR head). Omit a subject
only when absent. Both fields of a supplied subject are required. The
workflow uses the supplied task revision and applicable subjects. The
server applies the [local workflow rules](workflow.md) and the client
checks the task scope, expected revision and requested outcome. The returned
origin, decision count and active Build authorization must allow the source
state for that exact step or observation. Successful steps and decisions
advance the task revision by one. An unchanged PR
head observation returns the expected revision. A changed head returns the
next revision. External review creation returns revision 1 with the
unverified PR in QA/queued.

A decision receipt has `task` and `decision` fields. A decision includes
the `project_id`, `task_id`, positive sequence `version`,
`reviewed_revision`, `action`, `actor`, any `plan` and `pr`
subjects, and `recorded_at`. Supported actions are `release`,
`repair`, `retry_qa`, `return_to_shaping`, and `stop`.
The client checks the receipt against the exact request and validates that
its two records agree. Each decision must leave enough task revisions for
its action, subjects and sequence version to be possible from creation. A
receipt must also fit its task's origin and reported workflow state. Ordinary
task edits can account for extra revisions. History pages return ascending
consecutive versions. For adjacent rows on the page, the client requires a legal
workflow path between decisions within the available task revisions. The
client also rejects releases below any previously seen version of the
same artifact on the page. It treats continuation cursors as opaque and
checks each page independently. Limits follow the other tracking lists.

| Additional code | Go error | Meaning |
| --- | --- | --- |
| `cycle` | `tracking.ErrCycle` | The graph would contain a completion cycle. |
| `transition` | `tracking.ErrTransition` | The current workflow state forbids the operation. |

Filesystem ownership and permissions establish the same-user boundary.
`RecordHumanDecision` is for explicit human invocation through a trusted
caller. An actor value is an audit label. The socket makes no separate
human identity check. Reported workflow outcomes and PR observations
carry no authority to create a human decision.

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
