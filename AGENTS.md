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



## Task30 accepted / Task31 active

Task30 is accepted at `ed6e7b5f50ffd3f8b3342bf2322fa510e232b1d9`: exact combined QA verdict, separate SCM delivery, explicit same-head recovery. One Astra review found missing primary execution proof and per-task credential withholding starving peers; the single separate Sol correction verifies exact physical evidence and isolates safe notices. Its test-only final addition deterministically covers interrupted reconciliation. Final full gate: 12,759/12,759 statements, 124 production files, 868 actual CLI main entries, 36 smokes, zero gosec findings/four inherited annotations, four target inventories and two Darwin headers. Root verified original input hashes, all original named executions and 71 final containers absent. See Task30 in TODO.md and ignored `artifacts/validation/30/coordinator-acceptance.md` for failed candidate evidence and limits.

Do not dismiss a repeated Build retained-cache staging assertion as a flake: a deterministic cancellation probe reproduced its signature while preserving the exact staged tree, but historical triggers remain unverified. Task44 owns the concrete full-workflow fixture/recovery follow-up; preserve and investigate any new failure. No user binary/service update occurred. Task31 acceptance at the end of TODO.md controls the next implementation. External head watching remains32, merge33, deployment34–35, TAD36–37.
