# Local tracking

The local `TrackingBackend` uses the existing open store supplied by its
caller. Use the project ID from repository discovery to register a project.
The main checkout and linked worktrees share that ID. A second create for the
same project ID returns `ErrConflict`.

Tasks belong to a project and receive a stable random 128-bit ID in lowercase
hexadecimal. Every task operation takes the project ID. Creating or listing
tasks in an unregistered project returns `ErrNotFound`. Looking up or updating
a task through another project also returns `ErrNotFound`.

Project names and task titles must contain a non-whitespace character. Text
fields accept valid UTF-8. Task creation copies the supplied original report
into the initial description. Updates replace editable fields. They can clear
the current description without altering the original report, task ID,
project ID, or creation time. The original report may be empty. Stored task
field names are case-sensitive. Local reads, listings, and updates return
`store.ErrCorrupt` if the `original_report` member is missing, occurs more
than once, or fails to decode as a JSON string with valid Unicode.
Rejected updates leave its record and audit events intact.
Priorities range from P1 (highest) to P4
(lowest). Zero in an input uses P4. [Todoist](todoist-tracking.md) uses the
reverse order: its priority 4 is P1. Labels retain their input order and case.
Each label must be nonempty and have no surrounding whitespace. Duplicate
labels are rejected.

Creation sets both timestamps in UTC and starts at revision 1. Updates
require the revision from a previous read or write. A successful update
increments the revision. The updated time stays at or after its previous
value if the clock moves backward. A stale revision or concurrent write
returns `ErrConflict`. Re-read the record before applying another edit.
Each committed mutation adds an event in the `tracking` namespace in the
same bbolt transaction as the record. Events contain the operation, project
ID, task ID when applicable, new revision, and timestamp. The tracking
backend owns the `tracking.projects` and `tracking.tasks.*` record namespaces.

## Listing

Project and task pages are sorted by ascending ID. A task page reads only
the requested project's tasks. Use an empty cursor for the first page and
pass back the returned `NextCursor` for the next page. An empty
`NextCursor` marks the end. Page size defaults to 50 and accepts 1 through
100. An invalid size or malformed cursor returns `ErrInvalid`. A cursor is
exclusive and scoped to its collection. It can be reused with a different
page size in the same collection.

Each page reads the current records. Edits preserve sort order because IDs
are immutable. A newly created record whose ID sorts before the cursor can
be seen by restarting the listing. Pagination seeks directly to the cursor
in the project's bbolt records and reads up to one item past the requested
page to determine whether there is a continuation.

## Comments and artifact versions

Comments are append-only. `AddComment`, `GetComment`, and `ListComments`
are part of the tracking interface shared by backends. Local comment IDs are
random 128-bit values and comment pages sort by ascending ID.

Open the local artifact operations with `OpenArtifacts(local, dataDir)` using
the configured absolute Shipit data directory. `CreateArtifact` records
version 1 and `AppendArtifact` adds the next integer version under the same
artifact ID. Each version has its own title, provenance, recorded time, size and
SHA-256 digest. The write consumes the supplied reader once. Concurrent
appends allocate versions in commit order and keep each accepted input.
Each version remains available by its exact version number. `ListArtifacts`
sorts the latest metadata for each artifact by ID. `ListArtifactVersions`
sorts the history by ascending version number up to the committed head. It
returns `store.ErrCorrupt` if a committed row on the requested page is missing
or invalid. `OpenArtifactContent` verifies the referenced file and returns a
read-only stream that the caller closes.

Every operation takes the project and task IDs. Pages use the same limits as
project and task pages and scope continuation cursors to the requested
collection. Other projects and tasks cannot resolve those IDs or reuse the
cursors. Neither comments nor artifacts edit the task's original report.

An empty provenance source is recorded as `unknown`. Callers can supply
`human`, `harness` or `external` when the source is known. An empty author or
reference means that detail was unavailable. A source reference records the
caller-supplied identifier. Recorded times describe local intake in UTC.
Artifact versions keep a nondecreasing recorded time if the clock moves
backward.

Comments and each artifact version commit their audit event with metadata.
Artifact events carry the stable ID and version. Comment events carry the
comment ID. Audit payloads omit bodies, titles, and provenance details.

## Task relationships

Use `GetTaskRelationships` to read a task's direct parent, children,
prerequisites and dependents from one graph snapshot. A task without a
parent has an empty parent ID. Lists are sorted by ascending task ID, and
the caller owns the returned slices.

`AttachTask(project, child, parent)` requires an unattached child.
`DetachTask(project, child, expectedParent)` removes the named parent link.
`ReparentTask(project, child, expectedParent, newParent)` replaces the
named parent link in one operation. Each parent argument names an existing
task. Every task reference resolves in the requested project. A missing
task or a task in another project returns `ErrNotFound`. Malformed IDs and
self-links return `ErrInvalid`.

`AddDependency(project, task, prerequisite)` makes the task wait for its
prerequisite. `RemoveDependency` removes that directed link. For cycle
checking, parents wait on their children as well. An edit that would make
a task wait directly or transitively on itself returns `ErrCycle`. This
includes a child depending on an ancestor and cycles that use both kinds
of links.

A request whose desired link state already holds succeeds without writing
an audit event. This covers attaching to the current parent, detaching
an unattached child, retrying a reparent to the current parent, adding
an existing dependency, and removing an absent dependency. All supplied
references must still be valid. If a parent change is needed and the
current parent differs from the expected one, the operation returns
`ErrConflict`.

Local tracking stores one `tracking.relationships` record per project
and treats an absent record as an empty graph. Concurrent edits compare
the whole record at commit and retry against the current graph when it
has changed. Accepted graph edits commit with one audit event containing
the project, source task, previous and new parent IDs or prerequisite
ID, and timestamp. Rejected operations and no-ops observe the graph
snapshot they checked. Relationship edits leave task revisions, content
and history intact.

The local representation reads and validates the whole graph and
rewrites it on each committed edit, so cost grows with the number of
relationships in a project. Reads reject persisted graph records with
invalid edges, unresolved endpoints or a completion cycle as
`store.ErrCorrupt`.

The [local workflow rules](workflow.md) describe phase changes and human
decisions.
