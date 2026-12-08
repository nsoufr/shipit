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



## Task39 accepted / Task40 active

Task35 is accepted at `45fd7db616390edb937c8d2c72422634a6c0e8f9`: accepted-script runtime delivery evidence, parent aggregates and production dependency proofs across admission/launch. One Astra and one separate Sol correction fixed historical provenance, late ancestors, explicit material gap accounting and same-task ownership/peer selection. Final15187/15187 statements,146sources,940actualmain,38smokes,gosec0/four inherited annotations,four platform inventories/two Darwin headers and76containers absent independently verified. All9 original inputs/9 named executions and4 reviewer containers verified. See Task35 in TODO and ignored `artifacts/validation/35/coordinator-acceptance.md`.

Task36 is accepted at `08fe278d179ddc06bbb3aebbf757dd9a6f91953e`: durable source-bound plans/windows and missed-window decisions, without execution/slots/observations or delivery mutation. Root15826/15826 statements,153sources,977actualmain,39smokes,gosec0/four,4platform inventories/2Darwinheaders and60containers absent. One Astra/one Sol correction preserves exact released artifacts after unapproved appends while explicit authority changes still fence prior work. See Task36 in TODO and ignored36/coordinator-acceptance.md.

Task37 is accepted at `b656e1bcbcec5bf8988dcaf24cc0dd3f673bc55e`: native TAD execution/results and deduplicated linked defects. One Astra/one separate Sol correction fixed stdout/stderr proof confusion, explicit empty checks and contradictory denial metadata. Root16,473/16,473 statements,157sources,988actualmain,40smokes,gosec0/four,4platforminventories/2Darwinheaders and89containers absent. Three original probes pass on exact frozen correction;14 helper hashes verified. See37/coordinator-acceptance.md. Preserve typed TAD claims for delivered Ship/waiting tasks, orphan claim fail-closed behavior, current authority/recovery, partial Claude evidence with global error gates, and unchanged delivery/throughput. Monitoring observations come from actual stdout, not diagnostics or model claims.

Task38 is accepted at `efd1582e26e1a19134b8148ea31e6af7546a5fd1`: bounded Todoist client and projection. One Astra/one Sol correction fixed creation identity aliases, nullable placement, section lifecycle presence and parent-completion projection. Root16,869/16,869 statements,162sources,988main,41smokes,gosec0/four,fourplatforminventories/twoDarwinheaders,70containers absent;16helper/187finalevidence hashes verified. Exact original four probes passed on frozen correction. See38/coordinator-acceptance.md and docs/todoist-tracking.md.

Accepted Task39 provides usable journal-backed Todoist activation/reconciliation/conflict decisions, with the transaction boundaries and source fences recorded in its acceptance evidence. Local domain authority stays transactional; remote metadata never grants workflow approval/delivery. Default representation for new managed independent children is flat Todoist items with explicit parent links and canonical local hierarchy; preserve existing native hierarchy until explicit reconciliation. The user explicitly confirmed this flat representation with recorded parent links and independent phases. No real Todoist/Kurumin migration before45; validation uses synthetic accounts and isolated roots. Keep internal tracking distinct from company project management.

Task37's initial corrected launcher failed the clean-tree precheck before Make because a simultaneous focused replay briefly created a temporary Compose file. Its failure remains recorded; exactly one actual full Make then passed. Finish focused replays before launching frozen prechecks in that checkout. Preserve the original and corrected gate receipts separately; reuse their successful evidence.

Task36's intermediate exact-coverage failure remains recorded (15825/15826 despite rounded100). The same correction agent added a genuine withdrawal/redelivery setup-gap regression in a successor with identical production. When altering tests, check global profile coverage before freezing, not only changed production files. Final fullgate passed; its separate read-only audit initially missed a copied historical archive and succeeded after byte-identical restoration with original failure preserved. Do not rerun successful fullgates for attestation-only omissions.

Retain Task35's explicit reviewed gap contract: legacy unclassified candidate bytes/history remain intact but require fresh classified acceptance before delivery confirmation. Actual later/different revisions are unsupported inclusion, not presumed delivered. No real user runtime, service, account or binary was updated by validation; native Mac remains required44.

Task35's original and intermediate fullgates failed and remain recorded. Same correction agent diagnosed runtime lock handoff, interrupted Build fixture state and QA marker publication before the passing final candidate. Runtime cleanup explicitly unlocks its own descriptor; tests preserve successor exclusivity after old duplicate close. Ordinary Build fixture proves private HEAD/index normalization; distinct forced interruption checks exact staged state/cache. QA publishes the complete marker atomically. Do not weaken these regressions or dismiss future failures as flakes. No second reviewer or additional correction agent was used.

Task32's retained fork-shared Store ownership regression was fixed by explicit own-flock unlock after database close; its historical CLI restart trigger remains unconfirmed. Its QA new-head restart fixture now pauses before exposing the head and preserves exact source/report/launch/capacity assertions. Keep those guarantees and do not dismiss future failures as flakes.

Always redirect detached validation launcher stdout/stderr to retained files: Task31's original wrapper returned120 after successful inner Make receipts when its final print hit closed inherited stdout. Preserve wrapper and inner results separately; do not rerun a successful full gate just to repeat attestations. An incomplete155s focused run was premature, not a demonstrated deadlock; inherited normal daemon tests took~195s and passed the full gates.

Task44's earlier concrete Build retained-cache fixture follow-up is covered by accepted Task35: exact Task30 diagnostic replay, ordinary normalization precondition and independent forced-interruption staged snapshot preservation. See `artifacts/validation/44/build-cleanup-recovery-preparation.md`. Original historical timing remains unverified. Preserve the tests; native Mac and other release validation remain required.

Task39 is accepted at `06a6840bd122f7fb58567fa2f6a60934c08a0dcd`. One Astra/one separate Sol correction fixed deferred deletion replay, independent-field adoption and restored-placement conflict recovery. Root verified18,498/18,498 statements,174 sources,1,029 actual main entries,42smokes,gosec0/four inherited annotations,four platform inventories,two Darwin headers and88 absent containers. All original probes pass unchanged on the frozen correction;21 helper and330 final evidence digests verified. See39/coordinator-acceptance.md. Preserve per-generation deferred identities, three-way content resolution, scoped conflict details, current decision fences and original first-attempt age. Do not confuse verified transport setup with execution enablement or remote workflow authority.

Task40 acceptance at the end of TODO controls persisted metrics. Read ignored40/metrics-preparation.md if useful, then propose definitions, persisted evidence/checkpoint and consistency boundaries before production edits. Reuse local authoritative facts for either tracking transport; preserve distinct implementation/parent/external-review populations, unique deployments, monitoring independence and honest historical gaps. Reports41 and TUI42–43 remain later. No new incident-management or capacity framework in40.
