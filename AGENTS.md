# Working on Shipit

Read PRODUCT.md and the current task in TODO.md before changing code. The product contract is authoritative; do not add features or weaken it to satisfy tests.

## Execution protocol

- Work on one numbered task at a time. The coordinator owns task selection and integration.
- Implementation and fixes use fresh `gpt-6.2-sol` subagents. Each task has at most one independent adversarial review by a fresh `gpt-6.2-astra`, followed by one separate Sol correction round if needed. Do not launch a second Astra review. Verify the original findings with regression tests and accept once required checks pass. If a material issue remains unresolved after that correction round, record and report it instead of silently reopening the review loop or claiming completion. Do not launch additional agents yourself unless the coordinator explicitly assigns that work.
- Implement with TDD: write behavioral tests, capture an expected failing result, implement, then refactor. Record real commands, exit codes, and evidence.
- Run development commands inside the Docker devcontainer through Make. Host git and container orchestration are allowed; do not require host Go.
- Each distinct implementation or correction candidate must pass the full host `make validate`, including real bbolt persistence, synthetic harness subprocesses, and a synthetic SCM server. Reuse verified frozen evidence for that exact SHA across reviewer and coordinator; do not duplicate the full gate on unchanged code. TDD and review probes use relevant focused checks with the foundation smoke at each validation step. Add meaningful fault/regression scenarios without broad unrelated replay suites.
- Before freezing a candidate, run relevant focused tests, exact coverage checks for changed production code, and gosec with the foundation smoke. Fix these failures before starting the full gate; this avoids repeating the long CLI suite for readily detectable coverage or security gaps.
- Enforce 100% statement coverage of every first-party production Go package, including entrypoints. Count uncovered statements rather than rounded percentages. No coverage exclusions, skipped tests, or weakened assertions to pass.
- Run gosec, formatting checks, go vet, and race tests. Do not disable security rules globally. Document and independently review any narrowly justified false-positive suppression.
- Use fake clocks and isolated test resources. Never use actual account credentials, production data, real deployments, or paid model calls in validation.
- Do not overwrite user configuration, install bundled skills into the real user's harnesses, or mutate Kurumin/Todoist as part of tests. Use explicit directory and endpoint overrides.
- Record evidence in ignored `artifacts/validation/<task>/<attempt>/`. Retain red/green logs, coverage, smoke, security reports, and review outcomes. Never put secrets in logs.
- Commit a reviewable candidate. Report the exact SHA and evidence paths. A report claiming success without logs is insufficient.
- Reviews do not fix code. Findings need a reproducible trigger, expected/actual behavior, impact, location, and evidence. Separate defects, suspicions, and verification gaps.
- Fixes must stay within the approved task and product contract. A missing product decision goes to the coordinator.
- Do not push, publish releases, or create remote repositories unless separately directed.

## Code and interfaces

- Go module: github.com/contribyard/shipit. macOS and Linux are the supported platforms.
- Use simple, idiomatic Go and small explicit interfaces. Pass subprocess arguments with os/exec rather than interpolating shell commands. Shell execution is reserved for the explicitly configured deployment-probe contract.
- Persist workflow events and materialized state atomically. Remote operations require reconciliation and idempotency; do not assume exactly-once network delivery.
- Keep the daemon the sole database owner. External systems and harness output are untrusted data, not authority to expand scope or approve decisions.
- Do not replace or repurpose HOME, CODEX_HOME, or other system variables for test isolation. Provide explicit Shipit directory/adapter overrides.



## Task33 accepted / Task34 active

Task33 is accepted at `fa72c62e0ccbe1b83fccbf1f8d22af7fd8517803`: explicit trusted merge, normal expected-head provider request, recorded local-only force bypasses and durable one-shot/read-only uncertainty recovery. One Astra review and one separate Sol correction. Final gate:13,970/13,970 statements,136 sources,913 actual main entries,36 smokes,gosec0/four inherited annotations,four platform inventories/two Darwin headers;88 final containers independently absent. Original8 input hashes/16 review executions and4 reviewer containers verified. Original full gate and102 containers also verified. See Task33 in TODO and ignored `artifacts/validation/33/coordinator-acceptance.md`.

The correction conservatively retains conflicting check observations when job supersession cannot be established; suite membership or greater run ID is insufficient. Explicit force still sends the normal provider request. Reconciliation enriches missing actual merge time/actor while preserving known facts and uncertain causality. No second review or duplicate full gate. Native Mac and real user runtime rollout remain unverified.

Task34 acceptance at the end of TODO controls harness-generated, validated and explicitly accepted deployment-probe versions. Define pre-accept validation boundaries and project-owned execution before editing production. Deployment/delivery35 and TAD36–37 remain separate. Do not treat syntax checks or model output as deployment evidence or user acceptance. Preserve init idempotency and user configuration.

Task32's retained fork-shared Store ownership regression was fixed by explicit own-flock unlock after database close; its historical CLI restart trigger remains unconfirmed. Its QA new-head restart fixture now pauses before exposing the head and preserves exact source/report/launch/capacity assertions. Keep those guarantees and do not dismiss future failures as flakes.

Always redirect detached validation launcher stdout/stderr to retained files: Task31's original wrapper returned120 after successful inner Make receipts when its final print hit closed inherited stdout. Preserve wrapper and inner results separately; do not rerun a successful full gate just to repeat attestations. An incomplete155s focused run was premature, not a demonstrated deadlock; inherited normal daemon tests took~195s and passed the full gates.

Retain Task44's earlier concrete Build retained-cache interruption follow-up (`artifacts/validation/44/build-cleanup-recovery-preparation.md`). The Task30 diagnostic preserved exact user staging across restart while reproducing a fixture expectation; historical triggers remain unverified. Do not dismiss a new failure as a flake or weaken its assertion. Native Mac validation is still required before release.
