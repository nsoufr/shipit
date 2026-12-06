# Shipit implementation backlog

Each task follows Sol implementation with TDD → fresh Astra adversarial review → separate Sol fixes → fresh Astra review, repeating until clean. Every validation includes full tests, exact 100% coverage, gosec, race checks, and real-NoSQL/synthetic-harness/synthetic-SCM smoke. The coordinator validates and integrates the reviewed revision before advancing. See PRODUCT.md and AGENTS.md.

States: pending, implementing, reviewing, fixing, accepted, blocked. Evidence and accepted commit are recorded below each task as work proceeds.

| ID | State | Atomic outcome |
|---|---|---|
| 01 | accepted | Reproducible devcontainer/Make environment, minimal executable, real NoSQL + synthetic harness/SCM smoke, exact coverage and gosec gates |
| 02 | accepted | User-scoped configuration/project identity, linked-worktree resolution, explicit path overrides |
| 03 | accepted | Durable records/events, atomic transactions, restart, schema upgrades, backup/restore |
| 04 | accepted | Local projects/tasks CRUD, priorities, labels, stable IDs and pagination |
| 05 | accepted | Comments and versioned artifacts with provenance |
| 06 | accepted | Parent/child tasks and acyclic dependencies |
| 07 | accepted | Phase/status transition and versioned human-decision rules |
| 08 | accepted | Sole database-owning daemon and restricted local API |
| 09 | implementing | Human/JSON task and project CLI commands (atomic units below) |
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

- Sol candidate `9ea73ec`: full validation passed at 140/140 statements, no gosec issues/suppressions; evidence task-02 `artifacts/validation/02/build/`.
- Astra review 1: FINDINGS, two configuration-path defects. Symlink followed by `/..` selects wrong directories; a dangling ancestor link silently activates defaults. Reproductions and evidence: review-02 `artifacts/validation/02/review1/review.md`. Separate Sol fix requested.
- Sol fix 1 `1dcde68`: both original findings resolved, 150/150 statements, one narrowly documented G304 suppression. Astra review 2 accepted that suppression but found relative repository discovery selecting the logical instead of physical sibling from a symlinked shell working directory. Evidence: review-02b `artifacts/validation/02/review2/review.md`. Separate Sol fix 2 requested.
- Sol fix 2 `fc48aca`: prior six probes passed, full validation 154/154. Astra review 3 found one low-severity filesystem-error defect: discovery canonicalizes `locked/..` past a real directory-search permission error. Evidence: review-02c `artifacts/validation/02/review3/review.md`. Separate Sol fix 3 requested.
- Sol fix 3 `68c8d3c`: preserved raw path traversal errors; seven prior probes passed. Fresh Astra review 4 PASS at `68c8d3c96d3f60a6fcc52111faa86944d9b3b5e7`; all four defects resolved, 155/155 statements, zero gosec findings and one explicitly reviewed read-only config G304 suppression. Evidence: review-02d `artifacts/validation/02/review4/review.md`.
- Coordinator accepted the same SHA after full validation: task-02 `artifacts/validation/02/coordinator-final/validate.log`. Integrated without production changes.

## Task 03

Acceptance: introduce the real bbolt-backed persistence layer for namespaced records and ordered events; record changes and their associated events commit or roll back together, persist across reopen, and return independent copies. Version the schema, upgrade transactionally, reject incompatible/corrupt versions without destructive initialization. Provide consistent backup and validated restore with no partial replacement on failure. Exercise real disk/database behavior, closure/lock/error paths, failed transactions and recovery; preserve secret-safe errors and owned-file permissions. Keep task/project business CRUD and daemon APIs for their later tasks. Extend a smoke scenario through the production store while keeping the original foundational trio independently runnable.

- Sol candidate `e8e3440`: full validation 475/475, real disk fault and store smokes, no new gosec suppressions. Evidence task-03 `artifacts/validation/03/build/report.md`.
- Astra review 1 FINDINGS: P1 truncated backup accepted by Open/Restore and replaces healthy DB, then Backup fails EOF; P2 redundant post-rename staging cleanup can return ordinary EIO despite successful publication. Evidence: review-03 `artifacts/validation/03/review1/review.md`. Separate Sol fixes requested.
- Sol fix `515f7c3` committed, but agent turn ended with an automated safety flag before its final report. Its earlier full run had 1 uncovered statement; regression probes passed. Coordinator independently validated the final exact commit: full `make validate` exit 0, 479/479 statements. Evidence: task-03 `artifacts/validation/03/coordinator-fix/`. Fresh Astra re-review requested; task remains unaccepted.
- Fresh Astra review 2 PASS at `515f7c3d9ff649247f273a4c37f349131e72e422`: original regressions, preallocation controls, publication signals, all smokes/race/gosec and 479/479 statements verified. Evidence review-03b `artifacts/validation/03/review2/review.md`. Coordinator full validation on the same SHA passed; accepted and integrated.

## Task 04

Acceptance: add vendor-neutral project/task types and a local tracking backend over the accepted store. Create/get/update/list projects and tasks with stable identifiers, timestamps, Todoist-like priorities, labels, preserved original report, project ownership and deterministic pagination. Mutations and audit events must remain atomic; reject invalid or cross-project operations and preserve immutable IDs/original reports. Provide bounded listings and stale-update protection suitable for the later daemon's concurrent callers. Do not implement comments, hierarchy/dependencies, phase transitions, daemon/CLI or Todoist adapter yet. Keep domain behavior documented and extend production-store smoke through real local tracking CRUD while preserving the independent foundational smoke.

- Sol candidate `4bb9a8f`: full validation 647/647, real local-tracking smoke and CAS race tests. Astra review 1 FINDINGS: damaged/missing/null original_report silently changes on read and gets persisted by unrelated edits; must reject without mutation/events. Evidence: review-04 `artifacts/validation/04/review1/review.md`. Separate Sol fix requested.
- Sol fix `cfcd568`: strict original-report decoding and presence checks; full validation 651/651 and unchanged review probes pass. Evidence: task-04 `artifacts/validation/04/fix1/report.md`. Fresh independent Astra review requested.
- Astra review 2 FINDINGS: canonical original report can still be replaced by a conflicting duplicate/case-variant JSON member, then rewritten by an unrelated update. Full validation and original probes pass; coordinator also verified the exact commit. Evidence: review-04b `artifacts/validation/04/review2/review.md`. Separate Sol fix requested.
- Sol fix 2 `6da6319`: strict complete-task decoding rejects duplicates and preserves exact canonical field names. Full validation 648/648; both independent probe sets pass. Evidence: task-04 `artifacts/validation/04/fix2/report.md`. Fresh Astra review requested.
- Fresh Astra review 3 PASS at `6da631910db019c6bb07364a7896b42f8f971ab7`: both report findings resolved, stale-write interleaving and Unicode controls pass, full validation 648/648, all three smokes/race/gosec pass. Existing read-only config G304 remains the only suppression. Evidence: review-04c `artifacts/validation/04/review3/review.md`. Coordinator full validation on the same SHA passed: task-04 `artifacts/validation/04/coordinator-final/validate.log`. Accepted and integrated.

## Task 05

Acceptance: add task-scoped comments and immutable versioned artifacts with explicit provenance, retaining history across edits/restarts and keeping original reports intact. Expose small vendor-neutral comment operations and local artifact operations suitable for later CLI/harness callers; stable identities, project/task scoping, deterministic bounded listings, timestamps, and explicit unknown provenance. Artifact content belongs in owned user-scoped files outside bbolt, with validated database references, content integrity and safe publication; database metadata and audit events remain atomic. Concurrent attempts must not lose versions or history. Reject invalid/cross-project references and unsafe file access; failures must not publish dangling successful records or overwrite existing content. Keep large content out of audit events; document backup requirements for external content. No workflow approvals, hierarchy, daemon/CLI, remote synchronization, cleanup/retention feature or actual user data changes. Extend smoke through comments/artifact publication and restart while preserving all independent existing smoke targets. Use real TDD, exact 100% production coverage, race tests and gosec.

- Sol candidate `83ef6fd`: full validation 875/875, four independent smokes, race and gosec pass with no new suppressions. Evidence: task-05 `artifacts/validation/05/build/report.md`. Fresh independent Astra review requested.
- Astra review 1 FINDINGS: first OpenArtifacts under restrictive umask can succeed but remain unwritable; version listing discards the committed head and silently returns unreachable/incomplete history. Failed-write unlink ownership is an unverified source observation to reproduce before changing. Full validation and independent 104-version backup control pass. Evidence: review-05 `artifacts/validation/05/review1/review.md`. Separate Sol fix requested.
- Sol fix `f5008ef`: reproduced/fixed both findings plus replacement-file deletion on failed write; full exact-commit validation 917/917, four smokes/race/gosec and review probes/104-version backup control pass. Evidence: task-05 `artifacts/validation/05/fix1/report.md`. Very restrictive umask on older Linux kernels without nofollow chmod fails initialization explicitly; native macOS remains Task 44. Fresh Astra review requested.
- Fresh Astra review 2 PASS at `f5008efcba7b61ba8945b13690c1b9c3ffcabd97`: prior regressions and independent concurrent history/pagination/audit probes pass. Full validation 917/917, four smokes/race/gosec pass. Evidence: review-05b `artifacts/validation/05/review2/review.md`. Coordinator full validation on the same SHA passed: task-05 `artifacts/validation/05/coordinator/validate.log`. Accepted and integrated.

## Task 06

Acceptance: add project-scoped task parent/child relationships and dependency operations through small vendor-neutral interfaces. Preserve one parent per child, stable task identities, existing content/history, and deterministic relationship reads. Support explicit attaching/detaching/reparenting and adding/removing dependencies with documented concurrency/no-op behavior. Reject missing or cross-project references, self-links, hierarchy cycles and dependency cycles, including completion deadlocks where a child depends on an ancestor that must await that child. Persist accepted relationship changes and their audit events atomically; concurrent graph edits must not admit a cycle or lose accepted changes. Keep task workflow, delivery aggregation execution, scheduling, approval decisions and CLI for later tasks. Test actual bbolt restart, failures, graph mutations and concurrent opposing edges; extend smoke while retaining all independent prior scenarios. Use TDD, exact 100% production coverage, race checks and gosec.

- Sol candidate `5259942`: full exact-commit validation 1044/1044, five independent smokes, race and gosec pass with no new suppressions. Whole-project graph validation/rewrite is documented. Evidence: task-06 `artifacts/validation/06/build/report.md`. Fresh independent Astra review requested.
- Fresh Astra review 1 PASS at `5259942153c7737a3c26a2dfdd756b1ec8559af5`: independent graph model, contended mixed edges, stale reparent, corruption and history checks pass. Full validation 1044/1044, five smokes/race/gosec pass. Evidence: review-06 `artifacts/validation/06/review1/review.md`. Coordinator full validation on same SHA passed: task-06 `artifacts/validation/06/coordinator/validate.log`. Accepted and integrated.

## Task 07

Acceptance: persist workflow phase and status as separate values with an explicit documented transition matrix, current revision, and immutable versioned human-decision history. Default new tasks to Backlog/queued. Bind decisions to the reviewed plan artifact version and current PR revision where applicable; reject stale or cross-task subjects and concurrent stale updates without partial records/events. Only an explicit human-decision operation authorizes release or a repair after reported failure/findings; automated outcomes cannot manufacture that authorization. Preserve prior decisions when their subjects change, making obsolete approvals ineffective. Support external QA intake without inventing shaping/build artifacts. Keep delivery and TAD monitoring conceptually separate; do not mark delivery from merge or ordinary phase movement. Commit accepted state/decision changes and audit events atomically, retain originals and existing history, and provide bounded deterministic decision reads. This task supplies deterministic rules and storage only: no harness execution, scheduler, inbox orchestration, SCM/deployment calls or CLI. Document the trusted caller boundary for human actions rather than claiming proof of human identity from an actor label. Test transition/decision rejection, restart and concurrency with real bbolt; extend independent smoke. TDD, exact 100% production coverage, race checks and gosec remain mandatory.

- Sol candidate `bd9abae`: full exact-commit validation 1257/1257, six independent smokes, race and gosec pass with no new suppressions. Subjects use atomic artifact-head/state checks, PR-head drift permanently invalidates Build authorization, withdrawal decisions remain possible with obsolete plans, and old task rows default explicitly. Evidence: task-07 `artifacts/validation/07/build/report.md`. Fresh independent Astra review requested.
- Astra review 1 FINDINGS: exact/paged decision reads accept an impossible future reviewed task revision and a ReturnToShaping decision missing its required selected plan. Valid-state authorization/withdrawal/externalQA/race controls pass; full gate 1257/1257 also passes. Evidence: review-07 `artifacts/validation/07/review1/review.md`. Coordinator gate passed same SHA. Separate Sol fix requested.
- Sol fix `1074c61`: exact/paged decision validation rejects impossible revision and missing withdrawal plan, preserving records/events. Full exact-commit gate 1257/1257 and unchanged independent probes pass, no new suppressions. Evidence: task-07 `artifacts/validation/07/fix1/report.md`. Fresh Astra review requested.
- Astra review 2 FINDINGS: prior issues fixed, but decision-history reads still accept damaged action/origin/subject combinations, foreign or missing plan versions/PR identities, and terminal Stop inconsistencies. Grouped matrix includes valid historical-head/plan controls; all ordinary writers and full gate pass. Evidence: review-07b `artifacts/validation/07/review2/review.md`. Separate Sol fix requested.
- Sol fix 2 `dfa3b17`: shared subject/origin/terminal validation with bounded committed historical artifact lookup; full exact-commit gate 1276/1276 and both unchanged review suites pass, no new suppressions. Evidence: task-07 `artifacts/validation/07/fix2/report.md`. Fresh Astra review requested.
- Astra review 3 FINDINGS: withdrawal skips pinned metadata integrity checks, acknowledging a new decision that its reader rejects when that metadata is already missing. Superseded-but-intact plans remain valid; earlier probes and full gate pass. Evidence: review-07c `artifacts/validation/07/review3/review.md`. Separate Sol fix requested to align writes/reads without requiring approval of a newer plan.
- Sol fix 3 `0712ad6`: withdrawals validate and CAS the pinned metadata/head, retain superseded-plan behavior and retry after concurrent append. Full exact-commit gate 1285/1285 and all three unchanged review suites pass, no new suppressions. Evidence: task-07 `artifacts/validation/07/fix3/report.md`. Fresh Astra review requested.
- Fresh Astra review 4 PASS at `0712ad61b2fec4c203d14d00c418eedbb14b4d65`: all prior findings resolved, independent withdrawal append/retry/restart controls pass. Full validation 1285/1285, six smokes/race/gosec pass. Evidence: review-07d `artifacts/validation/07/review4/review.md`. Coordinator full validation on same SHA passed: task-07 `artifacts/validation/07/coordinator-fix3/validate.log`. Accepted and integrated.

## Task 08

Acceptance: introduce a long-lived daemon core that alone owns the existing store and serves a versioned local API over an owned, private Unix socket. Provide a typed health/protocol handshake and Unix-only client boundary, with domain command handlers and CLI wiring in Task 09. Initialize owned runtime storage safely, enforce one owner across processes, reject unsafe paths/collisions, recover an owned stale socket after a crash, and never remove another file or live listener. Handle cancellation, startup/serve errors and graceful shutdown with correct database/socket resource release and bounded requests. Socket permissions and its private directory restrict access; never fall back to TCP or expose arbitrary storage/command execution. Document the same-user trust boundary and protocol/error behavior. Exercise real independent-process ownership, socket round trips, malformed requests, unavailable server, crash/restart and cleanup preservation using synthetic temporary resources. Keep service-manager installation, scheduling, harness execution and remote integrations for later tasks. Add independent daemon smoke while preserving prior six smoke targets. Use TDD, exact 100% production coverage, race checks and gosec.

- Sol candidate `a4a5dab`: full exact-commit validation 1468/1468, seven independent smokes, race and gosec pass with no new suppressions. Explicit canonical paths and same-user directory-stability assumptions documented. Evidence: task-08 `artifacts/validation/08/build/report.md`. Fresh independent Astra review requested.
- Astra review 1 FINDINGS: overlapping configured directories can create permanent directories at reserved database/lock/socket names, preventing recovery after correcting configuration. Four independent variants reproduced; ordinary nesting and same-directory controls pass. Full gate passes. Evidence: review-08 `artifacts/validation/08/review1/review.md`. Coordinator full gate also passed the same SHA. Separate Sol fix requested.
- Sol fix `f66e1f2`: pre-mutation component-boundary checks reject exact/case-folded reserved intersections, preserve shared/nested/prefix-sibling layouts and corrected startup. Full exact-commit gate 1476/1476 and unchanged review probes pass, no new suppressions. Evidence: task-08 `artifacts/validation/08/fix1/report.md`. Fresh Astra review requested.
- Fresh Astra review 2 PASS at `f66e1f24882585bef0238bf52fe972ad6e04ada1`: all reserved-path regressions, corrected retries, independent protocol/deadline controls and full gate pass. Exact coverage 1476/1476, seven smokes/race/gosec pass. Evidence: review-08b `artifacts/validation/08/review2/review.md`. Coordinator full gate on same SHA passed: task-08 `artifacts/validation/08/coordinator-final/validate.log`. Accepted and integrated.

## Task 09

This planned outcome is divided into smaller semantic units without adding product scope. Execute and accept them sequentially using the same fresh Sol/Astra/fix loop before Task 10.

| Unit | State | Outcome |
|---|---|---|
| 09a | accepted | Typed project/task operations through the sole-owner daemon transport |
| 09b | accepted | Foreground daemon command and human/JSON project/task CLI |
| 09c | implementing | Comment/artifact transport and CLI with bounded streaming of external content |
| 09d | pending | Relationship/workflow/decision transport and explicit CLI actions |

### Task 09a

Acceptance: expose the accepted local project/task create/get/update/list operations through typed daemon client/server calls. Reuse the existing tracking semantics and store owner; clients never open bbolt. Keep the health handshake compatible. Define strict bounded protocol payloads, stable error codes and explicit transport/uncertain-write errors; malformed/oversized requests must not mutate state. Preserve original reports, revision conflicts, project/cursor scope and field validation across transport; return typed independent results. Do not automatically retry mutations after a lost response. Requests canceled before dispatch must not begin writes; document that a disconnect after dispatch cannot guarantee rollback. Exercise real Unix-socket round trips, concurrent/stale updates, malformed inputs, lost responses, process ownership and restart. No CLI wiring, comments/artifacts/relationships/workflow endpoints, deletion/archive semantics, scheduler or external integrations in this unit. Extend independent smoke and preserve the seven prior smoke targets. TDD, exact 100% production coverage, race checks and gosec remain mandatory.

- Sol candidate `4912815`: full exact-commit gate 1647/1647, eight independent smokes, race/gosec pass with no new suppressions. Tracking frames bounded at 1 MiB, responses at 4 MiB; legacy health stays compatible. Cancellation before complete send prevents dispatch; once a mutation frame may arrive, missing/invalid responses and unexpected storage errors remain uncertain, without retries. Evidence: task-09a `artifacts/validation/09a/build/report.md`. Fresh Astra review requested.
- Astra review 1 FINDINGS: typed client fails to bind result IDs/owner/revision to requests and accepts malformed/missing/null required result fields, including false pagination completion. Complete eight-method matrix and valid empty/null/opaque-cursor controls captured. Full gate, framing, restart, uncertainty and no-retry controls pass. Evidence: review-09a `artifacts/validation/09a/review1/review.md`. Coordinator gate passed same SHA. Separate Sol fix requested.
- Sol fix `d83fe8d`: request-bound results and strict presence/shared domain validation, preserving zero-result protocol/uncertain errors and valid empty/null/opaque values. Full exact-commit gate 1684/1684 and unchanged complete Astra probes pass, no new suppressions. Evidence: task-09a `artifacts/validation/09a/fix1/report.md`. Fresh Astra review requested.
- Astra review 2 FINDINGS: list results not bound to effective requested limit/continuation progress; complete malformed envelope can lose ErrProtocol during concurrent cancellation (uncertainty/zero result retained). Duplicate/order, real daemon limits, prior regressions and full gate pass. Evidence: review-09ab `artifacts/validation/09a/review2/review.md`. Coordinator gate passed same SHA. Separate Sol fix requested.
- Sol fix 2 `66097d4`: request-bound pagination/progress and complete-envelope protocol classification; full exact-commit gate 1695/1695 and both unchanged review suites including pages/cancellation/bounds/ordering pass, no new suppressions. Evidence: task-09a `artifacts/validation/09a/fix2/report.md`. Fresh Astra review requested.
- Fresh Astra review 3 PASS at `66097d4e19053496ea0312cf1a0b30d1bd2cb0dc`: prior and independent opaque-cursor/process/frame controls pass. Full gate 1695/1695, eight smokes/race/gosec pass. Evidence: review-09ac `artifacts/validation/09a/review3/review.md`. Coordinator full gate on same SHA passed: task-09a `artifacts/validation/09a/coordinator-fix2/validate.log`. Accepted and integrated.

### Task 09b

Acceptance: wire a foreground daemon command and health check, then project/task create/get/update/list commands through the accepted typed client. Resolve user config/data/runtime paths consistently with existing precedence and allow explicit isolated overrides; infer project identity through the accepted read-only repository discovery when no ID is supplied. Ordinary command clients never open bbolt or silently start services. Provide documented help/arguments, human-readable output, structured JSON results/errors and stable exit codes. Preserve unspecified editable fields on CLI updates using read/merge/CAS, reject stale revisions without retry, and preserve original reports. Make pagination controls explicit. Reject invalid/ambiguous arguments before mutation, keep diagnostics free of request-body dumps, and render untrusted text safely in terminal output. Distinguish unavailable services, definite domain errors and uncertain mutations without false success. Handle cancellation and foreground shutdown/signals correctly. Instrument and test the actual executable end-to-end with isolated daemon, real bbolt, temporary Git repositories, JSON parsing, error exits, conflict and uncertain responses. No init/skill installation, service-manager installation, comments/artifacts/relationship/workflow commands or automatic scheduler yet. Add a CLI smoke while preserving all eight prior independent targets. TDD, exact 100% production coverage including main, race checks and gosec remain mandatory.

- Sol candidate `a147d9a`: full exact-commit gate 1941/1941, nine independent smokes, real executable signal/CAS/uncertainty/path/backend/Unicode tests, race/gosec pass. No new dependencies or suppressions. Candidate supersedes `9ba7451` only with a shorter portable test socket root; native macOS still pending Task 44. Evidence: task-09b `artifacts/validation/09b/build/report.md`. Fresh Astra review requested.
- Astra review 1 FINDINGS: P1 missing text flag value can consume the next option, changing backend/committed mutation; P2 closed stdout triggers SIGPIPE instead of structured output_error; P2 blocked stdout ignores interruption and can later exit 0. Instrumented process/real DB reproductions captured; full gate and socket-side uncertainty controls pass. Evidence: review-09b `artifacts/validation/09b/review1/review.md`. Coordinator gate passed same SHA. Separate Sol fix requested.
- Sol fix `046f377`: pre-parse ambiguity checks preserve explicit dash literals; SIGPIPE remains handled through exit, cancellable bounded output/diagnostics preserve reconciliation guidance and resources. Full exact-commit gate 1976/1976, nine smokes/race/gosec pass with no new suppressions. Original bug-expecting probe retained for RED; explicitly adapted GREEN assertions and extra foreground/stderr controls pass. Evidence: task-09b `artifacts/validation/09b/fix1/report.md`. Fresh Astra review requested.
- Fresh Astra review 2 PASS at `046f377692a38ee05d2c351eae20d925f139ce81`: prior findings and independent partial-output/inherited-descriptor controls pass. Full gate 1976/1976, nine smokes/race/gosec pass. Evidence: review-09bb `artifacts/validation/09b/review2/review.md`. Coordinator full gate on same SHA passed: task-09b `artifacts/validation/09b/coordinator-final/validate.log`. Accepted and integrated.

### Task 09c

Acceptance: expose accepted append-only comment and immutable artifact-history operations through typed daemon calls and explicit task-scoped CLI commands, with provenance, bounded deterministic listings and human/JSON metadata output. Keep backend/domain semantics, original reports, task/project ownership and history intact. Stream artifact bodies outside bbolt without putting complete content into JSON frames or unbounded memory. Define bounded metadata, body length/integrity and stream-completion rules; incomplete or malformed uploads must not publish a successful reference, while lost acknowledgments after complete uploads remain uncertain without retry. Bind response scope, version, size and digest appropriately and validate strict metadata/page schemas. Export verified content to an explicitly selected file without overwriting existing files, leaving partial output advertised as complete, or emitting raw binary as normal JSON/human metadata. Handle cancellation, bad input/output paths, truncated/corrupt streams and concurrent appends. Reuse CLI argument/output/config safety and private runtime boundaries. No relationship/workflow commands, scheduler, harness execution, remote backends or cleanup/retention feature yet. Exercise real executable/socket/bbolt/files, binary content larger than metadata frames, restart, version preservation, concurrency and interrupted transfers. Extend independent smoke while preserving the prior nine targets. TDD, exact 100% production coverage including main, race checks and gosec remain mandatory.

