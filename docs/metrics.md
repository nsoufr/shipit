# Project metrics

`shipit metrics --project-id ID --from 2026-01-01T00:00:00Z --to 2026-02-01T00:00:00Z` reads the registered project's local evidence through the daemon. Use `--repo PATH` to select a project by checkout or put `--json` before `metrics` for the same data in a machine-readable report. The daemon accepts an inclusive start and exclusive end up to 366 days apart, with the end at or before its current time. The output uses UTC. Metrics remain available from the local database while a Todoist connection is down.

Each report identifies its observation time (`as_of`), highest classified source event (`evidence_watermark`, the lower of the checkpoint and the throughput cursor), and last committed source event in the same snapshot (`source_watermark`). The daemon classifies up to four batches of 512 retained log entries per request and saves project-scoped facts and each checkpoint together. An incomplete catch-up returns the watermarks and `caught_up: false`. Repeat the query to continue catch-up. When the checkpoint is current, the query reads a snapshot without acquiring the writer permit. Catch-up waits for the writer only within the request deadline. A completed report replays the requested project's retained facts, including evidence outside the output window. Replay accepts at most 250,000 records and 64 MiB of encoded values per request, including any second pass for legacy aggregation. A request that exceeds either limit returns `metrics_evidence_limit` without counts. It reflects the retained evidence at its watermark, so a probe that subsequently supplies actual deployment time can move a delivery into an earlier window. Timeouts return an error without partial counts.

## Workflow and delivery

Implementation, aggregate parents and external PR reviews have separate task totals. Time spent as an aggregate parent follows the audited periods in which a task has children. A leaf delivery uses the first scoped receipt for that task. An aggregate delivery uses scoped child-completion evidence and counts once per parent. Older unscoped aggregation events leave a history gap, with the surviving scoped receipt counted at its retained confirmation time.

A leaf delivery enters the window at actual deployment time when available. Otherwise it enters at the receipt's first confirmation for that task. The report exposes both cohorts. Lead time for this delivery cohort measures local task creation to actual deployment. Build cycle measures first audited entry into Build, including its initial queue, to actual deployment for implementation tasks. Missing or contradictory endpoints are unknown samples. An imported origin is unknown even though its explicitly recorded local intake starts a measurable local workflow interval. Parent completion has no comparable leaf lead time or Build cycle. Durations expose total seconds, measured samples and unknown samples.

The daemon clips successive audited phase/status intervals to the window. Queue, user wait and blocked durations use the corresponding recorded statuses. WIP includes queued, running, waiting and failed work in Shaping, Build, QA and Ship. It excludes backlog, monitoring, stopped and completed tasks. The report shows WIP immediately before the end and task-seconds accumulated inside the window. A recorded deployment receipt ends the local measured workflow interval at task confirmation, including when a project-scoped legacy receipt supplies that time for known parent history; a later audited rework decision or QA head change can reopen it. Rework counts the recorded Repair, Return to Shaping and Retry QA decisions. Current status and remote timestamps supply no historical transitions or decisions.

Deployment frequency uses distinct project-scoped deployment IDs. `actual` counts actual deployment times in the window and `first_observed` counts first confirmed observations in the window. `observed_without_actual` identifies the observed cohort with unresolved timing. Divide either count by the UTC window length to derive the corresponding rate. One rollout may satisfy multiple tasks from either population.

## Monitoring and production evidence

TAD metrics use the monitored delivery's task population. The project rollup includes evidence with missing task provenance, which also appears in `unclassified_tad`. Aggregate-parent monitoring totals are zero. Coverage uses originally due windows in the requested period, with separately reported setup gaps. A window canceled before it was due is excluded only when a superseded job has a valid UTC supersession time at or after schedule creation. Contradictory timestamps cause the query to fail. A window superseded at or after its original due time remains due. An older superseded window without that time contributes to the due count and to an explicit eligibility gap. Skipped and missed windows remain in the due cohort. A due window is covered when there is a complete, current, conclusive native monitoring attempt in retained evidence by `as_of`. A confirmed defect can therefore be an observed window. Outcome totals use attempt completion time in the requested period, independently of the due cohort.

Production defects use the first authoritative scoped observation of each linked defect task. Repeated findings that reuse the same link count once. Verified recovery measures detection to a strictly later, current, fully passed attempt on the same monitored task, deployment, revision, environment, service and reviewed check definition. A later result can measure recovery for the original detection window. A missing, historical, inconclusive, partial or differently scoped check supplies no recovery proof. The metrics do not attribute recovery to a later deployment without an existing authoritative link.

## Throughput intervals

The report's `throughput` section measures two intervals for implementation tasks:

- Ready to build → PR open: from the task's first audited entry into Build, the same start as Build cycle, to the PR's draft publication receipt.
- PR open → merged: from that receipt to GitHub's `merged_at` when the task's merge observation carries it, else to Shipit's first observation of the merge.

PR open is the time Shipit recorded a ready Build run's verified new draft-PR receipt, in the same commit as the Build outcome. That is normally seconds after GitHub created the draft. After a daemon restart, it is when reconciliation recorded the draft. A repair run that updates the existing PR records no new receipt. The merge end comes from the task's terminal GitHub observation, the same one that admits delivery. A `shipit merge` reply alone does not end the interval.

Each task contributes at most one sample to each interval. The counted PR is the one whose merge the task observed. Until it merges, it is the task's most recently published PR. That PR's first receipt opens it. A replacement PR, a repair run and a reopened task therefore stay one sample, and the measured opening follows the PR that actually merged.

A sample enters the window when its interval ends: PR open for the first interval, merge for the second. `shipit metrics` uses the report's own `[from, to)` window, which the `throughput` section repeats as `from` and `to`. The overview uses the trailing 30 days to the snapshot minute, in the same replay as its 7-day figures. Daily reports omit the section and keep their figures.

These samples are unknown:

- a missing Build start, a workflow history gap, or a receipt recorded before the Build start;
- a merged PR without a timed receipt: both intervals are unknown, at the merge time;
- a merge before the receipt, or a GitHub `merged_at` after Shipit first observed the merge.

A receipt without a recorded time that has not merged has no end, so it is not counted. Each interval reports `samples`, `unknown`, and `avg_seconds`, `p75_seconds`, `p90_seconds`, `p95_seconds` and `p99_seconds` over measured samples. Every figure is null when no sample was measured. Percentiles use the nearest rank: the value at position ⌈p·n/100⌉ of the sorted durations. The merge interval also counts `provider_merge_time` and `observed_merge_time`, the samples, measured or unknown, whose end came from GitHub's `merged_at` or from Shipit's observation.

Aggregate parents have no Build draft of their own and external PR reviews have no Shipit publication receipt, so neither interval applies to them. Their publications and merges are excluded, not folded into implementation. The human report prints durations with at most two units, largest first (`45s`, `52m`, `1h52m`, `1d02h`), and `—` for a figure without samples.

Receipts recorded before Task 47 have no recorded time, and none is inferred. A database whose metrics checkpoint predates these facts classifies its retained history again for them alone. The classification uses only each Build and PR observation event's own data, so it is deterministic and leaves the existing facts unchanged. A separate `throughput` cursor beside the checkpoint records its progress. Reports show `caught_up: false` until it reaches the checkpoint, and the lower cursor is the evidence watermark. A newer database's facts cannot be read by an older Shipit, which rejects the unknown fact members as corrupt.

## Tokens and quota

`shipit metrics` also reports `tokens` and `quota`. They are computed on demand and never persisted: the daemon reads the token usage in its recorded managed-run stdout for the window (`usage.runs`), and the CLI reads the project's task-attributed Claude and Codex transcripts without writing them. [Harness usage](harness-usage.md) describes the sources, the deduplication rule and the read bounds. They have no watermark and are not part of `caught_up`.

`tokens` covers the report's window: `from`, `to`, the grand `input`, `output`, `cache_read` and `total`, and `vendors`, each with `vendor` (`Anthropic` or `OpenAI`), the same counts and `models` (`model` and counts), most used first. `sources` counts what was read and skipped: `files`, `runs`, `records`, `duplicates`, `malformed` and `oversized` lines, `skipped_files` and `truncated` when a read bound stopped early, in which case the totals are partial. Tokens are only what a harness reported; nothing is estimated.

`quota` is the harness accounts' rate-limit windows at `as_of` (the time of the command), with `scope` `account`: it does not depend on the project or window. `harnesses` lists `claude` and `codex`, each with the `5h` and `week` windows. A window's `state` is `current`, `stale` or `unknown`; a known window adds `used_percent`, `resets_at` and `observed_at` exactly as the harness reported them. The human output prints both sections after the persisted metrics.
