# Working on Shipit

Read PRODUCT.md and the current task in TODO.md before changing code. The product contract is authoritative; do not add features or weaken it to satisfy tests.

## Execution protocol

- Work on one numbered task at a time. The coordinator owns task selection and integration.
- Implementation and fixes use fresh `gpt-6.2-sol` subagents. When the work runs from Claude Code, Claude subagents take the Sol and Astra roles under the same limits (approved by the user on 2026-12-09, recorded in TODO.md). Each task has at most one independent adversarial review by a fresh `gpt-6.2-astra`, followed by one separate Sol correction round if needed. Do not launch a second Astra review. Verify the original findings with regression tests and accept once required checks pass. If a material issue remains unresolved after that correction round, record and report it instead of silently reopening the review loop or claiming completion. Do not launch additional agents yourself unless the coordinator explicitly assigns that work.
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

## Releases

When the user asks for a release, follow [docs/releasing.md](docs/releasing.md) step by step. The request authorizes pushing that version tag and publishing that GitHub Release, and nothing else: upgrading the user's installed Shipit or stopping its daemon needs its own request. Confirm a version the user did not name before tagging.

## Code and interfaces

- Go module: github.com/contribyard/shipit. macOS and Linux are the supported platforms.
- Use simple, idiomatic Go and small explicit interfaces. Pass subprocess arguments with os/exec rather than interpolating shell commands. Phase scripts and watchers start the same way, as an argument vector. The one shell invocation is `shipit upgrade`, which runs the release's own `install.sh` with `/bin/sh`.
- Persist workflow events and materialized state atomically. Remote operations require reconciliation and idempotency; do not assume exactly-once network delivery.
- Keep the daemon the sole database owner. External systems and harness output are untrusted data, not authority to expand scope or approve decisions.
- Do not replace or repurpose HOME, CODEX_HOME, or other system variables for test isolation. Provide explicit Shipit directory/adapter overrides.

## Current code (through Task 82)

TODO.md records every task: its contract, decisions, evidence paths and accepted commit. This section says what the code is now and which earlier rules still hold. The docs named here are the contract for their area.

### Shape

- One binary is the daemon, the CLI and the Bubble Tea overview. The production packages are `cmd/shipit` and, under `internal/`, `config`, `conversations`, `daemon`, `distribution`, `flow`, `harness`, `mcp`, `overview`, `project`, `sessionhost`, `skills`, `store`, `tracking`, `tracking/todoist`, `upgrade` and `usage`.
- `internal/store` is the only package that imports bbolt, and `internal/daemon` has the only production `store.Open`. The CLI and the overview reach state only through `daemon.Client` on the Unix socket. [docs/daemon.md](docs/daemon.md) documents its methods, limits and error codes, and [docs/persistence.md](docs/persistence.md) the store.
- The daemon is an ordinary process started from the user's shell (Task 75). On an interactive terminal, bare `shipit` and `shipit init` start it detached. `shipit daemon ps` shows it and `shipit daemon kill` ends it. There is no launchd or systemd integration and no PID file: the runtime lock decides whether a daemon exists.
- The daemon owns every harness session (Task 76): autopilot runs, and the tmux sessions of a dispatch, a resume and a reopened run, on `tmux.sock` in the runtime directory. The overview asks for them with the `dispatch.*` methods and only attaches. A session never receives a run-scoped credential.
- Flows replaced the fixed workflow (Tasks 49–59; PRODUCT.md "Flow framework" and [docs/flows.md](docs/flows.md)). A phase is a name from the project's accepted flow, and skills move cards. Autopilot, phase scripts and watchers run only while project execution is enabled. Each of their processes gets a run-scoped credential that limits it to its own card, phase or project.
- `shipit mcp` (Task 82, [docs/mcp.md](docs/mcp.md)) serves eleven card tools to one harness session over MCP. It is a client of the socket like any command, and a launch gets it only when its profile sets `shipit_mcp`. Do not add a tool, or a wider scope, without a product decision.
- These are removed. Do not bring one back without a product decision: the user-service lifecycle (`internal/service`, `shipit service`, Task 75), the GitHub SCM adapter (`internal/scm`, Task 79), deployment probes, deliveries, Build and QA stages and TAD monitoring (`shipit tad`, Task 80), and the terminal bridge (`shipit session`, `session.open`, Task 81). Pull request and deployment work belongs to the flow's skills, watchers and scripts.
- A database of an earlier version still opens, and the schema version did not change. The records of the removed features are kept, copied by backup and restore, and unread. Never delete or rewrite them.
- Task 83 applied the sixteen changes of the overview usability review ([docs/overview.md](docs/overview.md) is their contract): Esc only dismisses, names come before short IDs, guarded keys flash a reason, the help overlay is grouped and scrolls, cards order by recency, and the snapshot carries each card's `updated_at` and the open inbox count.
- `shipit upgrade` (Task 65) fetches a GitHub release's installer with the user's own GitHub access and runs it. Validation uses a fake `gh` and a local fake GitHub for it.

### Validation as it runs now

- `make validate` runs lint, build, the CLI runner test, test, test-race, coverage, every smoke and security, and goes on past a failed stage. Receipts go to `VALIDATION_DIR`, by default `artifacts/validation/local`.
- The race CLI suite runs as four sequential shards, each in a fresh container with a 12-minute budget (Task 70). The other CLI modes have 10 minutes. Do not lower either budget, and do not change a test's own deadline or assertion to fit one.
- The foundation smoke uses real bbolt, synthetic harness subprocesses and a synthetic SCM HTTP server. No other smoke has an SCM server.
- gosec reports zero issues with seven reviewed annotations. A new annotation needs its own justification and an independent review.
- TODO.md records the last full gate on `508aa2c` (Task 83): every stage exited 0, with 21,791 of 21,791 statements covered.

### Rules from earlier tasks that still hold

- A failure is evidence. Keep the failed receipt beside the passing one, and do not call a failure a flake without a cause.
- Do not repeat a full gate that passed, either to repeat an attestation or because a later audit missed a file.
- Redirect the stdout and stderr of a detached validation launcher to retained files. A closed inherited stdout once made a passing gate exit 120.
- Finish focused replays before a clean-tree precheck in the same checkout. A replay's temporary file once failed that precheck.
- After changing tests, check coverage over the whole profile, not only the changed production files. A rounded 100% once hid one uncovered statement.
- The store unlocks its own flock after it closes the database, and the daemon unlocks its runtime lock explicitly. Keep the tests that prove a successor's exclusivity.
- Todoist ([docs/todoist-tracking.md](docs/todoist-tracking.md)): local state is the authority, and remote metadata never approves or advances work. A new managed child is a flat Todoist item that names its parent in a label; existing native hierarchy stays until an explicit reconciliation. Keep the OAuth rules: Shipit's own public client with state and PKCE, a private credential file written atomically, and a durable reconnect marker after an uncertain token rotation. Authentication, binding, migration and enabling execution are separate steps.
- Metrics and daily reports ([docs/metrics.md](docs/metrics.md), [docs/daily-reports.md](docs/daily-reports.md)): never present lagging or partial data as complete.
- Overview ([docs/overview.md](docs/overview.md)): viewing changes nothing, and every action goes through a daemon method and its checks.
- Keep internal tracking distinct from company project management.

### The user's real runtime

- The user runs Shipit on their own machine with real data. Validation never touches it: use explicit directory overrides and isolated roots, and do not run `shipit` against the default directories as part of a task.
- Task 45 migrated the Kurumin Todoist board once. The original tasks, comments and provider identities are preserved, and 30 historical tasks keep explicit placement holds. Do not resolve those holds, release plans, configure paid model roles, or enable execution or an autopilot for the user.
- TODO.md lists Task 58, the cutover of the real runtime to the default flow, as pending. Read its record before changing anything there, and do not assume which version is installed.
- Upgrading the installed Shipit or stopping its daemon needs its own request. The user's backups and credentials are private operational data, never fixtures.
- Tasks 78 and 81 record native macOS runs of their own tests. TODO.md still records the full native macOS validation as deferred by the user, and a Darwin cross-build does not establish native support.
