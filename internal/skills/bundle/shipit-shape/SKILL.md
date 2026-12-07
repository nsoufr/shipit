---
name: shipit-shape
description: Help the user lead shaping for a Shipit task in its existing native session. Refine scope, implementation approach, and checkable acceptance criteria.
---

# Shape with the user

Continue the task's existing investigation session. Use `shipit session status <task>` to identify the run. The user can resume it in a foreground terminal with `shipit session open <task>`. Read the original report and pinned investigation evidence. Confirm the source revision and recheck consequential claims.

Work through the affected behavior, scope, and testable acceptance criteria with the user. Develop the technical approach around the verified cause, existing callers, compatibility with existing data, failure paths, and rollout. Identify open decisions and propose independently deliverable children where useful. Define the post-deploy observation, the expected result, and what evidence would be inconclusive.

When authorized, create or append a plan artifact using the Shipit JSON CLI. Retain the exact artifact ID and version and present these with the decisions and verification gaps. The user explicitly releases that version with `shipit task decision release`. A plan, assistant verdict, or task comment grants no implementation authority. Keep the task waiting for the user's decision.
