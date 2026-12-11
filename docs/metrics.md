# Project metrics

Run `shipit metrics --project-id ID --from 2026-01-01T00:00:00Z --to 2026-02-01T00:00:00Z` against the daemon. Use `--repo PATH` to select a project by checkout or put `--json` before `metrics` for the machine-readable report. The UTC window includes its start and excludes its end, spans at most 366 days, and ends at or before the daemon's current time. Metrics use the effective flow even while a repository edit awaits acceptance. They remain available from local evidence while Todoist is unavailable.

## How figures are counted

The report lists each current phase in declaration order, including empty phases. Each phase has the following figures.

| Figure | Evidence |
| --- | --- |
| Phase time and time by status | Seconds spent in each audited phase and status, clipped to the window. An open interval ends at the window boundary. All six statuses appear, including Complete. |
| Throughput | Audited exits to a different phase during the window. Each departure counts, including a later departure after a return. A status change within the phase leaves throughput unchanged. |
| Queue | Cards in Queued immediately before the window end. Time spent queued also appears in the status breakdown. |
| Autopilot runs | Managed skill runs with recorded launch intent during the window, including runs requested by a phase script with or without a card. The phase is the one the run was bound to. |
| Autopilot failures | Managed attempts with a durable unsuccessful harness outcome, a failed card report, or a card-bound attempt that finished without a card report. The attempt counts once at its recorded finish, so its start may be in an earlier window. |

Lead time measures creation to the first audited entry into the current flow's configured done phase, independent of status. The first entry must fall in the window. A card created in the done phase has a zero-duration sample. Later entries after reopening leave the original sample in its original window. All cards with audited activity contribute, including aggregate cards and external reviews. The figures describe movement through the flow.

A known intake can establish a phase interval for an imported card, but its original creation time is unknown. An inconsistent transition leaves the preceding unproven interval unmeasured and can make the task's lead time unknown. Tasks observed already in the done phase without an entry event have no dated lead-time sample. Reports count imported origins, workflow gaps, and unknown lead-time samples separately. The current phase list governs the report, so events in a former phase remain in history and can help establish timing when a card enters a current phase. Runs that never recorded launch intent and attempts without a durable finish have no dated failure sample.

## Evidence and historical reports

Each response includes an observation time and source and evidence watermarks. The daemon advances the phase checkpoint in up to four batches of 512 retained events per query. An upgrade derives phase facts from the original audit events and leaves legacy facts and snapshots intact. A lagging response carries watermarks with `caught_up: false`. Repeat the query to advance catch-up. A current checkpoint uses a read-only snapshot. Replay accepts at most 250,000 records and 64 MiB of encoded evidence. A timeout or `metrics_evidence_limit` error returns no aggregate values.

The overview and daily report use this projection with their respective windows. Previously published daily reports retain their original figures and presentation. Delivery, deployment, PR publication and monitoring records remain available through existing task and evidence views.

## Tokens and quota

`shipit metrics` also displays task-attributed harness tokens for the requested window and the account-wide quota observations. The overview shows token usage over 30 days. These figures are calculated on demand from retained harness data and are independent of the metrics watermark. Quota shows the use and reset time the harness reported, including the reported observation age for stale data. See [Harness usage](harness-usage.md).
