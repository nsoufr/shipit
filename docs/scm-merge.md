# Explicit GitHub merge

> Historical reference. It describes records written by Shipit before project
> flows. No published release has this behavior or its setup commands.
> For current setup and actions, see [project flows](flows.md) and the
> [six-phase example](../examples/six-phase/README.md).

Run `shipit merge <task-or-pr> [--force]` inside the registered worktree. Use `--project-id` or `--repo` to select a project explicitly. A GitHub PR URL outside a worktree resolves through the unique registered binding for its repository.

Normal mode requires Shipit’s current QA PASS and a clear provider readiness and required-check preflight. A matching check that failed or is incomplete blocks normal preflight while GitHub still reports it. A PR URL without a task can be merged with `--force`. Its journal records the missing local QA gate and leaves the task list untouched. Force bypasses recorded local readiness gates only. A stopped task, active execution ownership, a changed local decision or a mismatched provider identity prevents dispatch.

Shipit uses the normal GitHub merge endpoint with the verified PR head SHA. GitHub still enforces permissions, peer review and branch rules. This endpoint supports direct merges of individual PRs. Stacked PRs and merge queues require a separate GitHub workflow. The configured provider credential must authenticate the bound GitHub user ID through the existing `/user` contract.

Each intent records the configured credential actor and the observed checks. A provider reply and an independently observed merge have separate evidence fields. GitHub may report the actual merger and merge time on a later read. Write timeouts, missing replies and restarts leave dispatched intents available for read-only reconciliation. A fresh invocation can retry a definitive rejection or a local block. Repeating an uncertain intent reports its journal outcome and does not send a second merge request.

Machine clients can use `shipit --json merge ...`. A durable block, rejection, uncertain outcome or conflict in merge evidence exits nonzero and includes the available receipt. Merge evidence leaves QA and deployment history separate.
