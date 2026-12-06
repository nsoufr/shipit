# Local inbox

The inbox uses the existing daemon-owned store. Its storage API lives on
`tracking.Local` and is independent of the configured tracking backend.
A project must have a local project record with a single canonical `id`
matching its storage key. A task association uses the stable Shipit task ID
in that project’s local metadata. Entries for a whole project can omit the
task. Reads use local metadata and work offline.

`CreateInboxEntry` assigns a random 128-bit ID and records its project,
optional task, kind, message, provenance, action hint, and artifact
references as immutable context. Provenance can name a source, author, or
external reference. Action hints and external text are display data.
Evidence bodies stay in the artifact store. An inbox reference identifies
an exact committed artifact version of the associated task. Later artifact
versions leave earlier references intact. Reading inbox entries validates
artifact metadata without opening the evidence files.

Kinds cover decisions, shaping handoffs, findings, interrupted runs,
integration failures, missed TAD, defects, and notifications. The message
must contain non-whitespace text and fit within 8 KiB. Hints and provenance
references are limited to 1 KiB each. Author and actor labels are limited
to 256 bytes, the optional resolution note to 2 KiB, and artifact references
to 16 distinct versions per entry. Text is UTF-8.

## Reading and resolving

`GetInboxEntry` and `ListInboxEntries` are read-only. Creation produces an
unread, unresolved entry at revision 1. An explicit
`AcknowledgeInboxEntry` records the first reader. An explicit
`ResolveInboxEntry` records a disposition of `acknowledged` or `dismissed`
with the resolving actor and optional note. Either operation can come
first. The entry retains the actor, timestamp, and revision for each
accepted action. Actor labels describe the caller-supplied audit identity.
Workflow authorization is handled by the [task workflow](workflow.md).

Both updates require the current positive inbox revision, even for
no-ops. At the current revision a repeat read preserves the first reader.
An exact repeat of a resolution, including its actor and note, returns the
existing entry. Changing an existing resolution conflicts. No-ops use
neither a clock nor a write transaction. A concurrent write that changes
any compared record returns a conflict with no automatic retry.

A state change increments the revision and commits the inbox row and one
audit event in the same store transaction. The event identifies the scope,
entry, action, timestamp, and revision. Times are recorded in UTC. A clock
that moves backward keeps the last committed timestamp, with revisions
preserving action order when timestamps are equal. Zero and unencodable
times fail the write. Stored creation, update, and receipt times must be
exactly representable at nanosecond precision. Fractional digits beyond
the ninth are allowed when they are all zero. The original message remains
available after both updates.

## Listing

Pages use ascending entry IDs. The default page size is 50 and the maximum
is 100. The unread filter selects entries without a read acknowledgement.
The unresolved filter selects entries without a resolution. With both
filters set, an entry must meet both conditions. Cursor tokens are scoped
to the project and both filter flags. The page size can change between
requests.

Each call examines at most 101 rows, including a lookahead row. A selective
filter can return a short or empty page with a continuation. Continue until
the cursor is empty. Pages reflect current state, so changes between requests
can affect membership. Rows examined by the query are schema-checked even
when they fail the filter. A damaged row or referenced record fails the
operation without modifying the store.
