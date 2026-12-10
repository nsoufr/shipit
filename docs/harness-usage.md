# Harness token and quota accounting

Task 48 counts the tokens Shipit's harnesses use for a project and shows the
rate-limit windows the harnesses report for the account. This page records
what the pinned harnesses actually write, then how Shipit reads it. The
fixtures in `internal/usage` and `internal/conversations` are synthetic and
copy only these field names and shapes.

## What the harnesses write

Checked read-only on 2026-12-10 against Codex 0.174.0 and Claude Code
2.1.341, by listing field names and value types of their own session files
and the Claude Code executable's embedded SDK documentation. No session
content, path or value was copied, and no model was called.

### Codex rollouts

`sessions/YYYY/MM/DD/rollout-<time>-<uuid>.jsonl` under the Codex home. Each
line is `{timestamp, ordinal, type, payload}`, with `timestamp` an RFC 3339
string.

| Line | Fields used | Types |
|---|---|---|
| `session_meta` | `payload.id`, `payload.cwd` | string |
| `turn_context` | `payload.turn_id`, `payload.model` | string |
| `token_usage_record` | `payload.thread_id`, `payload.turn_id`, `payload.response_id`, `payload.model` | string; `model` can be empty |
| | `payload.usage.{input_tokens, cached_input_tokens, cache_write_input_tokens, output_tokens, reasoning_output_tokens, total_tokens}` | number |
| | `payload.turn_token_usage`, `payload.thread_token_usage` | cumulative, same members |
| `event_msg` with `payload.type` `token_count` | `payload.info.{total_token_usage, last_token_usage}` | same members; `info` can be null |
| | `payload.rate_limits.limit_id`, `.plan_type` | string |
| | `payload.rate_limits.primary.{used_percent, window_minutes, resets_at}`, likewise `secondary` | number; `resets_at` is Unix seconds; `secondary` is null in 0.174.0 |

Every `token_usage_record` carries a distinct `response_id`, one per model
response. `input_tokens` includes `cached_input_tokens`, `output_tokens`
includes `reasoning_output_tokens`, and `total_tokens` is input plus output.
In 0.174.0 the only reported window is the primary, with `window_minutes`
10080 (a week). A `token_usage_record` can belong to a sub-agent thread whose
`thread_id` differs from the rollout's own ID.

`codex exec --json`, which Shipit's managed runs use, prints
`thread.started` with `thread_id` and one `turn.completed` with
`usage.{input_tokens, cached_input_tokens, output_tokens,
reasoning_output_tokens}` and optionally `cache_write_input_tokens`. It has no
model, response ID or rate limits. Exec sessions also write a rollout.

### Claude Code transcripts

`projects/<directory slug>/<session uuid>.jsonl` under the Claude
configuration directory, with sub-agent transcripts in
`projects/<slug>/<session uuid>/subagents/agent-<id>.jsonl` (`isSidechain`
true). Each line has `type`, `timestamp` (RFC 3339), `sessionId` and `cwd`.

| Line | Fields used | Types |
|---|---|---|
| `assistant` | `message.id`, `message.model`, `requestId` | string |
| | `message.usage.{input_tokens, cache_creation_input_tokens, cache_read_input_tokens, output_tokens}` | number |
| | `message.usage.cache_creation.{ephemeral_5m_input_tokens, ephemeral_1h_input_tokens}`, `service_tier`, `iterations[]` | not used |

One API message is written as several `assistant` lines, one per content
block, each repeating the same `message.id` and the same usage. Messages
without a real model response use the model `<synthetic>` and zero usage.
The transcripts carry no rate-limit information. A `cost-state` line holds
Claude Code's own per-model totals and estimated cost; Shipit does not use it.

`claude --print --output-format stream-json`, which Shipit's managed runs use,
prints the same `assistant` messages with `session_id`, and
`rate_limit_event` lines with `rate_limit_info`. The executable documents its
members: `status` (`allowed`, `allowed_warning`, `rejected`), `rateLimitType`
(`five_hour`, `seven_day`, `seven_day_opus`, `seven_day_sonnet`,
`seven_day_overage_included`, `overage`), `utilization`, the used fraction of
that window (usually 0–1, above 1 when usage runs past the cap) and
`resetsAt` in Unix seconds, each absent when the server sent none, and always
absent for API-key, Bedrock and Vertex sessions. A per-window breakdown is
documented but its member name could not be confirmed without a model call,
so Shipit reads only the top-level members. Stream lines have no timestamp.

Interactive Claude sessions record no rate limits anywhere Shipit reads, so
Claude quota is known only from Shipit's own managed runs.

## How Shipit reads them

**Sources.** Tokens come from two places:

- the stdout artifacts the daemon recorded for its own managed Claude and
  Codex runs (at most 1 MiB each), read by the daemon on request through the
  `usage.runs` method. One request lists at most 20,000 run records, parses
  the stdout of the 200 newest runs that finished in the window within 1.5
  seconds, returns at most 8,000 records and keeps each run's latest report of
  each quota window. It marks the reply truncated when a bound stops it and
  counts an unreadable artifact as a skipped file;
- the harness session files that belong to the project, by the
  Conversations tab's rule: the conversation ran in one of the project's Git
  worktrees and its first user message names `Shipit task <id>`. Claude
  sub-agent transcripts of such a session belong to it too. Other projects'
  transcripts are not opened; Codex rollouts of other directories are read
  only up to their first user message.

**Records.** A Claude record is one `message.id`: `in` is `input_tokens` plus
`cache_creation_input_tokens`, `cache` is `cache_read_input_tokens`, `out` is
`output_tokens`. A Codex record is one `response_id`: `in` is `input_tokens`
less `cached_input_tokens`, `cache` is `cached_input_tokens`, `out` is
`output_tokens` (reasoning included). `total` is in + out + cache. The
vendor follows the harness: Claude is Anthropic, Codex is OpenAI. A Codex
record without a model takes the model of the rollout's latest
`turn_context`; otherwise the model is `unknown`. Records with zero tokens
are dropped. A record enters the window at its line's timestamp; a managed
run's records, whose stream has none, at the run's recorded finish time.

**Deduplication.** Each record has the harness's own identity: the Claude
`message.id`, the Codex `response_id`, or, for a managed Codex exec turn
that has neither, its thread and turn number. A record seen several times,
in one file, in several files or in both a run artifact and a session file,
counts once; copies that disagree keep the largest total. A managed Codex
exec turn is dropped when any session record of the same thread was read,
because the rollout itemizes the same responses.

**Untrusted input.** Files are read only beneath the store roots, never
through a symlink and never a FIFO. A line over 8 MiB is skipped and counted
as oversized, a file over 256 MiB is skipped, invalid JSON or an invalid
usage member is counted as malformed, and token counts above 2^40 are
malformed. One read opens at most 2,000 files per store and reads at most
1 GiB. Counts are never estimated: a record without the harness's own counts
is skipped. The report carries these counts under `sources`.

**No persistence.** The figures are computed on request and nothing is
written, so the daemon remains the only database writer and the database
schema is unchanged. The harness files are the durable source; re-reading
them is deterministic. To keep repeated reads cheap, each process caches
every file's parsed records under its device, inode, size and modification
time with the offset of its last complete line. A file that grows from the
same inode is read from that offset. A file that shrank, was replaced (new
inode) or changed without growing is read again from the start, so rotation
and truncation never double count. Records older than the window drop out
with their files; Claude Code's default 30-day transcript cleanup matches
the overview's 30-day window.

## Quota

Quota is account-wide, not per project, and is labelled that way. Shipit
shows only what a harness reported: a used percentage, its reset time and
when it was observed. Codex: the latest `token_count` rate limits among the
four newest rollouts of any directory (their last 1 MiB) and the project's
rollouts, observed at the line's timestamp; `window_minutes` 300 is the
5-hour window and 10080 the week. Claude: the latest `rate_limit_event` of a
managed run's stream whose `rateLimitType` is `five_hour` or `seven_day` and
which has `utilization` and `resetsAt`, observed at the run's recorded finish
time. Other window kinds are ignored.

A window is:

- `current` when observed within the last 15 minutes and its reset time has
  not passed;
- `stale` when observed earlier but its reset time has not passed: it still
  shows its figure and the observation's age, because usage in a window only
  grows until it resets;
- `unknown` when no usable report exists or its reset time has passed: the
  old figure no longer describes the window.

Observations dated more than a minute in the future are ignored. Percentages
are shown rounded down, so a window shows a warning exactly when its
displayed percentage reaches the threshold.

The overview warns when a known window's percentage is at or over
`quota_warning_percent` in the [configuration](configuration.md#quota-warning)
(default 80). A stale window still warns, with its age; an unknown window
never does.
