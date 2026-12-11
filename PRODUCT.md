# Shipit product contract

Shipit is a user-scoped Go CLI, TUI, background service, and versioned skill bundle for an internal development loop. It is not a company project-management system. This file records the approved implementation contract.

## Architecture and data

- macOS/Linux; bbolt embedded NoSQL, Bubble Tea TUI. The daemon alone opens the database. CLI/TUI talk to a user-restricted Unix socket.
- Configuration, database, scripts, logs, artifacts, and worktrees live in user-scoped directories; honor explicit Shipit config/data overrides and XDG defaults. Initialization writes no setup files into the target repository; from Task 51 the only exception is the flow's project-level skills, which are never committed.
- One repository corresponds to one tracking project. Linked worktrees resolve to that same project. One runner host owns a project's execution; distributed scheduling is out of scope.
- TrackingBackend abstracts local and Todoist projects/tasks/comments/hierarchy/workflow projection. Local is the default, selectable per project. The local backend is Todoist-like, not a Todoist protocol clone.
- Harness abstracts skill installation, process execution, events/results, continuation, and native-session handoff. Initially Codex and Claude Code; role routing is configurable globally with project overrides.
- SCM abstracts PR metadata, revisions, checks, comments/reviews, merge observation and operations. Initially GitHub; GitLab is a future adapter. Skills determine publication/approval policy, using SCM primitives.
- DeploymentProbe invokes a project-specific, accepted POSIX shell script to determine deployment state.
- Local execution history, events, metrics, inbox, TAD plans/jobs, and remote operation journal exist for all tracking backends. Persist materialized state and associated events transactionally. Provide schema migration and consistent backups.
- Tasks include stable IDs, original report, priority, labels, comments/artifacts, phase/status, parent/children, dependencies, PR linkage, provenance, versioned decisions, and delivery/monitoring state. Retain original reports and meaningful artifact history.
- Parent tasks aggregate shared plans. Implementation children have independent workflows and PRs; reject dependency cycles. Parents complete when all implementation children are delivered and do not inflate throughput.
- Store large logs/artifacts outside the database with database references. Never retain credentials in reports/config snapshots/logs.

## Flow framework (approved 2026-12-10, Tasks 49–58)

Shipit is a framework for user-defined development flows. It orchestrates; skills decide. This section supersedes the fixed workflow, scheduler, deployment, TAD, merge and external-review mechanics described below. Those sections remain the behaviour of the current code until the task named in their note lands, after which the six phases are the shipped example flow.

### Flow definition

- A flow is an ordered list of phases. Each phase declares a name, its skills, whether its runs use an isolated per-card worktree (the default) or the project's main worktree, an optional autopilot, an optional supervised script and optional watchers. The flow names the phase that counts as done for metrics.
- Flows live in the Shipit user configuration, named and reusable across projects. A repository may carry its own flow file with the scripts and skills it references; when present, it defines that project's flow and takes precedence over the user configuration.
- Shipit uses a repository flow only after the user accepts its exact content, including every referenced script and each declared skill directory with its companion files. Files sourced by a script at runtime are covered only if independently declared. A later change to any of them pauses the autopilot, scripts and watchers of the affected phases and creates an inbox item until the user accepts the new content. Flows in the user configuration need no acceptance.
- Status stays separate from phase and keeps the values queued, running, waiting for user, blocked, failed and complete.
- Existing projects and tasks migrate to a default flow identical to Backlog, Shaping, Build, QA, Ship and TAD. Their decisions, delivery, deployment and monitoring history stays readable and is never rewritten or fabricated.

### Skills move cards

- Each phase carries a group of skills, authored as `SKILL.md` files alongside the flow. The user edits them and adds new ones. The current bundled skills become the files of the example flow, rewritten for this model.
- A skill instructs its agent to report status and a summary through the CLI and, when the work should leave the phase, to request a move and name the destination it suggests from its context. The skill decides whether to ask the user for approval inside the harness session, whether to send an item to the inbox, and what to publish to a pull request, including third-party ones.
- Shipit applies and audits what the harness reports: the run, actor, previous and new phase and status, and summary. It does not validate evidence or gate a move behind a plan release, a PR head or a QA verdict. The user can move any card to any phase and status from the board or the CLI at any time.
- A run that ends without a terminal report, or crashes, leaves its card failed in the same phase with an inbox item. The autopilot does not pick it up again until it returns to queued.

### Skills installation

- `shipit skills sync` installs the flow's skills at project level for every enabled harness: the project's main worktree and every Shipit-owned worktree when it is created. It no longer writes user-wide skills. It keeps the existing conflict, backup and consent safety, and never commits the installed files; an untracked installation is listed in the repository's local Git exclude file, never in `.gitignore`.
- When a harness lacks the current version of a skill, dispatch still sends its full text inline and says so.
- Each repository skill lives in a dedicated subdirectory that does not contain the flow file. Acceptance digests the main worktree. Isolated runs use the committed HEAD checkout and require the skill and its companion files there to match the acceptance. Commit reviewed skill edits before running them in isolation.

### Autopilot

- A phase declares its autopilot in the project configuration, for example `{"autopilot": {"concurrency": 1, "skill": "delegate", "default": "on"}}`. Phases without a declared autopilot never run automatically. Concurrency defaults to 1 and is a per-phase limit.
- With the autopilot on, a deterministic loop takes the phase's queued cards, highest priority then oldest creation, respecting dependencies (a prerequisite is satisfied when its audit history first records the done phase with status complete or entry into a phase after done), and runs the declared skill for each card in the declared harness and launch settings, up to the phase's concurrency. Claims and run identities persist and recover without duplicate launches.
- `default` initializes a phase's autopilot at project creation or on the project's first repository flow acceptance. Existing phase settings persist through acceptance. Later additions start off, and migrated projects initialize every autopilot off. `Shift+A` on the board turns the autopilot of the open phase tab, or of the selected card's phase on the Overview tab, on or off; the state persists in the daemon and the board marks each phase's autopilot state.

### Phase scripts

- A phase may declare a script, for example `{"autopilot": {"concurrency": 1, "skill": "investigate", "script": "./fetch_from_linear.sh"}}`. While the autopilot is on, Shipit runs it as a long-lived supervised process: it restarts it after an unexpected exit and stops it when the autopilot turns off. The script owns its own loop and cadence, deterministically gathers data (for example candidates from Linear or Sentry) and asks Shipit through the CLI to run the phase skill with that input, with or without a card. Those runs count against the phase's concurrency. The skill can create cards and ask the user to choose among candidates.

### Watchers

- A phase may declare watchers, for example `{"watchers": [{"script": "./is_merged", "args": ["$task_id"], "interval": "5m"}]}`, optionally limited to some statuses. Shipit runs each watcher for every card in that phase at its interval, with a timeout and an interval of at least 10 seconds. The script calls the `shipit` CLI when it wants to report or move the card; Shipit logs its output and never interprets it.
- PR observation, merge, deployment observation and post-deploy verification leave the core and become skills, watchers and scripts of the example flow. External PR review is a card with a linked PR created in the phase the user chooses.

### Scripts and trust

- Autopilot, scripts and watchers require enabled project execution. Execution paused in a project is visible on its board. A transient observation failure preserves the last successfully observed desired state.
- Trust and control decisions belong to the user. Flow acceptance, project execution changes and CLI autopilot changes require interactive confirmation. Interactive confirmation guards against accidental control changes. The run-scoped credential confines a delegated process that uses it to its permitted project, phase or card operations. A process running as the daemon user can omit the credential to use the socket with full user authority and allocate a terminal to satisfy the CLI confirmation. The harness sandbox and skill permissions provide containment. A cardless run with uncertain process ownership can be released by run ID after a workspace process check.

- Phase scripts and watchers run with the daemon user's permissions, with that user's environment plus Shipit-scoped `SHIPIT_*` variables. Shipit never passes its own credentials, such as the Todoist token, to them. Arguments are passed as an argument vector, never interpolated into a shell.

### Metrics, reports and Todoist

- Metrics and daily reports become generic per phase: time in each phase and status, throughput and queue per phase, lead time to the flow's done phase, autopilot runs and failures. The delivery-specific metrics, including the Task 47 intervals, leave the core; their persisted history stays readable.
- Todoist sections follow the flow's phases. Shipit creates the missing sections and never deletes existing ones; legacy sections and explicit placement holds stay intact.

## Workflow

Superseded by the flow framework above; remains the current behaviour until Task 57 lands, after which these six phases are the shipped example flow and their mechanics move to its skills, watchers and scripts.

Phases are Backlog, Shaping, Build, QA, Ship, TAD. Status is separate from phase; applicable columns draw from queued, running, waiting for user, blocked, failed, complete.

1. Backlog: eligible tasks selected by highest priority then oldest creation time; respect dependencies.
2. Shaping: automatic preliminary investigation, then an actionable inbox item and handoff to the existing native Claude/Codex session. The user leads shaping, planning, splitting, and validation. Only an explicit CLI/TUI release authorizes implementation. Do not autonomously author/approve a final solution on the user's behalf.
3. Build: implement the released solution in an isolated worktree, produce a draft PR and evidence. Normal implementation/test iteration is allowed inside the run. A reported failure stops and requires a user decision before a repair run.
4. QA: fresh full baseline and independent correctness/security review; UI, API and background reviews where applicable. UI planning and execution use separate agents. Preserve exact revisions, actual tests, verification gaps, and outcomes PASS/FINDINGS/INCOMPLETE. Findings/incomplete checks go to the inbox, not an automatic repair loop. A verified pass advances to Ship.
5. Ship: observe PR readiness, user-invoked merge or external merge, then deterministic deployment observation.
6. TAD: scheduled verification of delivered changes. Delivery completes at deployment; monitoring has an independent lifecycle and does not double count throughput.

Human decisions are versioned against the plan and, where applicable, PR SHA. Agent outputs do not grant approval. The user can request a repair, return to shaping, stop a task, release work, or mark a task complete when its work was done outside Shipit. A stop is reversible: a stopped task can return to shaping or be marked complete, so no state is a dead end. Completion outside Shipit records an audited note and optional unverified commit references, places the task in Ship as complete, fabricates no delivery, deployment, monitoring or PR evidence and is excluded from delivery metrics; returning to shaping reopens it. Shipit and its skills suggest the next decision for each state but never record it for the user. An interrupted investigation whose process stop Shipit could not confirm keeps its claim and workspace until the operator records an explicit, audited release-claim decision attesting that the process is gone; Shipit checks the workspace for live processes first, never signals them, retains the workspace and returns the task to waiting for the user in shaping. Do not automatically close verification gaps.

Scheduler defaults (replaced by per-phase autopilot concurrency in Task 52): 20 executing tasks per project, no global cap unless configured. Waiting on users, CI, merge/deploy, or future TAD windows consumes no execution slot. Nested agent capacity is distinct from task concurrency. Respect harness capacity. Persist claims/run identities and recover without duplicate launches. Use isolated worktrees, databases, queues, storage and ports or serialize unsafe shared resource operations. Only clean owned resources.

## Commands and onboarding

- `shipit init`: register current repository, configure its project/backend/role routing, install user-wide versioned skills, and offer deployment-probe investigation. Try both harnesses by default; report unavailable executables without installing them. Replace conflicting skills (edited, unmanaged, unrecognized or legacy duplicates) only with explicit consent, after a backup of the whole existing entry; a kept version counts as synchronized. Avoid duplicate legacy skill installs. Repeated init is safe.
- `shipit skills sync` (moves to project-level installation of the flow's skills in Task 51): install or update the same user-wide skills with the same installer and safety, without registering a repository or contacting the daemon. On a terminal it asks whether to replace or keep each conflict (replace all and keep all included; default keep) and remembers a keep for the same content and bundle version; `--replace-conflicts`/`--keep-conflicts` answer non-interactively. Report per-target results and fail with partial results when a target needs attention.
- `shipit project ...`: configuration and enable/pause execution. Initialization does not automatically start processing backlog.
- `shipit task ...`: CRUD, comments, artifacts, splitting, dependencies, and explicit phase/status transitions.
- `shipit session open <task>`: resume native harness session, then return to Shipit; prevent concurrent resume of the same session.
- `shipit pr-review <pr-url>`: create/link a task directly in QA without fabricated shaping/build artifacts. QA derives intended behavior and TAD instructions from PR/linked issue context and records missing requirements. Do not modify contributor code. Fresh commits invalidate evidence and automatically schedule coalesced review of the latest head. Continue observing external merges and deployments.
- `shipit merge <task-or-pr> [--force]`: fetch current revision and required checks/readiness, attempt a normal provider merge. Provider peer-review/branch rules remain authoritative. Force skips local gates and records bypasses; never requests an admin bypass. Record actual failure, not optimistic success.
- `shipit inbox ...`: reading and resolving are different. Contains decisions, shaping handoffs, findings, interrupted runs, integration failures, missed TAD, and defects.
- `shipit report daily ...`: on-demand and opt-in project schedules with explicit local time/timezone.
- `shipit tad ...`: inspect checks and run/skip/reschedule decisions for missed windows.
- `shipit service ...`: install/start/stop/status using Linux user systemd and macOS launchd. Service failure does not become fake success.
- Agent-facing commands return structured JSON, stable IDs, and explicit errors. Skills use these commands for tracking; no direct vendor workflow writes.

Bundle generic investigation, human-led shaping, build/delegate, QA, and TAD skills. Start from existing skill evidence standards, remove Kurumin IDs/paths and fixed models. Keep role/procedure policy in skills, deterministic state and integration mechanics in Go. Explicit model overrides should not silently fall back to a different provider.

## Deployment and TAD

Superseded by the flow framework; remains the current behaviour until Task 57 moves it to example-flow watchers, scripts and skills.

During init a harness investigates actual project delivery (Actions, Terraform, Railway, etc.), generates and validates a POSIX shell deployment probe, and presents it for user acceptance. Store a versioned accepted script in user-scoped project data. Do not hardcode merge=deployment.

Probe input includes repository/PR identity and expected merged revision. JSON output includes state (pending/deployed/failed/unknown), stable deployment ID, deployed revision, deployment time when available, and evidence. Account for relevant services and environments. Invalid output, timeouts, credential failures, and unknown states cannot pass. Use first confirmed observation time if actual deployment time is unknown, explicitly recording the distinction.

TAD instructions come from shaping for internally built tasks and QA for external PRs. Default schedule is immediate, +1h, +1d from confirmed deployment, configurable per project/task plan. Persist jobs, due times, attempts, evidence and results. On restart, missed unsent windows require an inbox decision to run/skip/reschedule; never claim the historical window was observed.

Confirmed defects create a linked Backlog task and inbox notification. Deduplicate repeated reports of the same defect. Inconclusive setup/execution failures are not established production defects. No automatic rollback. Task delivery stays completed while monitoring continues.

## Todoist

Normal Todoist authentication uses browser OAuth2 with PKCE, a Shipit client identity, private credential storage and token renewal. Provide explicit login, connection status and disconnection. Honor the actual granted scopes and account identity; expired, revoked or uncertain credentials require honest recovery. Local tracking remains available without authorization. Login does not bind or migrate a project or enable execution. A manually supplied personal token may remain an explicit compatibility option, with no silent fallback from failed OAuth.

Accept new tasks and edits to task content from Todoist. Shipit owns phase/status changes; represent phases as sections (the flow's phases after Task 56) and statuses with managed metadata. Detect conflicting direct moves/completions and expose resolution instead of blindly overwriting them. Retain IDs and original comments/reports. Newly managed children are flat Todoist items with an explicit recorded parent link, allowing independent phases. Canonical parent/child and dependency relationships remain in Shipit. Preserve existing native Todoist hierarchies until explicit reconciliation; do not silently detach children or move unrelated descendants.

Use a durable remote-operation journal, reconciliation and supported Sync command UUIDs for retry safety; REST X-Request-Id must not be assumed to deduplicate. Treat remote errors, pagination and uncertain responses explicitly.

## TUI and metrics

`shipit` (no command) opens the overview, the control center for AI development work: project selection, an Overview tab of every phase's cards (the default) followed by phase tabs, a full-width card list grouped into status sections, compact metrics. Sections are ordered by who has to act (waiting for user, failed, blocked, running, queued, complete) and empty statuses are not drawn. Tab/Shift-Tab changes tab; Up/Down move through every card; Left/Right jump between status sections; Space collapses or expands the selected status section; Enter opens details/evidence/actions. Ctrl-F searches the cards of the current tab (the Overview tab searches every phase); Esc clears the search. Searching is view state only. The selected card's strip and a Dispatch panel pinned at the top of task details feature its primary actions with their keys, and the key hints lead with them: `s` runs the bundled skill of the task's canonical phase (Backlog shipit-investigate, Shaping shipit-shape, Build shipit-delegate, QA shipit-qa; Ship and TAD have none), `c` sends a custom prompt, and `h` switches between Claude and Codex, defaulting to the project's role harness for that phase. Project launch settings (`shipit project launch`) choose each harness's model, reasoning effort, permission (Claude permission mode; Codex sandbox and approval policy, never bypassPermissions or danger-full-access) and absolute extra directories, with per-phase overrides; every launch and resume passes them as harness options, the panel and reviews show the resolved profile, and a missing extra directory refuses the launch. After review, Shipit hands the terminal to a fresh interactive harness session in the project's directory (the worktree of that project the overview was started in, else the main worktree of its registered repository, verified with Git; shipit runs from anywhere), seeded with the skill invocation or prompt and the task context, and returns when it exits or, with tmux installed, when the person detaches: the session keeps running in the background on a Shipit-owned tmux server, the board marks the task, and the task's Dispatch panel offers `r` to return to it and `x` to end it. Without tmux, dispatch runs in the foreground. A Conversations tab on the task (`v`) lists every Claude and Codex conversation of the task, derived read-only from the harnesses' own stores (first user message naming the task, recorded in one of the project's worktrees), marks running ones live and resumes any other in a new session in its re-verified worktree; daemon-recorded native runs there keep their verified path. The harness does not need the skill installed: when it lacks the intact current bundled version, Shipit sends the skill's full text inline and the panel says so. The panel shows that directory. When the project has no registered repository Shipit can verify or the harness is not on PATH, the panel says so up front and `s`/`c` explain instead of opening a review; the launch re-checks. A dispatch records nothing and never enables background execution. Decisions and native continuation stay grouped under `a` Workflow actions. Inbox is separate from phases. Support terminal resizing, native-session handoff/return, and keyboard decisions. The redesign (Tasks 46–48, implemented; see docs/design/overview-redesign-handoff.md) draws outlined tabs (Overview set apart, phases joined by `›`) when the terminal has at least 30 rows, one-row tabs below; a selection band with an accent `▌` marker; phase colours on card phase words; and a bottom strip of labelled `Task`, `Run` and `Keys` rows, where `Run` features the dispatch actions. Key bindings do not change and no key appears on two rows. Colour is a fixed truecolor palette when the terminal declares truecolor support (`COLORTERM=truecolor` or `24bit`) and the documented ANSI-16 mapping otherwise; the background stays unpainted; `NO_COLOR` keeps attributes and drops colour, and non-terminal output is plain text. Purple marks only selection, focus and the key to press; yellow, green and red mark only status.

Until Task 55 replaces them with generic per-phase metrics, persist flow and delivery metrics: throughput, lead time, build-to-delivery cycle time, phase/queue/user wait, WIP, blocked time, rework, deployment frequency, TAD coverage/results, production defects and verified recovery time. Separate implementation tasks, parent aggregation and outside PR reviews. Count deployments by deployment identity, not included PR count. Never invent missing historical timing. Throughput intervals (implemented in Task 47): "Ready to build → PR open" (first audited entry into Build to the Build run's recorded draft-PR publication receipt) and "PR open → merged" (that receipt to GitHub `merged_at`, else Shipit's first observed merge, recording which), each reporting sample count, unknown samples, average and nearest-rank p75/p90/p95/p99 for implementation tasks, with each sample anchored at its interval's end: in the report's window for `shipit metrics` and the trailing 30 days in the overview. Missing or contradictory endpoints are unknown samples, each task counts once however many repair runs or replacement PRs it had, aggregate parents and external PR reviews are not applicable, daily reports omit the intervals and history is never backfilled. Token accounting (implemented in Task 48): tokens by vendor and model (in, out, cache reads, total, share) from Shipit's recorded managed runs and deterministic read-only ingestion of task-attributed harness session files, deduplicated by the harness's own message, response or turn identity and computed on demand without persistence; harness data is untrusted, bounded input and the daemon stays the sole database writer. `shipit metrics` reports them over its window and the overview over the trailing 30 days. Quota windows (5-hour and week) are account-wide, labelled as such, and show only a percentage and reset time the harness itself reported, with its observation time: stale after 15 minutes, showing its age, and `unknown` once its reset passes or without a report, never estimated and never a warning. The overview warns at a configurable `quota_warning_percent`, default 80%. Cost accounting remains deferred.

Daily reports are deterministic on-demand views and opt-in scheduled inbox reports. Store UTC, use configured timezone/calendar days, and deduplicate scheduled report delivery.

## Validation and rollout

All authored production Go packages, including main, require 100% executable statement coverage without exclusions or rounded-percentage loopholes. TDD and meaningful assertions are required. Instrument real CLI binaries in integration tests. Run formatting, go vet, gosec, race tests, all tests and synthetic smoke at every validation.

Smoke uses real bbolt, synthetic harness subprocesses, synthetic GitHub server, a temporary repository, fake clock, and later Todoist/probe fixtures. No production resources, real user configuration or paid model calls. Preserve raw red/green results and review evidence. Task 44 release acceptance requires native Linux user-service validation. The user deferred native macOS verification for Tasks 44 and 45. Record Darwin cross-builds and native service validation separately.

Finally migrate Kurumin once, retaining the existing Todoist board and IDs/comments/links. Review old-to-new mapping and preserve uncertain provenance rather than fabricate approval/timestamps. Do not ship a generic import feature. Enable scheduling only after migration reconciliation and probe/routing validation.

