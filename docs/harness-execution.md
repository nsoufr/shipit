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
process outcome. No remote providers, native session ownership, shell command
surface, scheduling or automatic retry are included.
