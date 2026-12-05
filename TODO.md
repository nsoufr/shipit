# Shipit implementation backlog

Each task follows Sol implementation with TDD → fresh Astra adversarial review → separate Sol fixes → fresh Astra review, repeating until clean. Every validation includes full tests, exact 100% coverage, gosec, race checks, and real-NoSQL/synthetic-harness/synthetic-SCM smoke. The coordinator validates and integrates the reviewed revision before advancing. See PRODUCT.md and AGENTS.md.

States: pending, implementing, reviewing, fixing, accepted, blocked. Evidence and accepted commit are recorded below each task as work proceeds.

| ID | State | Atomic outcome |
|---|---|---|
| 01 | accepted | Reproducible devcontainer/Make environment, minimal executable, real NoSQL + synthetic harness/SCM smoke, exact coverage and gosec gates |
| 02 | implementing | User-scoped configuration/project identity, linked-worktree resolution, explicit path overrides |
| 03 | pending | Durable records/events, atomic transactions, restart, schema upgrades, backup/restore |
| 04 | pending | Local projects/tasks CRUD, priorities, labels, stable IDs and pagination |
| 05 | pending | Comments and versioned artifacts with provenance |
| 06 | pending | Parent/child tasks and acyclic dependencies |
| 07 | pending | Phase/status transition and versioned human-decision rules |
| 08 | pending | Sole database-owning daemon and restricted local API |
| 09 | pending | Human/JSON task and project CLI commands |
| 10 | pending | Linux user-service lifecycle |
| 11 | pending | macOS launchd user-service lifecycle |
| 12 | pending | Actionable inbox, read vs resolved semantics |
| 13 | pending | Task claims, eligibility, priority and concurrency limits |
| 14 | pending | Interrupted scheduler/run recovery without duplicate launches |
| 15 | pending | Owned worktrees and isolated resource leases |
| 16 | pending | Harness process/event/result/continuation contracts |
| 17 | pending | Codex harness adapter |
| 18 | pending | Claude Code harness adapter |
| 19 | pending | Native-session handoff and exclusive continuation |
| 20 | pending | Versioned skill packaging/installation with conflict preservation |
| 21 | pending | Repository onboarding through shipit init |
| 22 | pending | Preliminary investigation and human-led shaping handoff |
| 23 | pending | Human plan release, splitting, dependency and implementation handoff |
| 24 | pending | GitHub PR/check/review/merge-state observation |
| 25 | pending | Revision-aware SCM publication primitives for skills |
| 26 | pending | Build skill and scoped draft-PR/evidence outcome |
| 27 | pending | Fresh full QA baseline procedure |
| 28 | pending | Independent QA correctness/security review |
| 29 | pending | Applicable separate UI/API/background review procedures |
| 30 | pending | QA verdict integration and user-directed recovery |
| 31 | pending | External PR intake through shipit pr-review |
| 32 | pending | PR head changes, coalesced re-review and external merges |
| 33 | pending | Explicit merge and local-only force behavior |
| 34 | pending | Harness-generated accepted deployment probe |
| 35 | pending | Deterministic deployment observation and delivery event |
| 36 | pending | Durable TAD scheduling and missed-window decisions |
| 37 | pending | TAD execution, evidence, deduplicated defects and inbox |
| 38 | pending | Todoist tracking operations and projection |
| 39 | pending | Todoist reconciliation, conflicts and idempotent remote writes |
| 40 | pending | Persisted flow/delivery metrics with correct counting |
| 41 | pending | Daily on-demand and scheduled inbox reports |
| 42 | pending | Phase-tab kanban TUI, metrics, keyboard and resizing |
| 43 | pending | TUI evidence, inbox actions and native-session return |
| 44 | pending | Packaging, native-platform validation and full workflow recovery |
| 45 | pending | One-time Kurumin Todoist cutover and reconciliation |

## Task 01

Acceptance: a pinned Docker development environment runs all Make targets without host Go; the first-party executable has a meaningful tested CLI boundary; smoke exercises a real temporary bbolt database, a synthetic harness subprocess and a synthetic SCM HTTP server; all gates enforce their outcomes and record real evidence. Initial infrastructure smoke is not claimed as full product E2E. No future workflow implementations belong in this task.

- First candidate: `eede68de6fb90085fd67afbade82b5226778d5b6` (Sol). TDD RED and complete GREEN captured under the task-01 worktree's `artifacts/validation/01/build/`.
- Astra review 1: FINDINGS. Supported-platform coverage omission; dev/shell lifecycle; direct Compose worktree identity collision; linked Git visibility; developer-shell network isolation. Evidence: review-01 worktree `artifacts/validation/01/review1/review.md`.
- Separate Sol fixes: `c6c4474`, followed by `9e3ba1f` for missing Dev Containers workspace labels reproduced by Astra review 2. RED/GREEN evidence: task-01 `artifacts/validation/01/fix1/report.md`.
- Fresh Astra review 3: PASS at `9e3ba1faa5e2284a7026eea03d39b5a9bd0140cc`. All six findings resolved; full validation, 13/13 production statements, zero gosec findings/suppressions, real smoke. Evidence: review-01c `artifacts/validation/01/review3/review.md`.
- Coordinator acceptance: complete `make validate` exit 0 on the same SHA; task-01 `artifacts/validation/01/coordinator/validate.log`. Integrated without production changes. Native macOS/editor GUI validation remains Task 44.

## Task 02

Acceptance: resolve user-scoped config/data locations using explicit overrides then XDG then home defaults; validate configuration and defaults (local backend, per-project concurrency 20, global limit unlimited, role overrides); derive consistent repository identity from normal and linked worktree paths without writing setup into the repo. Cover invalid configuration, filesystem/command errors, paths with spaces, missing Git, and secret-safe diagnostics. No daemon, task database, installers or onboarding workflow yet. Extend smoke with configuration/project resolution while preserving the real bbolt/harness/SCM scenario.

