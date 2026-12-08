# Monitoring after delivery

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
