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
ceiling of 1 MiB or more could never apply. 512 KiB leaves half the
capture for the rest of the stream. Anything else above 16 KiB stays invalid: a Codex agent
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

Session identity and result are evidence about the invocation. See [Reopening an ended run](#reopening-an-ended-run).

When the launch profile sets `shipit_mcp` and the run has a card, the command
line carries the `-c mcp_servers.shipit.…` overrides of the
[card tools](mcp.md#registration) before the other launch settings. The server's environment is the one Codex
gives it, plus `SHIPIT_FLOW_CREDENTIAL` by name. Codex starts the server outside
its sandbox. The managed interactive session of a run gets the same overrides.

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
reopening a run and skill installation share this rule. The required flags and the allowed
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

When the launch profile sets `shipit_mcp` and the run has a card, the adapter
adds `--mcp-config=…` and one `--allowedTools=mcp__shipit__TOOL` for each of
the [card tools](mcp.md#registration), and the prompt gets one line that names
them. Discovery records whether `--help` offers `--mcp-config`; without it such
a run is refused before it starts. A run without the setting does not need the
option.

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
remain independent of the output. Reopening the run and workflow decisions
are separate operations.

## Reopening an ended run

A person can continue the conversation of an ended autopilot run, for Codex and
Claude, on macOS and Linux. It opens in an ordinary session on Shipit's tmux
server, from [Conversations](overview.md#reopen-an-autopilot-run) in the overview.
Without a usable tmux the daemon refuses: a session in the foreground would leave
the run's workspace unprotected.

The client names the project, the task, the run and the task revision that the
person reviewed. The daemon finds the rest in its own records and checks, in this
order:

1. The task is at the reviewed revision and no launched run occupies it.
2. The run's process ended, its result has a verified conversation ID, and its
   own workspace is still ready.
3. The harness on the daemon's `PATH` is a supported release and its help offers
   the exact resume form below.
4. The checkout is the one that Shipit made: the same Git registration,
   directories and inodes. Edits in it are fine.
5. No process of that harness runs in the checkout. A development server that the
   run left does not block it.

### One session, and what it holds

- The record of the session is committed before tmux is asked to start it. The
  same transaction reads the task, the run and the workspace again, so an open that
  races a workspace removal, an admission or another open has one winner.
- While the record is open, the run's workspace is not removed, whether by the
  cleanup of superseded workspaces or by request, and autopilot, `flow run` and
  `flow trigger` admit no run of the card. Dispatches and your other conversations
  are not affected.
- The session's name comes from the run, `shipit-resume-run_<id>`, so tmux refuses
  a second one. Opening the run again returns the same session. A conversation that
  is already open in another recorded session is refused.
- The hold ends when the record closes: with `x`, or when the daemon
  [observes the end](daemon.md#when-a-record-is-closed), also after a restart of the
  daemon or the computer. A tmux that cannot be asked closes nothing.
- A session that tmux no longer lists, and that the daemon cannot prove ended, keeps
  its hold. The overview shows it as lost, and `x` ends its record. The daemon refuses
  that while any process works in the checkout, or when it cannot look.
- If the daemon stopped while tmux was starting the session, the record has no
  tmux server yet. The next look at tmux confirms the session when it is listed.
  After three answers without it, the record closes.

The task and its workflow do not change. Input typed in the session is not
recorded.

### Commands and environment

- Codex 0.174.0 or later, without an upper limit, runs
  `resume --no-daemon --cd <workspace> [settings] <uuid>`. `--version` must be one
  `codex-cli X.Y.Z` line, and `resume --help` must offer the session ID operand,
  `--no-daemon` and `--cd`. A prerelease of 0.174.0 is older than it. The app server
  is embedded, so it ends with the session. Shipit uses no picker, latest-session
  or fork option.
  [Codex CLI reference](https://learn.chatgpt.com/docs/cli/reference)
- Claude Code 2.x at or after 2.1.337 runs `[settings] --resume <uuid>`, with
  `CLAUDE_CODE_DISABLE_AGENT_VIEW=1` and `CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1`
  for that process only, so its work ends with the session. MCP tasks, Monitor and
  tools that detach themselves have their own behavior.
  [Claude session behavior](https://code.claude.com/docs/en/sessions)
  [CLI reference](https://code.claude.com/docs/en/cli-reference)
  [Environment variables](https://code.claude.com/docs/en/env-vars)

The settings are the project's [launch settings](configuration.md#launch-settings)
for that harness and the task's phase, permission mode included. With `shipit_mcp`
they include the [card tools](mcp.md#registration) of the task in scope `session`,
with the harness name as actor; a Claude Code whose help lacks `--mcp-config` is
refused with `dispatch_card_tools`, and a server that no command line can name
with `dispatch_card_server`. The environment is
that of [every session the daemon starts](daemon.md#environment): no run credential
and no `SHIPIT_` variable except the directory overrides. The probes do not verify
account access or that the harness still has the transcript.

### What the process check cannot see

The check in step 5 looks at every process whose working directory is in the checkout
for one whose command line has a word that is `claude` or `codex`, or a path that ends
in it. On macOS it finds the processes with `lsof` and reads their command lines with
`/bin/ps`, so it also sees a Claude installed as a file named by its version, or a
harness that runs under `node`. It misses:

- a harness that was started by another name and shows no path to it;
- on macOS, one that only its arguments would tell, when `ps` fails;
- a process that left the checkout.

A check that fails does not stop the open. The check before a workspace is removed, and
before a lost session is ended, is stricter: any process in the checkout counts, and so
does a check that fails.

### Records of earlier versions

Until Task 81 the overview and `shipit session open` ran the harness on a terminal
that the daemon passed to them, with an attempt and two leases in the database.
These rows stay there and nothing reads them. One that was left `launch_intended` or
`uncertain` no longer holds its card or its workspace. The daemon that owned it has
stopped, but its harness may still run, so before the daemon removes the workspace
of an ended run it looks for a process working in it. When it finds one, or cannot
look, it keeps the workspace and tries again after the card's next run. The daemon log
names the run and the reason, once for each run while the daemon runs.

An earlier binary still opens the database. It sees the record of a reopened run as
an ordinary session record, which protects neither the workspace nor the card. End
these sessions before you go back to one.
