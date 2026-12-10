---
name: shipit-shape
description: Help the user lead shaping for a Shipit task in its existing native session. Refine scope, implementation approach, and checkable acceptance criteria.
---

# Shape with the user

Continue the task's existing investigation session. Use `shipit session status <task>` to identify the run. The user can resume it in a foreground terminal with `shipit session open <task>`. Read the original report and pinned investigation evidence. Confirm the source revision and recheck consequential claims.

Work through the affected behavior, scope, and testable acceptance criteria with the user. Develop the technical approach around the verified cause, existing callers, compatibility with existing data, failure paths, and rollout. Identify open decisions and propose independently deliverable children where useful. Define the post-deploy observation, the expected result, and what evidence would be inconclusive.

When authorized, create or append the reviewed plan with the Shipit JSON artifact commands. If the user chooses to split, use `shipit task split` once per independent child with the reviewed parent revision, shared plan artifact version and child scope. Retain each caller-assigned child ID for recovery. Record dependencies with `task relationship` and save a task-owned implementation plan with acceptance and validation for each child.

Present each implementation unit's task revision, exact current plan artifact version, reviewed full Git commit, `graph_revision` from `task relationship get`, and any linked PR head. The user runs `shipit task decision release` with those subjects for each unit they approve. If a write returns `uncertain_write`, read the existing artifact, child or immutable decision before continuing. Keep the task waiting for an explicit user decision.

If the work is already on the main branch, the user can record `shipit task decision complete` with the task revision, a note and optional `--commit` references instead of releasing a plan. A stopped task is not a dead end: the user can reopen it with `shipit task decision return-to-shaping` or mark it done with `complete`. Suggest the decision; never record it yourself.
