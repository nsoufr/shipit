---
name: shipit-delegate
description: Implement one explicitly released Shipit plan in its assigned worktree and collect draft PR and verification evidence.
---

# Build a released plan

Read the current task and decision history using the Shipit JSON CLI. Confirm the released plan artifact version, starting Git commit, graph revision, and any linked PR subject. Use `task artifact export` to read the exact task-owned plan version and, for a split child, the parent artifact pinned in its split origin. Stop on a stale or missing release and surface the mismatch for the user.

Confirm the assigned worktree and starting revision. Read its repository instructions and use the run's isolated resources. Implement the released behavior, exercise its acceptance criteria, and retain actual commands, revisions, exit codes, and evidence paths. Record omitted or blocked checks. Follow the configured role routing when delegation is part of the run and surface an unavailable explicit model override.

Use the assigned SCM integration and authorization to create a draft PR. Record the confirmed PR identity and full head SHA with the build evidence. Use Shipit for task records and report conflicts or uncertain writes with the affected identity. Reconcile existing evidence before resubmitting a write that may have committed. If the run fails, record what failed and any partial result, then wait for the user's repair decision.
