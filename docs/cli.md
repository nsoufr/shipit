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

A phase watcher runs its own check for a card. It can use the same
`task report` and `task move` commands as a skill. See
[phase watchers](flows.md#watch-cards-in-a-phase) for arguments, logs and
failure notices.

## Daemon and directories

```sh
shipit daemon
shipit health
```

Run `daemon` in a foreground process and use `health` from another process to
check readiness. An interrupt or termination signal gracefully shuts down the
daemon and releases its socket and database. A graceful exit reports the
stopped state. Ordinary commands use the configured Unix socket and leave
database ownership and process startup to the foreground daemon.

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
absent or refused socket it attempts to install and start the user service
for those configuration, data and runtime directories. Choose
`--unit-dir DIR` when using an alternate directory searched by the
manager. Existing service definitions must match before Shipit starts
them. In a session without a supported user manager, run `shipit daemon`
in a separate terminal with the same directory overrides, then run
`shipit init --no-service`. The daemon verifies its own directory
settings before configuring or registering the project.

By default init attempts the personal skill install for both Codex and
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

A successful init records a deployment-probe investigation offer in the
project inbox. Repeating init preserves the existing offer and its
read or resolution state. The offer schedules no investigation.

With `--json`, init emits a versioned receipt containing the project
ID, registration, Git source, effective configuration and execution state, daemon
and skill results, and next steps as each becomes known. Success is
`complete` on stdout. An error after discovery includes the same
receipt under `onboarding` alongside the coded `error` on stderr. For
example, `partial` may include a working local project and unavailable
or conflicting skills. An interrupted write may report `uncertain`.
Rerun with the same directories and options to reconcile a partial or
uncertain onboarding. Configuration publication may survive if
registration or offer recording is interrupted.

## User service

```sh
shipit service install
shipit service start
shipit --json service status
shipit service stop
```

### Linux

`install` publishes `shipit.service` in `$XDG_CONFIG_HOME/systemd/user`
when `XDG_CONFIG_HOME` is absolute, or in `~/.config/systemd/user`.
Use `service install --unit-dir DIR` to select another absolute directory
already searched by the user manager and pass that same option to the
other service actions. The unit directory must be owned by the calling
user. It and its ancestors must be real directories with trusted ownership
and permissions. The [unit lifecycle contract](systemd.md) describes
the path checks and manager states.

Installation records the current executable and resolved configuration,
data and runtime directories. Supply any global directory flags at
installation. Start, stop and status use the registered definition and
reject those flags. Point ordinary clients at the same runtime directory.
Use `start` to activate the service. The unit's install target is available
for separate, explicit user-manager activation on login. Service
lifecycle manages the daemon. Project execution is a separate operation.

### macOS

`install` publishes and registers `com.contribyard.shipit.plist` for the
invoking user's Aqua session. It defaults to the local account's
`~/Library/LaunchAgents` directory. An explicit `--unit-dir DIR` selects
an isolated absolute directory. Use the same directory for all actions.
Supply global configuration, data and runtime flags during installation.
Start, stop and status use the saved definition. Point ordinary clients at
the saved runtime directory.

Use `start` to run the daemon and `stop` to leave the registration dormant.
The default plist can be registered on later GUI logins with the process
still stopped. See the [launchd lifecycle contract](launchd.md).

Successful commands report `action`, `unit` and `status`. Status values
are `installed`, `running` and `stopped`. A JSON error includes a
`service` object when unit information is available. It can carry an
observed state, such as `failed` or `pending`, and a `unit_file` value
of `published` or `present`. This lets a caller distinguish a locally
published file from a manager-confirmed installation. Check service
status before submitting a new change after an interrupted operation.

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
`--title`, `--description`, `--priority`, and `--label` or
`--clear-labels`. Priorities run from 1 (highest) to 4 (lowest and default).
Repeat `--label` to send the complete replacement label list. Use
`--description=` to clear the description. The original report is immutable.

Updates use the supplied revision from a previous result. Shipit reads
the record, checks that revision, merges only the fields named on the
command line, and submits one compare-and-swap update. If the revision
is already stale or a concurrent edit wins, Shipit returns `conflict`.
Read the current record before submitting another edit.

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
| 7 | `uncertain_write` | A write may have committed without a usable reply |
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
| `task artifact export` | `--artifact-id ID --version N --output FILE` |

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

Export retrieves one exact version. It creates a private staging file, verifies
the received bytes, and publishes the destination without overwriting any
existing directory entry. The destination directory must exist and support
hard links and file and directory sync. Keep the directory in place during the
export. The result includes the artifact metadata and the destination
`path`. Use a valid UTF-8 destination path so the receipt identifies the
published file exactly. Artifact bytes go only to the destination file.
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
one graph read. Use its `graph_revision` to review the parent, children and
prerequisites for release. Changes to those relationships advance a
task-local generation even if a later edit restores the same IDs. No-op
edits and changes to incoming dependents leave the review revision alone.
The task revision remains independent of graph edits.
Completion cycles across parent links and dependencies return `cycle`
with exit code 4.

## Split a shared plan

Use `task split` to create one implementation child while its parent is in
Shaping and waiting for the user. Supply project scope and these arguments.

```text
--task-id PARENT --revision N --child-id ID --title TITLE --scope TEXT
--actor LABEL --plan-artifact-id ID --plan-version N
```

Choose a fresh 32-character lowercase hexadecimal `--child-id` and retain
it with the request. The plan must be the current artifact version owned by
the parent. Shipit creates the child and attaches it in one transaction.
The child starts in Shaping and waits for the user. Its original report is
the supplied scope. Its `split` record preserves the original parent,
reviewed revision, actor and exact shared plan. Further edits to the parent
artifact leave that version available as context.

Read the result's `task` and `parent_id` for the child and its current parent.
After an uncertain write, read that child ID or repeat the exact request.
Replay returns the existing child and current parent, including subsequent
task edits or a changed relationship. Reusing the ID with a different
request returns `conflict`. A race with another graph edit can also return
`conflict`. Read the current parent, graph and artifact before retrying.

Create a separate plan artifact under each child with its implementation,
acceptance criteria and validation. Add any prerequisite links with `task
relationship` before reviewing that child. Each child requires its own
explicit release. The parent remains available for shared planning and
aggregation.

## Task workflow

| Command | Arguments beyond project scope |
| --- | --- |
| `task workflow create-external-review` | `--title TITLE --pr-id ID --pr-head HEAD`, optional `--original-report TEXT`, `--priority N`, and repeated `--label LABEL` |
| `task workflow observe-pr` | `--task-id ID --revision N --pr-id ID --pr-head HEAD` |
| `task workflow step` | `--task-id ID --revision N --step STEP`, with exact plan and PR subjects when applicable |

Use `--plan-artifact-id ID --plan-version N` for a task with a selected
plan. Use `--pr-id ID --pr-head HEAD` for a linked PR. Each pair must be
supplied together. For `build_ready`, supply the draft PR and head produced
by the build. For `build_failed`, supply the linked PR and its head if the
task has a link, or supply a newly known link and head from the build.
An unchanged PR head observation keeps the same task revision. A changed
head advances the revision and invalidates any outstanding Build authority.
These commands record local PR identifiers supplied by the caller.
Provider verification and URL intake are future operations.

Supported steps are `shaping_queued`, `shaping_started`, `shaping_waiting`,
`build_started`, `build_failed`, `build_ready`, `qa_started`,
`qa_findings`, `qa_incomplete`, and `qa_passed`. The
[workflow matrix](workflow.md) specifies the eligible state and result.
A forbidden state returns `transition` with exit code 4. A changed reviewed
revision or subject returns `conflict` with exit code 6. Outcome reporting
records the supplied step. The caller verifies the evidence for it.

## Human decisions

| Command | Additional arguments beyond project scope and `--task-id ID` |
| --- | --- |
| `task decision release` | `--revision N --actor LABEL --plan-artifact-id ID --plan-version N`, with the reviewed source and graph for a bound project and a linked PR subject when applicable |
| `task decision repair` | `--revision N --actor LABEL`, with the current plan and any linked PR subject |
| `task decision retry-qa` | `--revision N --actor LABEL`, with the linked PR subject and the current plan for an internal task |
| `task decision return-to-shaping` | `--revision N --actor LABEL`, with the selected plan and any linked PR subject |
| `task decision stop` | `--revision N --actor LABEL`, with any selected plan and linked PR subject |
| `task decision complete` | `--revision N --actor LABEL --note TEXT`, with optional repeated `--commit SHA` (at most 8) and any selected plan and linked PR subject |
| `task decision release-claim` | `--revision N --actor LABEL --run-id RUN --note TEXT`, with optional `--resolve-inbox` and `--confirm-live` |
| `task decision get` | `--version N` |
| `task decision list` | Optional `--limit N` and `--cursor CURSOR` |

A user runs a decision command after inspecting the task and reviewing
the exact artifact version and PR head involved. `task artifact export`
retrieves the verified content of a specific plan version. Release selects
the artifact's current version. Return to shaping and stop withdraw
authority from the selected version even if its artifact has since been
appended. Supply that selected version. The CLI submits the supplied
revision and subjects once. A project with a canonical repository binding
requires `--source-commit OID` and `--graph-revision REVISION` for each new
release. Supply the full reviewed Git commit ID and the `graph_revision`
from `task relationship get`. Shipit verifies the commit in the bound
source. A relevant graph edit after release holds Build admission until
the user returns the task to shaping and releases the updated subjects.
Dependency delivery remains a separate execution gate. Repair reuses the
same release source and graph.

A decision result contains the committed `task` and immutable `decision`
from the same transaction. History lists from oldest to newest using
task-scoped continuation cursors. Get retrieves one decision by sequence
version. When a release reply is uncertain, use that history to match the
reviewed revision, actor, plan, source, graph and linked PR before retrying.
Reusing a consumed task revision returns `conflict`.

Returning a task in shaping with a failed investigation names the recovery
precondition that blocks another attempt. Both use exit code 6 and leave
the task, its decisions and the run unchanged. While an interrupted
investigation holds its claim, `release`, `repair`, `retry-qa` and
`task split` are refused with `investigation_unconfirmed` too. The human
message names the run, the current revision and the `release-claim`
command. Stop remains available.

| JSON error code | Meaning |
| --- | --- |
| `investigation_unconfirmed` | The run named by the task's `investigation_failure` was interrupted without confirmed process termination. Its capacity claim and owned workspace stay held. Inspect its `interrupted_run` inbox entry and harness output artifacts, then record `release-claim`. |
| `investigation_mismatch` | That run's record is not a published failure, a retry was already recorded for it, or its failure revision does not match the task and decision history. Read the task and decision list. |

### Allowed decisions

The daemon checks each decision against the canonical task before it checks
subjects, and the overview offers the same set. A stopped task is not a dead
end: it can return to shaping or be marked complete.

| Task state | Allowed decisions |
| --- | --- |
| Shaping, waiting for user | release, stop, complete |
| Shaping, failed investigation | return-to-shaping, stop, complete |
| Backlog queued or waiting, or Shaping queued | stop, complete |
| Backlog or Shaping, running | stop |
| Build or QA, failed | repair, return-to-shaping, stop, complete; retry-qa in QA |
| Build or QA, queued or waiting | return-to-shaping, stop, complete |
| Build or QA, running | return-to-shaping, stop |
| Ship, waiting or queued | return-to-shaping, stop, complete |
| Stopped (blocked) | return-to-shaping, complete |
| Completed outside Shipit (Ship, complete) | return-to-shaping |

Running tasks and tasks whose investigation claim is held accept only the
decisions shown. External PR reviews never accept repair or
return-to-shaping, so a stopped or completed external review allows only
complete or nothing. Return to shaping from a stopped or completed task
clears the stop, withdraws the selected plan, keeps every artifact and
decision and leaves the task waiting for the user in Shaping. Its decision
records `reopened`.

### Completing work done outside Shipit

`task decision complete` records that the task's work was done outside
Shipit, for example by direct commits on the main branch. It needs a note
of up to 4096 bytes and accepts up to eight `--commit` references of 7 to 64
hexadecimal digits. Shipit lowercases and validates them syntactically only;
it never verifies them in a repository. The task moves to Ship with status
`complete` and keeps its plan and PR subjects. Shipit records no delivery,
deployment, monitoring or PR evidence for it. The decision is refused while
a run holds the task's execution claim, when the task already has a
confirmed delivery, and for a parent with a child that is neither delivered
nor completed outside Shipit. Record `return-to-shaping` to reopen it.

### Decision refusals

Each refusal has its own code. The human message names the task's current
revision, plan or PR, or the decisions its state allows. `conflict` remains
only for genuine races, such as a subject that changed while the command
ran.

| JSON error code | Exit | Meaning |
| --- | --- | --- |
| `decision_revision` | 6 | The task is at another revision. Read it again. |
| `decision_stopped` | 4 | The task is stopped. The message lists return-to-shaping and complete. |
| `decision_state` | 4 | The phase and status do not allow the decision. The message lists those that are allowed. |
| `decision_plan` | 6 | The plan subject is not the task's selected plan. The message names it, or says to omit it. |
| `decision_plan_stale` | 6 | The plan version is not the artifact's current version. |
| `decision_pr` | 6 | The PR subject is not the task's linked PR. The message names it, or says to omit it. |
| `decision_claim_held` | 6 | A run holds the execution claim. Wait, record stop, or use release-claim for an interrupted investigation. |
| `decision_delivered` | 4 | The task already has a confirmed delivery. |
| `decision_children` | 4 | A child is neither delivered nor completed outside Shipit. |
| `claim_not_held` | 4 | release-claim: no eligible interrupted run holds the claim. |
| `claim_release_recorded` | 6 | release-claim: a release with other input was already recorded for the run. |

### Releasing an interrupted run's claim

`task decision release-claim` records the operator's attestation that the
process of an interrupted investigation or autopilot run has stopped.
`--run-id` names the investigation in `investigation_failure` or the skill
run in the autopilot inbox notice. The required `--note` records what the operator checked (up to 2048 bytes). The run's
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
live-process confirmation and inbox entry. An investigation returns from
`shaping`/`failed` to `shaping`/`waiting_for_user` at the next revision and
clears `investigation_failure`. An autopilot card keeps its phase and status.
Move a failed autopilot card to queued when it is ready to retry.

The command preserves the workspace and the human decision version.
Repeating the same `--revision`, actor and note returns the recorded release
without checking again. Any other input for a released run returns `conflict`.

| JSON error code | Meaning |
| --- | --- |
| `claim_run_mismatch` | `--run-id` is not the task's `investigation_failure`. |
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

Use `shipit session status <task>` to inspect the available managed runs and
the task's last native handoff. Run `shipit session open <task>` from a
foreground terminal to continue the conversation in the run's owned worktree.
Use `--run-id ID` before the task ID when multiple runs qualify. Both
commands accept `--project-id ID` or `--repo DIR` before the task ID.
The native UI uses the controlling terminal. `--json` returns a structured
status or exit receipt on stdout. If an opening loses its reply, check status
before trying again. [Native execution and ownership](harness-execution.md#native-continuation)

## Review an outside GitHub pull request

Run `shipit pr-review https://github.com/OWNER/REPO/pull/NUMBER`. Use
`--repo DIR` or `--project-id ID` before the URL to select a registered
project explicitly. Without those options, Shipit uses the current Git
worktree's project. Outside a worktree, exactly one registered project
must match the URL and have a trusted `build_scm` binding. Intake
deduplicates by stable PR within the selected registered project. The daemon
verifies that binding and the exact open PR subject with its configured
credential. Intake does not enable project execution.

The JSON receipt identifies the task, its workflow state, its original
intake snapshot if available, and the current provider observation. A
subject mismatch leaves the task and its QA evidence intact. For an
existing task, intake keeps its origin, report, plan and decisions. New
intake tasks are queued directly for QA.

Source snapshots preserve the PR description and author identity when
available. Intake records up to four distinct same-repository issue
references from explicit closing directives such as `Fixes #12`,
`Closes owner/repo#12` or `Resolves https://github.com/OWNER/REPO/issues/12`.
This discovery covers the bounded PR description and does not enumerate all
provider relationships, comments, or discussion. Stored text is limited to
256 UTF-8 bytes per title, 2048 for the PR description and 768 per issue
description. Missing, inaccessible, withheld and truncated evidence stays
visible in the receipt. A PR and its issue reads have independent provider
timing. Requirements and possible TAD instructions in that text are
source evidence for QA.

If intake recorded updated context for a failed external QA attempt at
the same head, use `task decision retry-qa` with the current task revision,
PR identity and head, and `--pr-source ID` from the new observation. This
pins that source to the new decision and keeps the original report and prior
snapshots. A later intake alone never selects a replacement for an active
attempt.

A same-head context update after a local PASS keeps the task in Ship
and retains the earlier verdict. Shipit holds any publication from that
verdict which has yet to dispatch. Already-dispatched operations keep
their receipts and continue read-only reconciliation. This RetryQA
option applies to the existing QA recovery workflow and does not reopen
a task in Ship.

## Deployment probe setup

Configure the `deployment-probe` role with `shipit init --role deployment-probe=codex`
or in the global or project configuration. Use the harness and model selected
by that route. The registered repository's canonical HEAD is pinned when each
attempt begins. Explicit setup also works while backlog processing is paused.

```sh
shipit project probe investigate --repo /work/example
shipit project probe show --repo /work/example RUN
shipit project probe accept --repo /work/example RUN TOKEN
shipit project probe cancel --repo /work/example RUN
```

The investigation displays a run ID immediately. Use `show` to read its state,
source references, shell script, and validation evidence. The token accompanies
a reviewable candidate and binds its displayed bytes and evidence to the current
acceptance generation. A new investigation makes the older unaccepted token stale.
Inspect an earlier run by its ID. `show` without an ID displays the latest
investigation and identifies the currently accepted version, if any.

An active request returns the existing run. An interrupted run may hold capacity
when the daemon lacks positive process-stop evidence. Cancellation is a request.
Use `show` to check the outcome. After a known stop, running `investigate` again
is an explicit retry. The job shares project and global execution capacity.
Initialization offers setup in the inbox. Reading or resolving the notification
has no effect on proposal acceptance.

Validation uses `/bin/sh -n` with a bounded script supplied on stdin and a fixed
environment. The candidate is inert data in the user-scoped store. Syntax
success leaves script behavior and production delivery unverified. The proposed
runtime contract gives a probe one JSON object with repository identity, pull
request identity and expected full merged revision. Its output is a single JSON
object with `state` (`pending`, `deployed`, `failed` or `unknown`),
`deployment_id`, `deployed_revision`, `deployed_at` when the actual time is
available, and `evidence`. A deployed claim requires positive evidence of the
exact revision and stable deployment identity. Probe execution for deployment
observation belongs to a later stage.
