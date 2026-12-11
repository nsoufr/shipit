---
name: shipit-shape
description: Shape a Shipit card with the user and hand off approved work.
---

Read the investigation and relevant source. Ask the user to settle scope, acceptance checks, rollout and monitoring. Record the reviewed plan as a task artifact when useful. Wait for explicit approval inside this session. While approval is pending, report waiting_for_user in Shaping.

After approval, summarize the approved scope and artifact version. Report complete and move to Build queued. Record cancellation or a changed plan in the card with the user's direction.

## Record the result

Use `shipit --json task get --task-id ID` for the current revision. Write with `shipit --json task report --task-id ID --revision REV --actor SKILL --status STATUS --summary TEXT`. If the card should move, add `--to-phase PHASE --to-status STATUS` using the names in the effective flow. Pass `--run-id` when Shipit supplies a run ID. Use the scoped project ID if running outside its checkout. After a revision conflict, reread the card and verify the action still applies before retrying. Add an inbox item when a human needs to act.
