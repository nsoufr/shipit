# Monitoring after delivery

> Historical reference. It describes records written by Shipit before project
> flows. No published release has this behavior or its setup commands.
> For current setup and actions, see [project flows](flows.md) and the
> [six-phase example](../examples/six-phase/README.md).

Shipit creates monitoring windows only from a validated task delivery receipt. Each schedule pins the task, pull request and head generation, delivery attempt, deployment ID and revision, and monitoring plan version. A deployment shared by several pull requests still has one receipt and schedule per delivered implementation. An aggregate parent uses its children's monitoring. The task's workflow phase and delivery record keep their existing meanings.

Use `shipit tad list --task-id ID --repo REPO` to inspect the available sources, current plan version, schedule and setup gaps. Add `--json` before `tad` for structured output. Supply `--schedule-id ID` to inspect a retained schedule. Every window shows its original due time, current intent time, state, revision and latest decision version. The list is read-only.

## Review a monitoring plan

An internal plan refers to the exact released shaping artifact and release decision. A plan approved before the initial Build pull request can follow that initial subject. A new head generation or human decision requires fresh review. For an external review, Shipit retains the pinned PR snapshot and matching QA evidence when available. Provider text and QA report content are source material for the user to review.

Use `shipit tad plan` with the task revision from the list, current plan version, actor, reviewed instructions, environment and required capability. Pass the source fields displayed by the list. Use `shipit tad plan --help` for the flags. The daemon commits the plan only when those reviewed subjects and versions still match. The actor label records who the caller says made the decision. Use the command from an explicit local user action. Keep secrets out of the plan.

A schedule at plan version zero exposes setup gaps and has no executable intent. A published plan can also have setup gaps. Matching QA and PR evidence, instructions, and a named capability must be present. The accepted deployment evidence must cover the named environment. A capability label records a prerequisite. Actual runtime capability verification is part of execution.

## Intended times

Default windows are immediate, one hour and one day. Set `tad_offsets_seconds` under a project in `config.json`, or use `--offsets` on the task plan. Supply up to eight distinct, increasing whole-second offsets between zero and one year. Task offsets take precedence. Omit the override to inherit the project or default offsets. Effective offsets are stored in each schedule.

Shipit uses actual deployment time when known at first scheduling, with the deployment's first confirmed observation as fallback. The basis remains fixed for schedules of that exact receipt if actual time is learned later. The task's own receipt confirmation can be later than the first observation shared by the deployment. Each due time remains fixed even when project settings or the current plan change. New plan versions create their own schedule and supersede earlier unresolved windows and their notices while preserving the previous schedule and decision history.

The scheduler considers unsent windows strictly before the initial receipt confirmation, later plan publication, daemon startup, or latest project resume as missed, where applicable. Equality at a cutoff remains eligible. A regular late tick during continuous operation leaves the original intent eligible. A late discovery never fills an elapsed window with an observation. Every delayed intent keeps its original due time.

## Decide a missed window

A missed window with complete setup has an inbox entry. Use `shipit tad run`, `skip` or `reschedule` with the task, schedule ID, one-based window number, window revision, and actor. For reschedule, pass a future RFC 3339 time with `--at`. Paused projects, stopped tasks, and stale subjects, plans or window revisions reject decisions. Generic inbox resolution leaves a window's intent untouched.

Run records intent at the actual time of the decision. Skip ends the window. Reschedule stores the new intent time. If an unsent intent falls before a later startup cutoff, it needs a fresh decision. Use `shipit tad history` for paged decision records. Scheduling and decisions consume no execution slot and produce no observation, attempt, test result or defect.

## Execute reviewed checks

Set the local project's `roles.tad` to an existing Codex or Claude route. An explicit model is passed to that provider. Shipit needs the registered checkout and its trusted `build_scm` credential to fetch the exact deployed commit. It leaves a setup gap when the route, checkout, or credential is missing. A failed exact fetch ends the attempt with a gap.

Publish the plan with `--capability native-shell --checks-file checks.json` and the usual source, revision, environment, and review flags. Keep the reviewed procedure in `--instructions`. The checks file is a JSON array of up to eight entries with unique IDs and commands.

```json
[
  {
    "id": "health",
    "service": "api",
    "command": "/usr/local/bin/read-production-health",
    "expected": "healthy",
    "defect": "regressed"
  }
]
```

Review each command as a non-mutating production query. The procedure relies on the approved command and the provider's existing permission controls. The query must obtain its identifiers and value from the monitored system and print one JSON object with `deployment_id`, `revision`, `environment`, `service`, and `value`. Expected and defect values must differ. A free-form legacy plan still shows its schedule and decision history and needs reviewed executable checks before deployment monitoring can run.

The native role runs the approved foreground check in an owned checkout of the exact deployed revision. The daemon matches the native tool execution, complete output, reviewed signatures, and deployment scope. Missing or malformed evidence, nonzero exit, permission denial, unavailable credentials, and drift leave the affected check inconclusive. In a partial window, a separately evidenced defect can still create a linked Backlog task. Repeated observations of the same reviewed check and failure against the same deployment retain distinct evidence and reuse that defect task and its inbox entry.

`shipit tad list` shows the original due time, requested intent, launch intent, recorded observation time, outcomes, native evidence references, and any linked defect task. The observation timestamp records when the supervised execution finished and made its tool evidence available. A successful reservation followed by restart before launch records an inconclusive attempt. An uncertain process keeps ownership and prevents another attempt on the task. Shipit does not automatically repeat a consumed window. Other due windows with independent authority remain eligible once ownership permits them. New execution authority requires a newly reviewed plan or a decision on a separately missed, unsent window. Delivery stays complete and no automatic repair or rollback runs.
