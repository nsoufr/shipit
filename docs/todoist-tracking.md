# Todoist tracking adapter

The internal `tracking/todoist` package provides context-aware Todoist API v1 operations for Shipit's repository tracking. Local tracking remains the default and its transactional revisions, workflow decisions, original reports, audit history, inbox, metrics and TAD remain authoritative. Configuring the provider name alone does not activate synchronization. The daemon uses the adapter for verified project bindings, operation journaling, reconciliation and explicit conflict decisions. Shipit skills continue to work through the CLI.

## Reads and identity

The adapter uses bearer authorization and `GET /api/v1/projects`, `/tasks`, `/sections`, and `/comments`, including lookups by ID. Tasks and sections are listed by project. Comments are listed by either task or project and retain that query scope. A comment fetched by ID alone does not come with a verified owner in the provider response. The list methods use the documented `results` and `next_cursor` envelope. They carry the original cursor and filters to each successive request and fail on repeated cursors, cross-project rows, duplicate resource IDs, malformed pages or exhausted limits. Concurrent provider edits can still omit rows. The task endpoints return active tasks, so an absent task or a 404 alone does not identify a completed or deleted task. [API v1](https://developer.todoist.com/api/v1/) · [Pagination](https://developer.todoist.com/api/v1/pagination.md)

The adapter retains provider IDs as opaque strings for projects, sections, tasks, parents, comments and observed authors. Task placement fields are required and accept either null or an opaque ID. Section reads require explicit archive and deletion booleans. It retains provider content, descriptions, labels, comment bodies and attachment metadata without parsing their text for workflow state. Todoist priority 4 corresponds to Shipit P1 and priority 1 to P4. Provider timestamps remain optional provider observations and comment provenance carries the external source, author ID and original comment reference. The adapter issues no local IDs, revisions, timestamps or approvals. Journal-backed ingestion establishes local identities and retain the original report across later edits. [Todoist OpenAPI schema](https://developer.todoist.com/openapi.json)

## Mutations

Build typed commands for the following operations and submit them with `Client.Execute`. Commands have a caller-supplied UUID and creates also have a separate caller-supplied temporary UUID. The temporary references only resolve to an earlier compatible create within the same batch. Todoist UI placeholder IDs beginning with `tmp-` cannot be used as confirmed IDs or as Sync temporary references. [Sync commands and resource IDs](https://developer.todoist.com/api/v1/)

| Operation | Sync command | Fields |
| --- | --- | --- |
| Create or rename project | `project_add`, `project_update` | Name. The documented project description mutation applies to teams, so this adapter explicitly rejects a requested description and retains observed provider descriptions. |
| Create or rename phase section | `section_add`, `section_update` | Project for creation and section name. |
| Create or edit task | `item_add`, `item_update` | Content, description, priority and label names. Creation includes project and optional section or parent, with automatic label parsing disabled. Omitted edit fields stay untouched. |
| Move a task | `item_move` | Exactly one destination parent, section or project. A section or project destination makes the task a root task. |
| Add comment | `note_add` | Original body and one target, using `item_id` for tasks or `project_id` for projects. |

Mutation requests use one form-encoded `POST /api/v1/sync` with a JSON `commands` field. A batch can apply partially. Inspect every ordered `CommandResult`, even when the call returns an error. Acknowledged creates must return a valid provider ID through `temp_id_mapping`. If independent creates of the same resource kind map to the same ID, those bindings remain uncertain and require reconciliation. Other valid receipts in the batch remain usable. Recognized provider rejections retain numeric codes and timing information. Missing or malformed receipts, transport loss or server failures leave affected commands uncertain. The adapter performs no application-level write retries. Tokens, raw error bodies, redirect URLs and provider error strings are kept out of error messages. [Sync response and error handling](https://developer.todoist.com/api/v1/)

The provider deduplicates previously successful commands per user and UUID alone for at least 14 days. A changed command is a new intent and requires a new UUID. A successful replay acknowledges the earlier command and can return its temporary ID mapping. It does not confirm the resource still has the previously written values. There is no UUID-result lookup or conditional write, and `X-Request-Id` is ignored. The journal preserves exact payloads and command ages and fences aged ambiguous creates. [Command UUIDs and request IDs](https://developer.todoist.com/api/v1/)

Every request honors its context and has a 15-second HTTP timeout. Lists also have a 45-second aggregate timeout, 50 items per page, at most 100 pages and a 16 MiB aggregate response budget. A single response has a 2 MiB bound and a mutation allows at most 100 commands and 1 MiB of encoded form data. The client refuses redirects and returns rate-limit delays for the caller to evaluate. HTTPS is required except for explicit loopback HTTP fixtures. [Todoist request limits](https://developer.todoist.com/api/v1/request-limits.md)

## Workflow projection

A binding uses confirmed section IDs in one project to represent Backlog, Shaping, Build, QA, Ship and TAD. Shipit can provision the display names with `PhaseSectionName`. `BindSections` takes explicit IDs and verifies those IDs, names, ownership and active state against observed sections. An unbound section with a matching name confers no phase.

The status marker is a label in the reserved `shipit-status-` namespace. The v1 values end in `queued`, `running`, `waiting-for-user`, `blocked`, `failed` or `complete`. The projection preserves unrelated labels in order and constructs only a section and/or label edit from the caller's position. Missing markers, unbound sections, contradictory parent placement, multiple markers, unknown versions and native completion or deletion have explicit observation gaps. A root task's missing marker can be filled from caller-authorized intent during provisioning. Labels, section positions and comment or description text never authorize workflow transitions.

Todoist subtasks share their parent's placement. The adapter observes a subtask only when its supplied parent is active and gives a consistent project and section. A parent with a completion timestamp blocks child projection even if its checked flag is false. It rejects a phase move requiring detachment and can still project status independently in the parent's section. Native task completion can affect descendants, so Shipit status `complete` remains a managed label. Dependencies and independent child workflow state remain local. The reconciliation worker records gaps when a native relationship prevents projection. [Todoist task placement and completion](https://developer.todoist.com/api/v1/)

Todoist projects the canonical workflow phase and status. A task can remain
in Ship with its canonical waiting status after deployment is confirmed.
`shipit task get` displays delivery separately. The [overview](overview.md)
can show that delivery in Ship/Complete and show a second card for a current
TAD schedule. Use `shipit tad list --task-id TASK_ID` for monitoring windows
and results. The required TAD section is part of the verified section
mapping. Delivery proof and TAD jobs do not move a Todoist item to that
section or mark it natively complete. During migration, retain the existing
IDs and original evidence, and record uncertain historical delivery or
monitoring rather than deriving either from a remote status.

A task marked complete outside Shipit with `shipit task decision complete`
projects like any other canonical position: the Ship section and the
`shipit-status-v1-complete` label. Shipit does not mark the Todoist item
natively complete. Returning it to shaping moves it back to the Shaping
section with the waiting label.

## Activate a project

Initialize the local repository before preparing the mapping. Local tracking is the default. In Todoist, identify the target project and its six active sections named Backlog, Shaping, Build, QA, Ship and TAD. Use the project URL or the API v1 project listing to identify the project ID. Use the API v1 sections listing with that project ID to look up the six section IDs. Treat IDs as literal strings. [Todoist API v1](https://developer.todoist.com/api/v1/)

Start the Shipit daemon and authorize your account in Todoist. Use the returned status to confirm the account and grant.

```sh
shipit todoist login
shipit todoist status
```

Login opens the consent page and prints its URL to stderr. Use `shipit todoist login --no-browser` if your browser runs on another machine. From the computer running the browser, set up `ssh -L 48732:127.0.0.1:48732 HOST` and run the login on that remote host using the same Shipit daemon. Leave the terminal running while you open the printed URL. The URL is valid only for the current login. Cancel the command to abandon the flow. The daemon listens on IPv4 loopback on port 48732 during authorization.

Shipit registers its own public Todoist OAuth client using the provider's documented localhost exception. It uses an exact callback, independent state and S256 PKCE. Shipit records the account and scopes Todoist grants. A Read-only grant is visible in status. Choose Full access to enable synchronization. The automated tests use a synthetic provider for registration and consent. [Todoist OAuth documentation](https://developer.todoist.com/api/v1/#oauth)

The daemon owns `todoist-oauth.json` in its Shipit data directory and atomically replaces the mode-0600 file when credentials change. Shipit renews expiring access tokens and preserves the account and actual scope across renewal. If a rotation response is lost or incomplete, use `shipit todoist login` to reconnect. Connection status checks the account with Todoist and reports when it cannot verify access. A canceled or failed login preserves existing credentials. To switch accounts, first disconnect explicitly. Shipit retains existing project account bindings and journal records.

Use `shipit todoist disconnect` to clear local authorization. To revoke the application at Todoist, use Todoist's integration settings. Local tracking remains usable offline. Logging in or disconnecting leaves project bindings and execution controls intact.

For explicit personal-token compatibility, place the token in an owned mode-0600 regular file named `todoist.token` beside Shipit's `config.json`, then run `shipit todoist use-personal-token`. Shipit never selects this file automatically after OAuth fails. OAuth and personal tokens stay out of command arguments, CLI JSON, tracking events and provider diagnostics.

```sh
shipit project todoist bind --repo . --remote-project PROJECT_ID \
  --section backlog=BACKLOG_ID --section shaping=SHAPING_ID \
  --section build=BUILD_ID --section qa=QA_ID \
  --section ship=SHIP_ID --section tad=TAD_ID
shipit project settings --repo .
shipit --json project todoist status --repo .
```

The bind command queues project verification on the daemon. Setup becomes confirmed after it identifies the authenticated account, opens the specified project and verifies the six section IDs. Read access does not prove permission for a particular mutation. The project settings show the configured default, the selected transport and the currently effective transport. The explicit binding overrides the file default after verification. A project configured as Todoist solely in the file requires a binding before it can use that transport. Unbinding with the generation from status returns selection to the configured default. It retains local history, previous bindings and operation receipts. The setup commands leave execution pause, role routing and workflow decisions alone.

## Reconciliation and recovery

```sh
shipit project todoist sync --repo .
shipit project todoist retry --repo .
shipit project todoist issues --repo .
shipit project todoist operations --repo .
shipit project todoist resolve --repo . --issue ISSUE_ID --version VERSION --decision project-local
```

The daemon reads incremental Sync changes, stages a bounded batch transactionally with the next read token, then applies the staged rows to the local store. A malformed envelope retains the previous token. Invalid scoped changes produce durable issues. Child tasks and comments with unresolved owners can be deferred until the owner is known. Unknown account note owners retain only references until the daemon can verify a project-scoped task. Initial and restarted full snapshots contain active resources, so absence does not prove completion or deletion. Incoming tasks enter the local Backlog with their original report. Incoming comment edits add a new local version with the provider reference and author. Local releases, evidence, execution history and monitoring remain authoritative.

Task content reconciliation compares the last agreed content with current local and provider content. Independent remote edits can be accepted automatically. A conflict shows the task revision, issue version and inbox reference, with observed editable fields for content conflicts and observed placement and lifecycle for workflow conflicts. `adopt-content` accepts the observed values for conflicting fields through a new local revision and preserves independent local edits. A return to the previously accepted placement reconciles that workflow conflict without changing the local task. `project-local` authorizes reconciling to the current local content or existing workflow position when that projection is supported. `acknowledge` records a decision while preserving the gap. Direct completion, deletion, status or phase changes cannot authorize local workflow. A new managed child is a root Todoist item with a `shipit-parent-v1-` label carrying the lowercase, unpadded base32 parent resource ID. A provider parent ID that would exceed the label limit produces a gap. Existing native subtask relationships remain in place. Phase moves that would detach a native child or move a parent with observed native children are blocked. [Todoist label limits](https://www.todoist.com/help/account-and-billing/plans/usage-limits-in-todoist-e5rcSY)

Every attempted command has a prior durable journal record with its original UUID, temporary ID and exact payload. Per-command receipts distinguish acknowledged, rejected and uncertain outcomes. A successful replay cannot verify the current task contents. The daemon replays only current, unchanged intent with a safety margin before the supported UUID retention boundary. For an unresolved create that cannot be replayed, inspect the remote resource independently and explicitly associate its verified ID using `shipit project todoist map --repo . --generation GENERATION --operation OPERATION --remote-id REMOTE_ID`. The daemon verifies scope and uniqueness and records an observed mapping while retaining the historical uncertainty. Comment sends and manual comment mappings verify the owner task against its current project before using its provider ID. An unresolved identity can defer new publications or imports in that project to avoid duplicates. Use `operations` to inspect partial receipts and `issues` to inspect reconciliation gaps. [Todoist Sync command UUID](https://developer.todoist.com/api/v1/)

The provider has no conditional writes. The daemon compares observations before sending writes and later reads back provider changes. Another writer can still modify a field between those steps. In particular, updating a label list can race another label edit. [Todoist concurrent edits](https://developer.todoist.com/api/v1/)

Each project starts with a full Sync read and then uses its opaque incremental token. Sync reads cover the requested resource types for the account, with a 2 MiB response ceiling before filtering to the project. An oversized response leaves the existing token in place and reports the provider limit. The daemon scans at most 16 bindings per worker pass and normally waits 30 seconds between completed project scans. It honors provider retry delays and reuses an in-memory actor proof for at most two minutes while the protected credential and exact endpoint still match. Todoist documents 100 full and 1,000 partial Sync requests per user over 15 minutes. [Todoist request limits](https://developer.todoist.com/api/v1/request-limits.md)

### Cut over an existing board

Keep execution paused while preparing and reconciling the binding. A verified
binding starts synchronization on its own. Capture the provider's project,
section and task IDs, native parent IDs, and comments before binding. Recheck
the inventory just before cutover because collaborators can still edit the
board. Keep a private offline backup of the Linux installation and local
Shipit state before changing the live binding.

Map existing sections only when they already have the exact canonical names.
For the Kurumin board, use the existing Backlog and Shaping sections. Add
empty Build, QA, Ship and TAD sections for future projection and leave
Ready to delegate, Needs a human, In progress, QA review, Deployed,
Test after deploys and Done in place. Those legacy sections describe where
items were tracked. Treat historical approvals, delivery, deployment times
and TAD observations as unknown until verified independently.

A newly imported item first seen in a non-Backlog section is held for
reconciliation. A native child with a null section inherits its effective
placement from the latest observations of its known provider ancestry. Ordinary Backlog and unsectioned root
items enter through the usual intake. A held item retains its Todoist
placement and local original report, comments and native hierarchy. Its
local Backlog entry is ineligible for scheduling even if the project is
enabled. Synchronization skips provider writes for the held item. This protection
also applies to advanced items added to Todoist after the cutover.

The first export scan lists these tasks under `initial Todoist placement
needs reconciliation` in `project todoist issues`. Compare the current
version, task and provider placement with the cutover inventory.
`acknowledge` preserves the hold. To explicitly accept the current local
workflow as a replacement, use `project-local` with the current issue
version. This can lead to a provider section or status change through the
normal journal, subject to the existing lifecycle and hierarchy safeguards.
Unbinding preserves the hold, and a rebind must observe the same item before
its new issue can authorize local projection. If the current binding has no
identity for a held task, its issue page shows an acknowledgement-only
notice. Existing placement issues still refer to their original board.

Keep unreconciled historical items on hold and keep the project paused
until the cutover has been checked, role routes are verified, and the
deployment probe has been tested and accepted. Verify execution settings
separately before enabling scheduling.
