# Local harness execution

The daemon's trusted runtime constructs a `harness.Invocation` and calls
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
ordered event kinds followed by an overflow marker if needed. The adapter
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
claim. Cancellation targets the direct child through its process handle. Pipe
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
provider. Unknown, malformed, incomplete, oversized or conflicting records
prevent acceptance. The runner's stdout and observation limits still apply.
[Codex 0.174.0 event types](https://github.com/openai/codex/blob/rust-v0.174.0/codex-rs/exec/src/exec_events.rs),
[Codex 0.174.0 JSONL emitter](https://github.com/openai/codex/blob/rust-v0.174.0/codex-rs/exec/src/event_processor_with_jsonl_output.rs).

Session identity and result are evidence about the invocation. Native resume,
session ownership and workflow decisions belong to later tasks.
