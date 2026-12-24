# Todoist tracking

Shipit can project a project's cards to Todoist and import changes made there. Local
tracking is the default. It stays authoritative for revisions, original reports, card
positions, history, inbox and metrics. Skills keep working through the CLI.

Naming Todoist in the configuration does not start synchronization. A verified project
binding does.

## Activate a project

First [initialize the repository](cli.md#repository-onboarding), with local tracking, and
start the daemon by running `shipit` in a terminal.

### Connect your account

```sh
shipit todoist login
shipit todoist status
```

Login opens the consent page and prints its URL to stderr. Choose Full access, which
synchronization needs; `status` shows a Read-only grant. The URL is valid only for the
current login. Cancel the command to abandon it.

If your browser runs on another machine, run `ssh -L 48732:127.0.0.1:48732 HOST` on that
machine, then `shipit todoist login --no-browser` on the host, against the same daemon.
Leave it running while you open the printed URL. During the authorization the daemon
listens on IPv4 loopback, port 48732.

- Shipit registers its own public OAuth client under Todoist's localhost exception, with an
  exact callback, independent state and S256 PKCE. It records the account and the scopes
  that Todoist grants. [Todoist OAuth](https://developer.todoist.com/api/v1/#oauth)
- The daemon owns `todoist-oauth.json` in the data directory, mode `0600`, and replaces it
  atomically. It renews expiring access tokens and keeps the account and actual scope.
- If a renewal response is lost or incomplete, run `shipit todoist login` to reconnect. A
  canceled or failed login keeps the existing credentials.
- `status` checks the account with Todoist and says when it cannot verify access.
- To switch accounts, disconnect first. Existing bindings keep their account.

`shipit todoist disconnect` clears the local authorization. Revoke the application itself in
Todoist's integration settings. Login and disconnect change no binding or execution control.

To use a personal token instead, put it in a file named `todoist.token` beside
`config.json`, a regular file that you own with mode `0600`, and run `shipit todoist
use-personal-token`. Shipit never falls back to this file by itself. Credentials stay out of
command arguments, JSON output, tracking events and provider diagnostics.

### Bind the project

```sh
shipit project todoist bind --repo . --remote-project PROJECT_ID
shipit project settings --repo .
shipit --json project todoist status --repo .
```

The project ID is in the Todoist project's URL and in the API's project listing. Treat IDs as
literal strings. Add `--section PHASE=ID`, repeatable, to choose an existing section by ID.

The daemon ties the binding to the authenticated account and confirms it once it has verified
the project and a section for every phase of the flow. Creating missing sections needs write
access. Synchronization then starts by itself. For a board that already has tasks, read
[cut over an existing board](#cut-over-an-existing-board) first.

- `project settings` shows the configured default, the selected transport and the one in effect.
  A verified binding overrides the default in the file. A project set to Todoist only in the
  file needs a binding before it can use it.
- `shipit project todoist unbind`, with the generation from `status`, returns to the configured
  default. It keeps local history, earlier bindings and operation receipts.
- These commands do not change execution pause, role routing or workflow decisions.

## Reconciliation and recovery

```sh
shipit project todoist sync --repo .
shipit project todoist retry --repo .
shipit project todoist issues --repo .
shipit project todoist operations --repo .
shipit project todoist resolve --repo . --issue ISSUE_ID --version VERSION --decision project-local
```

`issues` lists reconciliation gaps and `operations` partial receipts.

### Import

The daemon reads incremental changes, stages a bounded batch in one transaction with the next
read token, then applies it. A malformed envelope keeps the previous token. Invalid changes
create durable issues.

- Incoming tasks enter the flow's first phase with their original report.
- Incoming comment edits add a new local version with the provider reference and author.
- Child tasks and comments with an unknown owner wait until the owner is known. Of notes whose
  owner stays unknown, only references are kept.
- Full snapshots contain active resources only, so absence does not prove completion or
  deletion.
- Local releases, evidence, execution history and monitoring stay authoritative. Completion,
  deletion, status or phase changes made in Todoist cannot authorize local workflow.

### Conflicts

Shipit compares the last agreed content with the current local and provider content. Independent
remote edits can be accepted automatically. Otherwise an issue shows the task revision, the
issue version, an inbox reference and what was observed: editable fields for a content conflict,
placement and lifecycle for a workflow conflict.

| Decision | Effect |
| --- | --- |
| `adopt-content` | Accept the observed values of the conflicting fields in a new local revision. Independent local edits are kept |
| `project-local` | Send the current local content or workflow position, when that projection is supported |
| `acknowledge` | Record the decision and keep the gap |

A return to the previously accepted placement resolves that workflow conflict without changing the
local task.

### Child tasks

A new managed child is a root Todoist item with a `shipit-parent-v1-` label that carries the parent's
resource ID in lowercase, unpadded base32. A parent ID that would exceed the
[label limit](https://www.todoist.com/help/account-and-billing/plans/usage-limits-in-todoist-e5rcSY)
creates a gap. Existing native subtasks stay as they are. A phase move that would detach a native
child, or move a parent with observed native children, is blocked.

### Uncertain writes

Every command is journaled before it is sent, with its UUID, temporary ID and exact payload. Receipts
distinguish acknowledged, rejected and uncertain outcomes. The daemon replays only current, unchanged
intent, with a safety margin before the provider's UUID retention ends. A successful replay does not
verify the task's current contents.

For an unresolved create that cannot be replayed, find the remote resource yourself and associate its ID:

```sh
shipit project todoist map --repo . --generation GENERATION --operation OPERATION --remote-id REMOTE_ID
```

The daemon verifies scope and uniqueness, and records the mapping without erasing the uncertainty. For a
section, use the operation's phase to find it; Shipit checks its project, exact name, active state and
identity. Comments are sent and mapped only after their task is verified in its current project. An
unresolved identity can hold back new exports or imports in that project, to avoid duplicates.

The provider has no conditional writes. The daemon compares observations before it writes and reads changes
back later, so another writer can still change a field in between. An update of the label list, in
particular, can race another label edit.
[Concurrent edits](https://developer.todoist.com/api/v1/)

### Limits

A project starts with a full Sync read and continues with its opaque incremental token. Sync reads cover the
whole account before Shipit filters them, with a 2 MiB response limit. A larger response keeps the existing
token and reports the provider limit.

The daemon scans at most 16 bindings per pass and normally waits 30 seconds between completed scans of a
project. It honors the provider's retry delays. It reuses an in-memory proof of the account for at most two
minutes, while the credential and exact endpoint still match. Todoist documents 100 full and 1,000 partial
Sync requests per user in 15 minutes.
[Request limits](https://developer.todoist.com/api/v1/request-limits.md)

### Cut over an existing board

1. Keep execution paused while you prepare and reconcile the binding. A verified binding starts
   synchronizing by itself.
2. Record the board's project, section and task IDs, native parent IDs and comments before you bind. Check
   them again just before the cutover, because collaborators can still edit the board.
3. Keep a private offline backup of the installation and the local Shipit state.
4. Map an existing section only when it already has the exact name of a phase. Let Shipit add the missing
   ones, and leave the board's other sections in place. They describe where items were tracked. Treat
   historical approvals, deliveries, deployment times and monitoring as unknown until you verify them
   independently.
5. Compare the listed holds with your inventory, as described below. Keep unreconciled items on hold.
6. Review the flow, its harness settings, scripts and watchers before you enable execution.

**Holds.** An imported item that is first seen in a section other than the first phase's is held for
reconciliation. This also applies to advanced items that someone adds after the cutover. A native child
without a section inherits its placement from the latest observations of its known ancestors. Items in the
first phase's section and root items without a section enter normally.

A held item keeps its Todoist placement, original report, comments and native hierarchy. Shipit does not
schedule it, even with execution enabled, and does not write to it.

The first export scan lists held tasks in `project todoist issues` under `initial Todoist placement needs
reconciliation`.

- `acknowledge` keeps the hold.
- `project-local`, with the current issue version, accepts the local workflow as the replacement. It can
  change the provider's section or status through the normal journal, under the same lifecycle and hierarchy
  safeguards.
- Unbinding keeps the hold. After a rebind, the same item must be observed again before its new issue can
  authorize the local projection. If the current binding has no identity for a held task, its issue can only
  be acknowledged. Existing placement issues still refer to their original board.

## Workflow projection

A binding uses confirmed section IDs of one Todoist project for the phases of the effective flow. Section
names are Backlog, Shaping, Build, QA, Ship and TAD for the built-in phases, and the exact declared name for
others. For each phase, Shipit verifies the ID you gave or a previously bound one, adopts the only active
section with the exact name, or creates a missing one. If several match, give an ID. It leaves existing
sections and their order alone. An archived, deleted or renamed bound section creates a discrepancy and
keeps its recorded ID.

Changes to a user flow, or a newly accepted repository flow, apply on the next pass. An unaccepted candidate
changes nothing. Removed phases keep their sections and IDs, and their cards stay there until their local
phase changes. Holds, native hierarchy and provider identities carry through flow changes.

The status is a label in the reserved `shipit-status-` namespace. The `v1` values end in `queued`, `running`,
`waiting-for-user`, `blocked`, `failed` or `complete`. [Custom statuses](flows.md#metrics-and-todoist) use
`v2`. A card in `ship` with status `complete` is in the Ship section with `shipit-status-v1-complete`.

- Shipit keeps unrelated labels in order, and edits only the section, the status label or both.
- Missing or multiple markers, unknown versions, unbound sections, contradictory parent placement, and native
  completion or deletion create explicit gaps. The missing marker of a root task can be filled during
  provisioning.
- Labels, section positions, comments and descriptions never authorize a workflow transition.
- Subtasks share their parent's placement. Shipit observes one only when its parent is active, with a
  consistent project and section. A parent with a completion time blocks the projection even if its checked
  flag is false. A subtask's status can be projected in the parent's section.
- Completing a native task can affect its descendants, so Shipit's `complete` stays a label. Dependencies and
  the workflow state of children stay local.
  [Task placement and completion](https://developer.todoist.com/api/v1/)

Historical delivery is in `shipit task get`, and recorded monitoring windows in `shipit tad list --task-id
TASK_ID`.

## Provider adapter

The internal package `tracking/todoist` implements the Todoist API v1 operations. This section is for people who
change it.

### Reads and identity

The adapter uses bearer authorization and `GET /api/v1/projects`, `/tasks`, `/sections` and `/comments`, also by
ID. Tasks and sections are listed by project, comments by task or project, and comments keep that scope. A comment
fetched by ID alone has no verified owner.

- Lists use the `results` and `next_cursor` envelope and send the original filters with each request. They fail on
  repeated cursors, rows of another project, duplicate IDs, malformed pages or exhausted limits. Concurrent edits
  can still omit rows.
- Task endpoints return active tasks, so an absent task or a 404 alone does not identify a completed or deleted
  one. [API v1](https://developer.todoist.com/api/v1/),
  [pagination](https://developer.todoist.com/api/v1/pagination.md)
- Provider IDs are opaque strings, for projects, sections, tasks, parents, comments and authors. Task placement
  fields are required and accept null or an ID. Section reads need explicit archive and deletion booleans.
- Content, descriptions, labels, comments and attachment metadata are kept without parsing them for workflow
  state. Todoist priority 4 is Shipit P1, and priority 1 is P4.
- Provider timestamps are optional observations. Comment provenance has the external source, author ID and
  original reference. The adapter issues no local IDs, revisions, timestamps or approvals. Ingestion through the
  journal creates local identities and keeps the original report across later edits.
  [OpenAPI schema](https://developer.todoist.com/openapi.json)

### Mutations

Build typed commands and send them with `Client.Execute`. Each has a UUID from the caller, and creates also a
separate temporary UUID, which resolves only to an earlier compatible create of the same batch. Placeholder IDs that
begin with `tmp-` are never valid as confirmed or temporary IDs.
[Sync commands and IDs](https://developer.todoist.com/api/v1/)

| Operation | Sync command | Fields |
| --- | --- | --- |
| Create or rename project | `project_add`, `project_update` | Name. A requested description is rejected, because the documented mutation applies to teams. Observed descriptions are kept |
| Create or rename phase section | `section_add`, `section_update` | Section name, and project for a create |
| Create or edit task | `item_add`, `item_update` | Content, description, priority and labels. A create has the project and optional section or parent, with automatic label parsing off. Omitted fields of an edit stay untouched |
| Move a task | `item_move` | Exactly one parent, section or project. A section or project makes it a root task |
| Add comment | `note_add` | Original body and one target: `item_id` for a task or `project_id` for a project |

Mutations use one form-encoded `POST /api/v1/sync` with a JSON `commands` field.

- A batch can apply partially. Inspect every ordered `CommandResult`, even when the call returns an error.
- An acknowledged create must return a valid ID through `temp_id_mapping`. Independent creates of one kind that map
  to the same ID stay uncertain and need reconciliation. Other valid receipts of the batch stay usable.
- Recognized rejections keep numeric codes and timing. Missing or malformed receipts, transport loss and server
  failures leave the affected commands uncertain. The adapter never retries a write by itself.
- Tokens, raw error bodies, redirect URLs and provider error text stay out of error messages.
  [Sync responses and errors](https://developer.todoist.com/api/v1/)
- The provider deduplicates successful commands by user and UUID alone, for at least 14 days. A changed command is a
  new intent and needs a new UUID. A replay acknowledges the earlier command and can return its ID mapping, but does
  not confirm the current values. There is no lookup by UUID, and `X-Request-Id` is ignored. The journal keeps payloads
  and ages, and fences old ambiguous creates.
  [Command UUIDs](https://developer.todoist.com/api/v1/)

| Limit | Value |
| --- | --- |
| Request | Its context and a 15-second HTTP timeout |
| List | 45 seconds, 50 items a page, 100 pages, 16 MiB in all |
| Response | 2 MiB |
| Mutation | 100 commands and 1 MiB of encoded form data |

The client refuses redirects and returns rate-limit delays for the caller to evaluate. HTTPS is required, except for
explicit loopback HTTP fixtures. [Request limits](https://developer.todoist.com/api/v1/request-limits.md)
