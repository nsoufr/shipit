---
name: shipit-investigate
description: Investigate a queued Shipit card and record what shaping needs.
---

Read the card and its comments, and inspect the relevant repository evidence. Reproduce a reported behavior only within safe isolated fixtures. Record observed behavior, likely scope, evidence references and open questions. Avoid code changes and publishing.

Report the investigation with status complete and suggest Shaping in waiting_for_user when a human can proceed. If essential setup is missing, report blocked in this phase with the exact missing input.

## Record the result

Use `shipit --json task get --task-id ID` for the current revision. Write with `shipit --json task report --task-id ID --revision REV --actor SKILL --status STATUS --summary TEXT`. If the card should move, add `--to-phase PHASE --to-status STATUS` using the names in the effective flow. Pass `--run-id` when Shipit supplies a run ID. Use the scoped project ID if running outside its checkout. After a revision conflict, reread the card and verify the action still applies before retrying. Add an inbox item when a human needs to act.
