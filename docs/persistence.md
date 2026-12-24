# Local persistence

The [daemon](daemon.md) owns the live bbolt database through `internal/store.Open`.
Pass a path inside an existing user-owned data directory. The directory must
prevent group and world writes. Database files, backups, and lock files are
created with mode `0600`. Shipit rejects symbolic links and multiple hard links
for those files. Parent directory symlinks resolve to the directory they point
to, including when the path contains `..` after a symlink.

Keep the database and its `<database>.lock` sibling in place while any Shipit
process might use them. Open, backup publication and restore coordinate through
an exclusive advisory lock on that sibling. Closing the store releases
ownership after active database transactions finish. A later owner reuses the
same lock file. Run those operations through the store API and reserve names
ending in `.lock` and names starting with `.shipit-store-` for the store.

## Write batches and schema

`Write` accepts namespaced record changes and the events describing them.
Writes with record changes require an event. Events can also be appended on
their own. bbolt commits the entire batch together, including the sequence
counter. Event IDs are scoped to one database, start at one, and increase in
commit order. `Events` resumes from an exclusive ID and applies a positive
limit. `Get` and `Events` return independent copies. A missing record returns
a nil value.

`WriteIf` checks record values inside the same write transaction. A nil
expected value requires that the record be absent. If any condition differs,
the transaction returns `ErrConflict` and leaves records and events unchanged.
`Scan` reads a limited number of records within one namespace in ascending
bytewise key order from an exclusive key and returns independent copies.

New databases use schema version 2. The version 1 fixture has the same records
and ordered event keys and derives the next ID from the last key. The upgrade
sets the bbolt event sequence and updates the version in one transaction.
Open checks the existing file and schema before opening it for writes. Empty,
incompatible, and structurally corrupt files cause an error and remain in
place. The file must contain every page required by the latest transaction.
The file can include additional preallocated space.

The [local inbox](inbox.md) uses namespaced records and atomic audit batches
in the same database.

## Records of the earlier workflow

Before project flows, Shipit ran a fixed workflow and recorded its Build and QA
stages, deployment probes, deliveries and monitoring windows. No version since
writes these records, and this one has no reader for them. It never changes or
deletes their rows, and `Backup` and `Restore` copy them:

| Namespaces | Records |
| --- | --- |
| `execution.builds*`, `execution.qa_*` | Build and QA stages |
| `deployment.*` | Deployment probes, attempts, facts and deliveries |
| `tad.*`, `tracking.tad_*` | Monitoring plans, schedules, windows and attempts |
| `pr.github_observation*`, `scm-publication*` | Pull request observations and publications |

A damaged row in these namespaces hides nothing else. The rest of the earlier
history keeps its readers: tasks with their pinned plan, pull request and stopped
state, human decisions, investigations, runs, claims, comments, artifacts, inbox
entries and events. A run or claim that names one of the retired stages still
lists, and startup recovery and
[claim release](cli.md#releasing-an-interrupted-runs-claim) treat it like any other
interrupted run. It can never launch again.

`execution.native_sessions*` holds the attempts and leases of the terminal bridge
that Task 81 removed. They are also kept and unread, and
[hold nothing](harness-execution.md#records-of-earlier-versions).

A task shows no delivery. No version stored one in the task row: earlier versions
added it when they read the task. A task edit keeps every other recorded field.

In `config.json`, a project's `build_scm` and `tad_offsets_seconds` settings have no
effect. A file that has them still loads, and Shipit writes them back unchanged when
it edits the project.

The schema version is the same, so the previous version can open the database again.

## Snapshots and restore

`Backup` writes one bbolt read transaction to a private staging file. Writes
to the live store can continue while the read transaction runs. Publication
requires a vacant destination. Keep the resulting database file to restore the
snapshot. The lock sibling carries no snapshot data.

Close the destination store before calling `Restore(destination, backup)`.
Restore holds the destination ownership lock, checks that any existing file is
private and available, copies the source under its native file lock, and
validates the copy, including its file length. A supported older snapshot is
upgraded in staging. The source is preserved and the original destination
remains available until publication.

The store syncs the staged file and publishes it with one rename in the
destination directory. It then syncs that directory. Errors before the rename
leave the destination untouched. `ErrPublished` signals that the rename
succeeded and the directory sync failed. Inspect the destination before
retrying. A process killed before publication can leave an unreferenced
`.shipit-store-*` file. Remove those files only when the directory is idle.

## Artifact files

Each artifact version references one file in the private `artifacts` child
of the configured Shipit data directory. Keep that directory in place while
Shipit is using it. The parent must be owned by the effective user and reject
group and world writes. The artifact child must allow its owner to read, write,
and search it. Shipit creates it with mode `0700` and content files with mode
`0600`. The artifact child and content files reject symbolic links. Content
files must be regular, privately owned, and
have one hard link. Filenames are derived from validated project, task, artifact
and blob IDs.

Shipit creates each body exclusively, syncs the file and its directory, and
rechecks the file under its configured directory, and then commits the
reference, version number and audit event in bbolt. Existing
content stays intact if a destination name is already occupied. The database
publishes the reference only after file sync succeeds. A crash or a failed
publication can leave an unreferenced file, including partial content. Shipit
attempts to remove a failed body when its name still identifies the file it
created. The files are private and inaccessible through artifact operations
without a committed reference. On database
write errors the file is preserved because the transaction may have reached
disk. The durability guarantees rely on the filesystem honoring file and
directory syncs.

The bbolt backup contains the metadata and audit events. Back up the matching
`artifacts` subtree separately. To take an online backup, snapshot the
database first, then copy the immutable artifact subtree. Additional files
from subsequent commits or failed writes are safe to include. Restore the
database and its matching files together into the destination's private data
directory before reopening it. A missing or altered artifact file fails
content verification.

The daemon streams uploads into the same private artifact directory.
Before bbolt can publish a version, the transport confirms the entire
declared body and cleans up an incomplete transfer through the existing
failed-write path. Export stages verified bytes separately in the client,
inside the selected destination directory. The client syncs the staged data,
publishes the filename with an exclusive hard link, and syncs the
destination directory. A pre-existing entry at that path stays intact.
