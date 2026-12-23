# Local harness execution

Codex autopilot card runs use an interactive terminal on Shipit's tmux server.
The daemon observes process start and exit, and the skill reports the card
outcome using its scoped `shipit task report` command. Terminal text has no
workflow authority. See [phase autopilot](flows.md) for scheduling and attachment.

For batch invocations, the daemon's trusted runtime constructs a `harness.Invocation` and calls
`daemon.Runner.Execute` with a prepared run and its revision. The runner shares
the daemon's resource manager and local store for every tracking backend. It
checks the exact ready worktree's ownership and detached commit, then commits
managed-attempt metadata with the one-time launch intent. Only the caller
receiving that successful write invokes the executable. The runner accepts an
absolute executable path, literal arguments and an explicit replacement
environment. It sets the working directory from the owned bundle. A runtime
using the executor must cancel its context and wait for the executor to
return before closing the store.

The synthetic adapter uses newline-delimited JSON. It recognizes
`{"type":"progress"}` and a single `result` with status `success` or `failure`
and optional opaque `continuation` containing `session_id` and `context`.
Complete unknown event types remain visible as unknown. Malformed lines,
unfinished lines, oversized lines, duplicate results and truncated stdout
prevent a valid result. A clean exit with no result has its own outcome.
Nonzero exit, launch failure, cancellation and timeout have distinct outcomes.
Output, statuses and continuation context are descriptive data. No continuation
operation or workflow action is provided here.

The runner drains stdout and stderr separately, retaining the first MiB of
each. It bounds individual stdout records at 16 KiB and persists at most 256
ordered event kinds followed by an overflow marker if needed.

A provider adapter may admit a longer record when it is tool or reasoning
progress that never carries the result. The adapter classifies a complete
record longer than 16 KiB from its first 4 KiB only. For Codex, the leading
members must be `type` (`item.started`, `item.updated` or `item.completed`),
then `item` with `id` and `type`, in that order, naming a command, file change,
generic (`tool_call`), MCP or collaboration tool call, web search, to-do list
or reasoning item. For Claude Code, the leading member must be `type` with
`assistant` or `user`, the messages that carry tool calls and results. The
adapter's ordinary decoder then validates the whole record, so status enums,
identities and pending items keep their rules. The turn can finish only
after every oversized `item.started` has completed. A generic tool call
requires a matching start and completion with the same item ID and tool name.
The record is observed as `oversized_progress`, and its raw bytes stay in the
stdout artifact. Such a record may be at most 512 KiB. Stdout capture is
limited to 1 MiB and its truncation already invalidates the stream, so a
ceiling of 1 MiB or more could never apply. 512 KiB is over 30 times the largest
record seen in practice and leaves half the capture for the rest of the stream. Anything else above 16 KiB stays invalid: a Codex agent
message, error item or turn record, a Claude result or system record, an
unfinished record, a record whose identity is not within the prefix in that
order, and any record above the ceiling. The runner adds no buffering,
because the record is already within the bounded capture.

The adapter
supplies known sensitive values and their expected encoded forms, avoids other
secret-bearing output and limits opaque context to non-secret identifiers.
Before artifact publication, the runner replaces known values and trailing
possible prefixes with zero bytes, including in malformed or truncated text.
It drops a continuation containing a known sensitive value. Arguments,
environment and decoder inputs are absent from execution metadata. Artifact
files are private, content verified and tied to the exact attempt by provenance.

`Runner.Get` reads the durable attempt, including ordered observations, process
outcome, output availability, and whether the exact capacity claim was released.
The process outcome and its audit event commit together after waiting. When
the daemon confirms either local start failure or reaping its direct child with
an absent private process group, the same transaction releases the exact
claim. After reaping the direct child, the daemon probes that group with
signal 0, never a real signal, every 50 milliseconds for up to five seconds
so descendants such as stdio MCP servers can finish exiting. Cancellation targets the direct child through its process handle. Pipe
draining has a separate short wait bound. Adapters must keep descendants that
use run resources in the private group and await them before exit. An occupied
or unqueryable group leaves ownership uncertain. A daemon restart does no PID
probing or new invocation. It uses the existing interrupted-run inbox and
retains the active claim when terminal proof did not commit.

A daemon death before artifact publication loses the in-memory prefixes.
Observations become durable with the terminal transaction. If the artifact
publication succeeded before that transaction failed, scoped artifact
versions can survive as evidence of captured output.
The daemon does not infer a terminal outcome from artifact contents. An output
publication failure is reflected by an unavailable stream and does not
prevent recording confirmed process termination or releasing capacity.

Workspace cleanup is an explicit resource-manager operation. Confirmed process
proof enables the existing owned cleanup checks. A dirty, ambiguous or
interrupted cleanup preserves the resource journal and cannot revise the
process outcome.

Autopilot releases a run's workspace inline when the run ends. A daemon sweep
every minute catches the releases that did not complete, such as after a
daemon restart or a release that exceeded its budget: it lists runs whose
managed attempt finished with released capacity while their resources are
still journaled, and calls the same `Release` for each with a 30 second
budget. Prepared runs that never recorded launch intent are never swept, so
an acquisition about to launch keeps its workspace. A card's current
continuation workspace is never swept either: the sweep applies the same
superseded-workspace rule as the inline cleanup, so only predecessors of a
newer eligible run are released. The sweep adds no ownership rule of its own:
an uncertain outcome, a dirty checkout or an interrupted removal is retained
exactly as before and is visited again on the next pass. Errors from a pass
are not surfaced; a persistently failing release costs a few `git`
subprocesses per minute until the operator resolves it.

## Codex adapter

`harness.DiscoverCodex` looks for `codex` on the daemon user's PATH. A
trusted caller can supply an absolute executable override for an isolated
fixture. A missing or unusable executable and an incompatible CLI interface
produce separate errors. Discovery runs only `--version` and `exec --help`.
Each probe has a three-second deadline, a 32 KiB stdout limit and a short
pipe drain bound. Shipit discards stderr and returns diagnostics without
provider output. Local command compatibility requires a recognized version
line and help that advertises the required options, including `never` under
`--color` and both supported modes under `--sandbox`. Event handling uses
the Codex 0.174.0 protocol as its reference. Discovery makes no claim about
login, account access, or the availability of a model.
[Non-interactive mode](https://learn.chatgpt.com/docs/non-interactive-mode),
[CLI reference](https://learn.chatgpt.com/docs/developer-commands?surface=cli#codex-exec).

The adapter passes `exec --json --color=never --sandbox=<mode>`, an exact
`--model=<value>` when configured, and the stdin prompt marker `-`.
The default mode is `read-only`. A trusted request can select
`workspace-write`. The runner starts in the existing owned worktree.
Codex applies its normal approval, user configuration and project trust
policies. Shipit supplies no trust-persistence, approval-bypass, policy-override,
extra-worktree, or arbitrary-argument options.

The adapter copies an explicit allowlist from the daemon environment. It
preserves `HOME`, `CODEX_HOME` and ordinary path, locale, XDG and desktop
session settings so Codex can use its native saved-session authentication
and session location. API-key and custom secret environment forwarding are
unsupported. Shipit does not read or copy native credential files. Native
Codex session persistence is controlled by Codex. Shipit sends at most 64 KiB
of prompt text through stdin, outside process arguments, environment and
durable execution metadata. Native Codex may retain its own conversation
history, and provider output can quote prompt text. Known sensitive output
literals use the runner's existing artifact and continuation scrubber.

Each invocation decodes one JSONL thread and one turn. It verifies the
UUID-shaped session identity, lifecycle order and item identity consistency.
Command, file change, MCP and collaboration tool items must report a status
from their provider enum that agrees with the item event's lifecycle stage.
Their remaining payload stays in the captured stdout artifact.
A successful or failed turn retains only the validated opaque session ID.
Warnings and individual tool failures remain observations. A stream error,
a provider notice of dropped events, or a reported model reroute blocks a
successful result. Codex JSONL provides no general effective-model
attestation. Shipit never retries the request with a different model or
provider. Unknown, malformed, incomplete or conflicting records, and oversized records other than the tool progress described above,
prevent acceptance. The runner's stdout and observation limits still apply.
[Codex 0.174.0 event types](https://github.com/openai/codex/blob/rust-v0.174.0/codex-rs/exec/src/exec_events.rs),
[Codex 0.174.0 JSONL emitter](https://github.com/openai/codex/blob/rust-v0.174.0/codex-rs/exec/src/event_processor_with_jsonl_output.rs).

Session identity and result are evidence about the invocation. See native resume below.

## Claude Code adapter

`harness.DiscoverClaude` resolves `claude` on the daemon user's PATH or a
trusted absolute executable override. Its only probes are `--version` and
`--help`. Each has a three-second deadline, a 32 KiB stdout limit, a short
pipe drain bound and sanitized errors. Discovery distinguishes executable
availability from CLI compatibility. Shipit supports Claude Code 2.x at or
after 2.1.337, validated by capability probes. The reference 2.1.337 is the
release whose local help was inspected. `--version` must be exactly
`X.Y.Z (Claude Code)` without leading zeros; an older release, another major
or unrecognized output is incompatible, and the error names the release found
and the range required. The adapter reports the detected release. Execution,
native resume and skill installation share this rule. The required flags and the allowed
values under each relevant option must appear in that help. Account access
and model availability require a native session and are outside discovery.
[CLI reference](https://code.claude.com/docs/en/cli-reference).

The adapter runs print mode with text stdin, verbose `stream-json`, and
`--permission-prompts=none` in the daemon's existing owned Git worktree.
It defaults to `dontAsk`. A trusted caller may select `acceptEdits`.
Claude applies its configured permission rules and denies actions that would
require an unanswered prompt. These are native permission modes. OS
isolation is a separate concern. Native print can activate project hooks and
MCP servers without the interactive workspace trust dialog. Only use it
with repositories trusted to load their native configuration. Ordinary
native print preserves access to saved login and skills. Shipit supplies no
trust, approval bypass or extra worktree flags.
[Headless mode and permission prompts](https://code.claude.com/docs/en/headless).

The child environment preserves `HOME`, `CLAUDE_CONFIG_DIR`, and the
allowlisted path, locale, XDG and desktop session variables. Native
configuration and session files stay with Claude. Token, API-key, provider
routing and model environment forwarding are unsupported. Shipit passes at
most 64 KiB of prompt text through stdin and excludes it from its argument,
environment and execution metadata. Native sessions and provider output
can retain conversation text. Known sensitive output literals and
continuations use the runner's existing scrubber.

An explicit model is passed as its exact `--model` value. The session's
inline settings use an empty `fallbackModel` array and
`switchModelsOnFlag: false`. Claude takes the entire fallback array from
the highest-precedence source that defines it. Managed settings remain
authoritative and may also govern model mappings. Shipit makes one
invocation and performs no model or provider retry. The decoder checks
concrete IDs against main-thread init and assistant records, treating the
`[1m]` suffix as a context modifier. A supported alias can resolve to a
provider ID, which must then stay consistent. The switching alias
`opusplan` is unsupported. Subagent messages, client-generated assistant
text and aggregate `modelUsage` do not identify the main-thread model.
A reported fallback with an explicit model, skipped-settings warning or
inconsistent main-thread model blocks success. These checks validate
available CLI evidence, with full effective-model attestation outside the
interface.
[Model selection and fallback](https://code.claude.com/docs/en/model-config),
[Settings precedence](https://code.claude.com/docs/en/settings#settings-precedence).

The decoder handles one session, validates record identities and checks the
init version, working-directory shape and permission mode. The init
`claude_code_version` must be a strict `X.Y.Z` compatible release equal to
the release discovery detected for that executable. It accepts
documented startup and post-result progress. The first result answers stdin.
Later results must have task-notification origin. Result indexes must
increase from zero across the complete stream. A coalesced empty result
leaves the follow-up turn open until its actual result arrives. Each result
must include `stop_reason`, which can be null. A success-shaped primary
result with zero turns needs `local_command` evidence to count as success.
A blocking prompt hook can produce a zero-turn result without that evidence.
Main assistant activity or a foreground tool heartbeat after a result opens
another turn. Subagent progress and hook heartbeats remain observations,
including a `SessionEnd` hook heartbeat after completion. Errors and tool
permission denials accumulate even after the first result. A known startup
failure before init can yield a failure without a continuation.
[Claude Agent SDK message and result reference](https://code.claude.com/docs/en/agent-sdk/typescript#message-types).

After bounded stdout parsing, the adapter's optional finalizer emits the
single normalized result with the validated opaque session ID. Provider
result frames are progress observations and remain available in raw stdout.
The normalized result occupies one slot in the existing observation budget.
If stdout is partial, malformed, oversized or truncated, the runner
discards the result. Unknown or conflicting records and an unfinished
Claude turn also prevent acceptance. Process proof and capacity release
remain independent of the output. Native resume and workflow decisions
are separate operations.

## Native continuation

`shipit session open <task>` opens the verified native conversation from a
prior managed run in that run's existing owned workspace. Resolve the project
from the current Git checkout or use `--project-id ID` or `--repo DIR` before
the task ID. `shipit session status <task>` shows the most recent handoff and
up to 32 selectable run IDs. It also lists up to 32 released runs, newest
kept: finished runs with a recorded session whose workspace is no longer
ready. Autopilot releases a clean workspace when its run ends, so its runs
appear there. A released run is display-only history; opening it is refused
because its original worktree is gone. When several runs can resume, use
`shipit session open --run-id ID <task>` to select an exact verified run.
The daemon uses the run's normalized continuation and the existing Git
registration and inode ownership checks. A modified, still-owned checkout can
be reopened for work in progress. Cleanup applies its own existing checks.
If the source repository or owned worktree is unavailable, inspect the
resource journal and Git registration. The daemon refuses the launch before
recording an attempt.

The daemon records a unique launch attempt, its exact task, run, adapter,
canonical session UUID and workspace revision before starting the provider.
The daemon holds the task and adapter/session keys together. Only the live
caller that committed intent may start the process or complete that attempt.
One private Unix socket stays open through the handoff. The daemon sends a
PTY master descriptor to the CLI. A separate POSIX session owns the PTY slave
as its controlling terminal and uses it for all three provider streams.
The foreground CLI uses its controlling terminal, temporarily changes its
line discipline to raw mode and restores the saved settings on return.
It copies terminal bytes, applies the initial size and relays SIGWINCH
through the PTY window-size ioctl on Linux and macOS. Keyboard control bytes
reach the provider through the slave. External interrupt, termination, hangup,
quit, suspend signals or loss of the control socket end the CLI attachment
and request cancellation through the daemon's live direct-child handle.
Shipit saves process metadata without capturing native terminal content.
A CLI killed before it can restore termios can leave the local terminal in
raw mode. Resetting that terminal is independent of the daemon's ownership
state. The daemon accepts up to four simultaneous native attachments so
metadata requests can still reach it.

A committed known start failure or a reaped direct child with an absent
original private group releases the exact hold. The group is probed for up to
five seconds after the reap. Cancellation still needs this
proof. A remaining or unqueryable group leaves an `uncertain` hold, even
when an exit code was observed. A daemon crash or loss of its terminal commit
leaves `launch_intended` durable, which can represent a live attempt or a
lost result. Run `session status` after a lost reply. There is no automatic
restart, restart-time PID check or force-clear. When proof never commits,
Shipit retains the hold and protects the owned workspace. A stale completion
cannot clear a newer attempt. A native exit leaves task decisions and workflow
as they were. Workspace cleanup is a separate operation.

Cancellation before the request is sent reports an interruption. If the
request was sent and cancellation interrupts the final reply, Shipit reports
an unknown outcome. Check `session status` for the durable result before
trying again.

This exclusivity covers Shipit-owned openings. Processes launched independently
and tools that detach from the provider's owned process group fall outside
the proof. Shipit uses only the following interactive entry points.

- Codex CLI 0.174.0 with `resume --no-daemon --cd <owned-worktree> <uuid>`.
  The explicit cwd selects the owned workspace. The embedded server stays
  with the interactive CLI. Shipit uses no picker, latest-session or fork
  option. [Codex CLI reference](https://learn.chatgpt.com/docs/cli/reference)
- Claude Code 2.x at or after 2.1.337, validated by capability probes, with
  `--resume <uuid> --permission-mode manual`.
  The documented manual/default permission setting enables native prompts.
  A session-configuring flag such as `--permission-mode` makes Claude refuse
  attachment to an already-running background conversation. Shipit sets
  `CLAUDE_CODE_DISABLE_AGENT_VIEW=1` and
  `CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1` only in the child environment.
  These controls disable agent view and supported background operations.
  MCP tasks, Monitor and independently detached tools have their own behavior.
  [Claude session behavior](https://code.claude.com/docs/en/sessions)
  [CLI reference](https://code.claude.com/docs/en/cli-reference)
  [Environment variables](https://code.claude.com/docs/en/env-vars)

Capability probes run fixed version and help commands on the daemon user's
PATH. Interactive resume preserves the existing native environment allowlist
including native config and authentication locations, with a validated TERM
from the CLI. Interactive permission prompts and saved settings remain with the
native provider. Shipit passes no model override, automatically retried request,
trust persistence, extra worktree or permission bypass. The local compatibility
check does not verify account access or the existence of the native transcript.
