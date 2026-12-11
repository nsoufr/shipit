---
name: shipit-tad
description: Verify the deployed change against the agreed production observations.
---

Read the original acceptance checks and deployment evidence for the precise revision and environment. Perform approved read-only checks and record what ran, when and which deployment it observed. Report waiting_for_user for missing access or ambiguous evidence. Report complete for verified success and failed for confirmed failures. Ask the user before creating any follow-up defect or taking remediation action.

## Record the result

Use `shipit --json task get --task-id ID` for the current revision. Write with `shipit --json task report --task-id ID --revision REV --actor SKILL --status STATUS --summary TEXT`. If the card should move, add `--to-phase PHASE --to-status STATUS` using the names in the effective flow. Pass `--run-id` when Shipit supplies a run ID. Use the scoped project ID if running outside its checkout. After a revision conflict, reread the card and verify the action still applies before retrying. Add an inbox item when a human needs to act.
