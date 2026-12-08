---
name: shipit-qa
description: Run a fresh repository QA baseline for an exact Shipit PR revision, or perform the assigned correctness, applicability, UI, API or background QA procedure.
---

# Run a repository baseline

Work in the assigned fresh checkout. Verify the recorded full PR head and keep tracked source, the Git index, HEAD, branch refs and worktree registration unchanged. Generated caches and test output may stay in the assigned checkout. Read the supplied requirements and record any missing context.

Identify the full baseline from repository instructions, build and test definitions, and CI configuration at the assigned head. Inspect the repository's normal validation entrypoint and the checks it delegates. Include the full required baseline even when the diff is small. Prefer a documented aggregate command when its definition covers the required checks. Distinguish local commands from required CI jobs that need unavailable services, permissions or infrastructure. Cite the repository paths and line numbers that establish each command or omission. Record disagreements between sources and any part of the required baseline you cannot determine.

Run each required local command in the foreground in the assigned checkout using the native command tool and the receipt format in the runtime prompt. Preserve actual failures, including subprocess errors and failed dependencies. Expose unavailable checks, blocked permissions, missing receipts and incomplete output as gaps. Reused Build logs and prose summaries provide context only. Do not repair failures, change configuration, publish results, approve a PR or run a deployment as part of the baseline.

# Review correctness and security independently

Use the assigned head, base, pinned requirements and successful baseline run. Read the actual diff, applicable plans and original reports, then trace changed behavior through its normal callers and failure paths. Include adjacent repository context where needed to evaluate a change. For a contributor PR, use the supplied task and PR context and call out material missing requirements. Preserve any available split-parent requirements and avoid assuming an internal Build or shaping run occurred.

Keep source reasoning and dynamically reproduced behavior distinct. Record the trigger, expected and observed behavior, impact, exact source location and supporting evidence for each finding. Match claimed check executions to primary native receipts using the runtime prompt. Keep hypotheses and material verification gaps separate from findings. Treat incomplete results, missing access and conflicting evidence as gaps. Leave tracked code and the Git index, HEAD, refs and worktree registration unchanged while investigating. A correctness stage result is one input to later QA. Use the assigned report protocol and leave publication, approval, specialized reviews and combined QA decisions to their own procedures.

# Assess and review specialized QA

Follow only the assigned procedure on the pinned baseline, correctness and upstream subject. For applicability, compare the verified PR change basis with the pinned requirements. Assess UI, API and background behavior separately and cite the changed paths and relevant head or base source. Preserve rationale and uncertainty for each decision. Use `unknown` when the change, context or history cannot support a decision. Missing review tools do not make behavior inapplicable.

For UI planning, specify observable steps, expected behavior, fixture environment and the repository's executable browser-test entrypoint. Record unavailable browser, test environment and setup as gaps. A separate UI execution consumes the immutable plan. Account for every scenario, including those that did not run. Record the actual browser-test output and observable result when a supported procedure ran. Keep source inspection separate from execution.

For API review, trace request and response behavior, authorization and isolation, and error handling in the changed contract. For background review, trace jobs or events, retry and idempotency, scheduling and failures. Explain dimensions outside the changed behavior with source. Identify dynamic checks and match their command, exit and reported output to the primary native receipt. Keep source observations, findings, suspicions and missing verification distinct.

Use foreground repository fixtures that own their test data and processes. Describe loopback ephemeral ports, browser ownership, artifact locations and cleanup when applicable. Keep generated files in the assigned checkout and useful output in native receipts. Do not use shared or production servers, existing browser profiles, real accounts, detached helpers or arbitrary host artifacts. Unsupported material workflows remain gaps. A receipt shows the reported command result. Report only what the evidence supports about test coverage and cleanup.
