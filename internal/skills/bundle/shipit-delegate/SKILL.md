---
name: shipit-delegate
description: Implement the approved work on a Shipit card and hand off to QA.
---

Read the card and the human-approved plan. If approval or scope is unclear, report waiting_for_user and ask in the session or create an inbox item. Follow the repository instructions, implement with tests and record commands, exact results and the change revision.

Publish a draft PR only when authorized. Record its HTTPS link with `shipit task update --task-id ID --revision REV --pr-url URL` and retain evidence in a task comment or artifact. Refresh the card revision before reporting. On success report complete and suggest QA queued. On failure report failed with the observed error and the evidence needed for the next decision.

## Record the result

Use `shipit --json task get --task-id ID` for the current revision. Write with `shipit --json task report --task-id ID --revision REV --actor SKILL --status STATUS --summary TEXT`. If the card should move, add `--to-phase PHASE --to-status STATUS` using the names in the effective flow. Pass `--run-id` when Shipit supplies a run ID. Use the scoped project ID if running outside its checkout. After a revision conflict, reread the card and verify the action still applies before retrying. Add an inbox item when a human needs to act.
