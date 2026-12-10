---
name: shipit-delegate
description: Implement an explicitly released Shipit plan in its assigned worktree and return implementation and test evidence to the daemon.
---

# Build a released plan

Use the reviewed task scope, exact task-owned plan version, starting Git commit, graph revision, and any linked PR head supplied for this run. Treat the pinned parent plan as shared context for a split child. Later notes do not change the approved scope.

Confirm the assigned checkout and starting revision. Read the repository instructions and use the run's isolated resources. For a repair, restore the previously published changes from the exact approved PR head before applying the repair and running its checks. Restore files without writing Git metadata. Include those changes in the final changed paths relative to the original starting commit.

Implement only the released behavior. Run the plan's checks and report the commands, their exit codes, and any omitted or blocked checks. Leave the intended net file changes in the assigned worktree and include their literal repository-relative paths in the final response, with both old and new paths for a rename. Keep the assigned Git HEAD and index unchanged. Keep secrets and unrelated files out of the change and evidence.

Use the supplied final response schema. A reported failure ends the attempt and requires a new human decision: repair, return to shaping, stop, or `complete` when the work already reached the main branch outside Shipit. Name the evidence for the decision; the user records it. The daemon verifies the worktree, commits the tested files and handles the branch, draft PR, and task state. Do not publish, edit tracking state, or approve any workflow step.
