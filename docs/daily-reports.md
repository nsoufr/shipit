# Daily reports

Run these commands from a registered repository or pass `--repo DIR` or `--project-id ID`.

```sh
shipit report daily --timezone America/Sao_Paulo
shipit --json report daily --date 2026-10-25 --timezone Europe/Paris
shipit report daily schedule set --at 08:30 --timezone America/Sao_Paulo
shipit report daily schedule enable
shipit report daily schedule show
shipit report daily schedule disable
shipit report daily published --inbox-id ID
```

With no date, the report covers the previous local calendar day. An explicit date uses `YYYY-MM-DD`. A report for today ends at the daemon's sample of the current time and is marked partial. At the start of the day it has no elapsed interval and omits metrics. Future dates are invalid. Choose an IANA timezone name such as `America/Sao_Paulo` or `UTC`. Omitting the timezone uses the project's stored schedule timezone, including when delivery is disabled. Projects without a schedule require a timezone for on-demand reports.

The report uses an inclusive start and exclusive end in UTC. Local calendar days follow timezone transitions and can span 23 or 25 hours, among other lengths. The default date skips a whole missing local day when the offset crosses the date line. Requesting a missing date explicitly returns `daily_calendar`. A rare offset change can split a local date into disjoint UTC intervals, such as October 30, 1988 in `America/St_Johns`. The daemon returns the same error for those reports because the metrics query covers one contiguous interval.

Reports use the same [phase metrics](metrics.md) as the CLI and overview. A complete calendar day describes the window. The JSON `metrics.caught_up` field describes whether its evidence was available at query time. A lagging result carries the evidence and source watermarks without metric values. Repeat the query to advance catch-up. Query errors and replay limits return an error without a report.

## Local inbox delivery

Setting a schedule for the first time records the local time and timezone with delivery disabled. Enable it explicitly. Editing an existing schedule preserves its enabled state. An identical edit or enable/disable replay keeps the same version and effective time. Initialization leaves daily delivery disabled.

Each delivery reports the previous representable local day under that schedule's timezone. When a local time occurs twice, the schedule uses its first occurrence. When a local time is skipped, delivery becomes due at the first valid later instant on the same local date. A date with no such instant has no slot. Delivery can occur after its due time as the daemon processes eligible schedules.

On startup and later ticks, the daemon considers only the latest due slot for each project. Older missed slots are skipped. A slot due at or after the active version's effective time is eligible. Re-enable or edit a schedule to authorize future slots under its new version. The latest published date stays with the project across schedule changes and prevents duplicate or older local dates from publishing after a restart, a timezone change, or a backwards clock adjustment. You can still query such dates explicitly.

The daemon uses local evidence even when execution is paused or the tracking service is unavailable. If the metrics lag or fail, the latest slot remains eligible for retry until a newer slot supersedes it. Publication saves the snapshot and its inbox notification together. The inbox item includes the report when it fits and always links to its immutable snapshot, including the original schedule version, timezone, UTC due and publication times, and evidence as-of and watermarks. New evidence changes later on-demand views. Viewing the original report leaves the inbox read and resolution state unchanged.
