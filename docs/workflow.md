# Local workflow

> Historical reference. It describes records written by Shipit before project
> flows. No published release has this behavior or its setup commands.
> For current setup and actions, see [project flows](flows.md) and the
> [six-phase example](../examples/six-phase/README.md).
> Shipit still reads the decisions, plans, runs and claims described here.
> Build, QA, deployment, delivery and monitoring records
> [have no reader](persistence.md#records-of-the-earlier-workflow).

Every task has a phase, a status, and a task revision. A normal creation
starts at Backlog/queued. External PR intake starts at QA/queued with a PR
identity and exact head revision. It leaves the plan and decision history
empty. Callers supply canonical PR identifiers scoped to the project. This
layer stores those identifiers and relies on the caller to verify them.

Earlier task records with both workflow fields absent read as
Backlog/queued. Their next task edit writes the explicit fields. A partial
phase/status pair, an invalid pair, or workflow metadata incompatible with
the state fails the read with `store.ErrCorrupt`. The original report,
comments, relationships, and artifacts remain available under their
existing identities.

## Reported steps

| Operation | From | To | Required subject |
|---|---|---|---|
| `QueueShaping` | Backlog/queued | Shaping/queued | Current PR, if one exists |
| `StartShaping` | Shaping/queued | Shaping/running | Current PR, if one exists |
| `AwaitShapingDecision` | Shaping/running | Shaping/waiting for user | Current PR, if one exists |
| `StartBuild` | Build/queued | Build/running | Effective Build authorization and current PR, if one exists |
| `ReportBuildFailure` | Build/running | Build/failed | Effective Build authorization. May report the newly known PR head |
| `ReportBuildReady` | Build/running | QA/queued | Effective Build authorization and the draft PR's exact head |
| `StartQA` | QA/queued | QA/running | Exact current PR head and the current plan when present |
| `ReportQAFindings` | QA/running | QA/failed | Exact current PR head and the current plan when present |
| `ReportQAIncomplete` | QA/running | QA/failed | Exact current PR head and the current plan when present |
| `ReportQAPass` | QA/running | Ship/waiting for user | Exact current PR head and the current plan when present |

Daemon and CLI step reporting requires the exact selected plan and linked PR
when present. In-process callers of the original local transition method
supply the PR alone. A Build failure reported through the daemon includes
the linked PR if there is one or the newly known PR from the build.

QA reports preserve their distinct outcomes in the audit stream. Ship waits
for the user's merge action or an external merge. Delivery depends on
deployment confirmation. TAD monitors delivered changes independently.

`UpdatePRRevision` takes a new head for the same linked PR. In Shaping or
Build it preserves the phase and status and clears any Build authorization.
In QA or Ship it moves the task to QA/queued for the new head. An unchanged
head is a no-op at the current task revision. A changed-then-restored head
still invalidates an earlier authorization and work reported against an
earlier task revision. This operation stores the observation. Future
adapters fetch provider state and arrange execution.

## Human decisions

| Decision | Allowed state | Result |
|---|---|---|
| `Release` | Shaping/waiting for user | Select the reviewed plan and authorize Build/queued |
| `Repair` | Internal task at Build/failed or QA/failed | Authorize Build/queued using the current plan and PR subjects |
| `RetryQA` | Internal or external task at QA/failed | Requeue QA at the current PR head and applicable plan |
| `ReturnToShaping` | Internal task in Build, QA, or Ship | Return to Shaping/queued, clear the released plan, and retain the PR link |
| `Stop` | Any active state in the matrix | Keep the phase, mark blocked and stopped, and clear Build authorization |

A stopped task rejects automatic workflow changes and further decisions.
External-review tasks can be retried in QA or stopped. A new external PR
head can requeue QA for the new subject while the task is active.

`RecordHumanDecision` requires an explicit user action through a trusted
decision path. The local daemon socket uses filesystem permissions to
restrict access to the daemon's user. A same-user process can invoke the
operation. Actor is caller-provided audit metadata and carries no proof
of human invocation. Artifact provenance, agent output, and automated
outcomes provide no authority to call it. The caller also verifies the
evidence supporting a reported step.

A release designates an existing artifact at its latest committed version
as the plan. That artifact belongs to the same project and task. The
caller presents verified artifact content for review. A repair requires
the released plan to remain the artifact's current head. Return
to shaping and stop record the previously selected plan version, even
after its artifact head changes. They withdraw its execution authority
without asking the user to approve a new plan. That selected version must
still be committed in the task's artifact history. Missing, damaged, or
uncommitted plan references return `store.ErrCorrupt`. An append that races
the withdrawal can return `ErrConflict`. If the task revision is still
current, retry using the same selected plan version. When a PR is linked,
each human decision includes both its exact identity and current head.
The decision records the reviewed task revision, its own sequence number,
its action and actor, its subjects, and the local recorded time in UTC.

For an onboarded repository, a new release also records the canonical Git
source, full reviewed commit, and task-local graph revision, as well as the
reviewed parent and prerequisites in the immutable `handoff` record. The
decision and task together identify the approval and original scope. Build
must use that exact plan and treat later mutable task text as context.
Historical decisions and unbound local workflows retain their original
format. A graph revision change invalidates Build admission even if a later
edit restores the same memberships. Repair carries the existing handoff
forward with the exact current plan and linked PR subjects. A different
source or changed graph requires a new release after return to shaping.

An explicit split creates a directly human-shaped child at revision one in
Shaping and waiting for the user. The child records the original parent,
reviewed parent revision, actor, immutable child scope and exact shared
artifact version. Its own release still needs a current task-owned plan
artifact. Split creation and attachment commit together. Aggregate parents
remain available for planning and are excluded from implementation
admission. A dependency needs separate delivery evidence before dependent
work can start.

The task's Build decision version references the latest applicable release
or repair. An independent PR head change clears that reference. Appending a
plan version supersedes the released version even while its decision is
still referenced. Build starts and outcomes verify the current plan head
and authorization when they commit. Use Return to shaping
and a new release to authorize Build against the new subjects. A reported
Build failure consumes its current authorization and records any PR head
supplied by the failed run. A subsequent repair requires a new decision.
Decision history remains immutable throughout.

## Revisions and history

Every workflow mutation on an existing task takes the expected task revision. Accepted changes advance
that revision in the same bbolt transaction that publishes the workflow
audit event and any decision row. Plan-sensitive writes also compare the
artifact head and version rows in the write transaction. A changed task
or subject returns `ErrConflict`, a forbidden action returns
`ErrTransition`, and malformed input returns `ErrInvalid`. A plan
artifact that cannot be found under the requested task returns
`ErrNotFound`. Rejected operations leave the task, decision sequence, and
audit stream intact.

`GetTaskDecision` reads one exact decision version. `ListTaskDecisions`
pages from oldest to newest, using the same page limits as task history.
Pass back the task-scoped cursor to continue. Reads seek within the
committed decision sequence and reject gaps or corrupt rows on the
requested page. A recorded plan must identify a committed version owned by
the task. A recorded PR must match the task's permanent PR identity.
Earlier decisions can retain obsolete plan versions and PR heads, including
an empty PR subject before linking. A QA retry requires a PR and carries a
plan only for internal tasks. The final row of a stopped task must be a
Stop with its exact plan and PR. Stop can appear only in that position.

For the delegated credential scopes and operator confirmations, see
[project flows](flows.md).
