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

Enabling permits the flow’s configured automation. Pausing blocks future
launches and stops running phase scripts and watchers.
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

The daemon commits a durable claim before preparing each managed skill run.
Its phase counts toward that phase's concurrency until release, including
when the card moves or project execution pauses. A card has at most one
active claim. A scripted phase can also reserve a slot for an invocation
without a card. A claim has an independent ID, revision and timestamp.
Admission checks the active index, phase limit, current project and flow
state, and the card's dependencies when present.

The run and claim remain available in local history after release, and a
finished run with a recorded harness session stays listed on its task as a
released run. While a session that
[reopened a run](harness-execution.md#reopening-an-ended-run) is open, no run of its
card is admitted. Claims account for Shipit
runs, and harnesses enforce their own capacity for nested agent sessions.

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
startups reuse the entry, including its read and resolution state. The
operator can release a card-bound claim after checking process ownership.
See [interrupted claim release](cli.md#releasing-an-interrupted-runs-claim).

The internal `Local.GetRecoveryReceipt` reads one claim's receipt in its
project. Its UTC observation time records when startup evaluated the claim.
Reservation release timestamps keep their existing ledger ordering. The
process stop time remains unknown.

## Phase execution

An enabled project permits its declared watchers and autopilot work. Each
phase has its own autopilot switch and concurrency. Choose and review the
effective flow before enabling a phase. See [project flows](flows.md).
