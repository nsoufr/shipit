# Project execution control

Every registered project starts paused at revision 0. Reading this default
leaves the daemon's database untouched. The default carries no actor or
timestamp. Execution control lives in the daemon's local store and works
offline with any configured tracking backend.

```sh
shipit project execution get
shipit project execution enable --revision 0 --actor "Operator"
shipit project execution pause --revision 1 --actor "Operator"
```

Run the command from a repository or one of its linked worktrees to select
its project. Use `--repo DIR` or `--project-id ID` to select a project
explicitly. Put `--json` before `project` for a structured result containing
the project ID, state and revision. A result with a positive revision
also contains the last effective actor and update time.

Enable and pause require the current revision and an explicit actor label.
The label must contain non-whitespace UTF-8 text and fit within 256 bytes.
Shipit compares the expected revision before checking the requested state.
A stale revision returns a conflict. Asking for the current state at the
current revision preserves the previous actor and timestamp and adds no
event. This includes pausing the implicit default at revision 0.

The first effective change writes revision 1. Later changes increase the
revision by one and commit the state and its actor-stamped audit event in
the same transaction. The time is recorded in UTC and remains monotonic
when the clock moves backward.

Enabling permits future task reservations. Pausing blocks new reservations.
Existing claims remain available for explicit release.

If a mutation reports `uncertain_write`, read the current execution control
before attempting another write. The original mutation may have committed
before its reply was lost or rejected. Use the observed revision for any
new change. Shipit makes one attempt per requested mutation. A committed
result can also outlive a failed write to the CLI's output stream.

## Typed daemon API

`daemon.Client` provides `GetProjectExecution`, `EnableProjectExecution`
and `PauseProjectExecution`. They use the [local tracking envelope](daemon.md#project-and-task-api).

| Method | Required parameters |
| --- | --- |
| `project.execution.get` | `project_id` |
| `project.execution.enable` | `project_id`, `revision`, `actor` |
| `project.execution.pause` | `project_id`, `revision`, `actor` |

Replies use `project_id`, `state` and `revision`. An effective change
supplies the requested actor and the next revision. A same-state reply
keeps the requested revision and the last effective actor and timestamp,
when present.

## Internal execution reservations

The owning daemon can bind its validated configuration snapshot to the
local tracking store with `Local.Reservations`. The snapshot supplies the
effective project limit and the global limit. Defaults allow 20 active
task reservations per project with no global cap. A runtime using lower
limits blocks further admissions at the new limits. Existing claims remain
active until explicitly released. Callers use the owning daemon's policy
snapshot for admission.

`Reserve` takes a project, a task ID and the exact task revision. It
requires an explicitly enabled project and a queued, non-stopped local
task in that project. It commits a durable claim with an independent ID,
the reserved task revision, revision 1 and a UTC timestamp. A task can
have one active claim. Active claims occupy task slots across projects.
Waiting or queued tasks that have no claim and released claims occupy no
slots. These slots account for Shipit claims. They do not measure nested
agent sessions or a provider’s remaining capacity. Native handoffs hold
exclusive ownership of the matching recorded session, and the adapter
retains provider refusals or uncertain outcomes for recovery. Shipit has
no configurable nested-agent ceiling or cross-provider quota accounting.
A harness used for nested work must enforce its own limits.

A reservation allocates capacity. Selection, dependencies, workflow
authorization and process orchestration have their own checks. A claim
never authorizes Build or records a process start. The reservation ledger
works in the daemon's local store for every tracking backend.

`Release` requires the exact project, claim ID, lifecycle revision and an
actor. It commits revision 2 and release metadata and frees the slot.
The caller can release while paused, over capacity, or after the task
moves on. Repeating a release at revision 2 returns the stored result
without consulting the clock or appending an event. Stale revisions
conflict. Releasing an old claim cannot free a later claim. Release
records capacity relinquishment. Task results, delivery and process
liveness are separate concerns. Claims have no automatic expiry.

`ActiveForTask` resolves the active claim in project and task scope.
`List` reads bounded project pages of current claims and released history,
ordered by claim ID. Both work across reopen. The ledger validates
the metadata it reads. New reservations and effective releases validate
the active index and count before writing. Each effective mutation advances
a checked generation and atomically commits its claim, active ownership,
count and audit event. A global identity index keeps claim IDs unique
across projects and released history. Admission also compares the original task and
project control records in that transaction. Retry decisions belong to the
caller.

## Startup recovery

The daemon reconciles outstanding claims from local metadata before opening
its listening socket. It validates the active ledger in bounded pages and
checks each claim's canonical run record and claim lookup. A completed
disposition and its audit events commit together. An error stops startup
and preserves dispositions already committed for the next attempt.

A claim with no run or a prepared run receives a recovery receipt recording
that launch was never authorized. The same transaction releases its exact
claim, leaving workflow state and human decisions intact. Normal future
admission can reserve a new claim for eligible work.

An intended run receives a receipt recording uncertain process status and
one actionable interrupted-run inbox entry for its claim, run and task.
The claim keeps its slot pending trusted process reconciliation. Reading
or resolving the entry preserves both the receipt and the claim. Subsequent
startups reuse the entry, including its read and resolution state.

The internal `Local.GetRecoveryReceipt` reads one claim's receipt in its
project. Its UTC observation time records when startup evaluated the claim.
Reservation release timestamps keep their existing ledger ordering. The
process stop time remains unknown.

## Preliminary investigation

The daemon considers queued Backlog and Shaping tasks in enabled local
projects. Admission uses task priority and creation time, respects known
dependency proof and configured capacity, and checks enablement again before
launch. Set the `investigate` role with a supported provider. The project
needs a reachable canonical Git source from `shipit init`.
Configuration, provider availability and repository binding problems produce
project inbox entries. Eligible tasks remain queued while the prerequisites
are unavailable. The same outage keeps its inbox identity after an operator
resolves the entry. After a successful prerequisite check and operator
resolution, a later outage gets a new entry and the earlier resolution stays
in the inbox history.

The investigator records the requested model or native-default selection,
source commit and task revision,
then uses an owned detached Git worktree and the bundled investigation guidance.
Codex uses its native read-only sandbox. Claude Code uses restricted mode, the
Read, Glob and Grep built-ins and strict MCP configuration. Native provider
settings and managed integrations remain part of the local trust boundary.

The handoff inbox entry pins the original run and its preliminary evidence.
Follow its `shipit session open` command to continue the same conversation in
the original worktree. The completed batch frees its task slot. The user
chooses how to shape, plan, split and validate the work during that session.
Native session exit changes session history. Implementation requires a
separate explicit human release.

For a failed investigation with confirmed process termination or no launch,
review the evidence and use `shipit task decision return-to-shaping` with the
current task revision to request another attempt. The decision records the
specific failed investigation and must review a revision at or after its
failure. An interrupted run with uncertain process ownership retains its
claim and workspace. Inspect that run before proceeding. Its task can show
`shaping` and `failed` with the run as `investigation_failure`, but
return-to-shaping, split, release and repair are refused with
`investigation_unconfirmed` because a new attempt could run beside a live
process. After confirming that the process no longer exists, the operator
records `shipit task decision release-claim` for that run with a note. It
releases the claim, resolves or requires the resolved `interrupted_run`
entry, retains the owned workspace and moves the task to
`shaping`/`waiting_for_user` in one transaction, after an automatic check
for processes in the workspace (see [CLI](cli.md#releasing-an-interrupted-investigations-claim)).
Startup recovery and harness readers accept a claim released by that
recorded decision. A record that is not a published, unretried failure
reached by the task's revisions returns `investigation_mismatch`. On restart, the
daemon verifies the pinned report before
reusing it for an unpublished handoff. Native selection requires the committed
task transition, evidence references and handoff inbox entry. Later task
decisions can leave the original conversation available in its owned workspace.
