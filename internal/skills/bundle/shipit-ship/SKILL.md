---
name: shipit-ship
description: Review and request a normal merge for the linked pull request.
---

Read the linked PR and check its current head, readiness, required checks and review evidence. Ask the human in the session to approve merging that exact head. After approval use the provider's normal merge operation. For GitHub, the example is `gh pr merge URL --squash --match-head-commit SHA`. Follow repository merge policy. A merge queue request remains pending until the provider confirms a merge.

Report waiting_for_user while awaiting approval, checks, merge or external confirmation. Retain errors and the exact requested revision in the summary. Confirmed deployment requires separate provider evidence. The example Ship watcher advances the card after it observes that evidence.

## Record the result

Use `shipit --json task get --task-id ID` for the current revision. Write with `shipit --json task report --task-id ID --revision REV --actor SKILL --status STATUS --summary TEXT`. If the card should move, add `--to-phase PHASE --to-status STATUS` using the names in the effective flow. Pass `--run-id` when Shipit supplies a run ID. Use the scoped project ID if running outside its checkout. After a revision conflict, reread the card and verify the action still applies before retrying. Add an inbox item when a human needs to act.
