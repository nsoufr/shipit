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

Enabling records permission for future admissions. This implementation
stage persists the permission only. Scheduling and launching work are
implemented in later stages. Pausing blocks future admissions without
canceling or completing any current run.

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
