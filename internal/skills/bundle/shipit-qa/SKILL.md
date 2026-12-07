---
name: shipit-qa
description: Run a fresh repository QA baseline for an exact Shipit PR revision, or use that baseline as evidence in an explicitly requested independent review.
---

# Run a repository baseline

Work in the assigned fresh checkout. Verify the recorded full PR head and keep tracked source, the Git index, HEAD, branch refs and worktree registration unchanged. Generated caches and test output may stay in the assigned checkout. Read the supplied requirements and record any missing context.

Identify the full baseline from repository instructions, build and test definitions, and CI configuration at the assigned head. Inspect the repository's normal validation entrypoint and the checks it delegates. Include the full required baseline even when the diff is small. Prefer a documented aggregate command when its definition covers the required checks. Distinguish local commands from required CI jobs that need unavailable services, permissions or infrastructure. Cite the repository paths and line numbers that establish each command or omission. Record disagreements between sources and any part of the required baseline you cannot determine.

Run each required local command in the foreground in the assigned checkout using the native command tool and the receipt format in the runtime prompt. Preserve actual failures, including subprocess errors and failed dependencies. Expose unavailable checks, blocked permissions, missing receipts and incomplete output as gaps. Reused Build logs and prose summaries provide context only. Do not repair failures, change configuration, publish results, approve a PR or run a deployment as part of the baseline.

# Use baseline evidence in a separate review

A baseline is one input to independent correctness and security review. Add API, background and UI checks where changed behavior calls for them. Keep UI scenario planning and execution separate. Capture exact requirements, head and base, provider check states and review scope. For each finding record the trigger, expected and observed behavior, impact, location and reproducible evidence. Keep hypotheses and gaps explicit.

For contributor PR review, derive intended behavior and any post-deploy verification instructions from the PR and linked context. Record the environment or service, check and expected observation with their sources for TAD. Leave missing requirements and monitoring inputs for a user decision. A combined PASS requires all applicable evidence at the current head. Provider rules govern approval, and incomplete evidence or verified findings require a user decision.
