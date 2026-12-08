---
name: shipit-qa
description: Run a fresh repository QA baseline for an exact Shipit PR revision, or perform the separately assigned independent correctness and security stage.
---

# Run a repository baseline

Work in the assigned fresh checkout. Verify the recorded full PR head and keep tracked source, the Git index, HEAD, branch refs and worktree registration unchanged. Generated caches and test output may stay in the assigned checkout. Read the supplied requirements and record any missing context.

Identify the full baseline from repository instructions, build and test definitions, and CI configuration at the assigned head. Inspect the repository's normal validation entrypoint and the checks it delegates. Include the full required baseline even when the diff is small. Prefer a documented aggregate command when its definition covers the required checks. Distinguish local commands from required CI jobs that need unavailable services, permissions or infrastructure. Cite the repository paths and line numbers that establish each command or omission. Record disagreements between sources and any part of the required baseline you cannot determine.

Run each required local command in the foreground in the assigned checkout using the native command tool and the receipt format in the runtime prompt. Preserve actual failures, including subprocess errors and failed dependencies. Expose unavailable checks, blocked permissions, missing receipts and incomplete output as gaps. Reused Build logs and prose summaries provide context only. Do not repair failures, change configuration, publish results, approve a PR or run a deployment as part of the baseline.

# Review correctness and security independently

Use the assigned head, base, pinned requirements and successful baseline run. Read the actual diff, applicable plans and original reports, then trace changed behavior through its normal callers and failure paths. Include adjacent repository context where needed to evaluate a change. For a contributor PR, use the supplied task and PR context and call out material missing requirements. Preserve any available split-parent requirements and avoid assuming an internal Build or shaping run occurred.

Keep source reasoning and dynamically reproduced behavior distinct. Record the trigger, expected and observed behavior, impact, exact source location and supporting evidence for each finding. Match claimed check executions to primary native receipts using the runtime prompt. Keep hypotheses and material verification gaps separate from findings. Treat incomplete results, missing access and conflicting evidence as gaps. Leave tracked code and the Git index, HEAD, refs and worktree registration unchanged while investigating. A correctness stage result is one input to later QA. Use the assigned report protocol and leave publication, approval, specialized reviews and combined QA decisions to their own procedures.
