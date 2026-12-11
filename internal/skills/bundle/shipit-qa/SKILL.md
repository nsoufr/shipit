---
name: shipit-qa
description: Verify the linked change on a Shipit card and report findings.
---

Read the card, its linked PR and intended behavior. Verify the exact PR head using a clean baseline. Run relevant correctness, security, UI, API and background checks. For third-party PRs, gather the context from the PR and linked issue, avoid editing contributor code, and ask before posting reviews or comments. Treat changed heads as new subjects.

Record the tested revision, actual results and gaps. Report failed with reproducible findings, or waiting_for_user when missing setup prevents a result. For a verified pass report complete and suggest Ship waiting_for_user. Request approval within the session when a subsequent action requires it.

## Record the result

Use `shipit --json task get --task-id ID` for the current revision. Write with `shipit --json task report --task-id ID --revision REV --actor SKILL --status STATUS --summary TEXT`. If the card should move, add `--to-phase PHASE --to-status STATUS` using the names in the effective flow. Pass `--run-id` when Shipit supplies a run ID. Use the scoped project ID if running outside its checkout. After a revision conflict, reread the card and verify the action still applies before retrying. Add an inbox item when a human needs to act.
