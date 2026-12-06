# Local daemon

`daemon.Run(ctx, Config{DataDir: ..., RuntimeDir: ...})` owns the existing
bbolt store at `DataDir/shipit.db`. Callers supply both directories explicitly.
Use the resolved Shipit data directory for persistent state and a short
user-scoped runtime directory for local connections. The daemon creates missing
directories with mode `0700` and refuses to change permissions on an existing
directory. The runtime directory must be owned by the effective user with mode
`0700`. The data directory must be owned by that user with no group or other
write access. The store independently checks its database and lock files.

Both paths must be clean, absolute filesystem paths without symlink components.
Pass canonical paths when the system exposes a directory through a symlink.
Ancestors must be owned by the effective user or root. Shared writable ancestors
must have the sticky bit, which protects entries owned by the effective user.
The complete socket path is limited to 103 bytes for macOS and Linux.

The data and runtime directories may share a path or be nested. Startup rejects
a directory at or beneath any of the other directory's reserved filenames
(`shipit.db`, `shipit.db.lock`, `shipit.sock`, and `shipit.lock`)
before creating any filesystem entries. This comparison ignores case so the
same configuration rules apply on case-sensitive and case-insensitive volumes.

The daemon holds an exclusive flock on the private `RuntimeDir/shipit.lock`
file and holds the store's existing ownership lock. The runtime lock protects
one endpoint from daemons configured with different data directories. Store
ownership protects one database from daemons configured with different runtime
directories. The lock files persist across exits and the operating system
releases the locks when the process exits.

`RuntimeDir/shipit.sock` is reserved for Shipit. The daemon and client use only
Unix stream sockets. The private runtime directory protects the socket during
creation, and the daemon sets socket mode `0600` before serving. Startup
rejects non-socket and unsafe filesystem entries. To recover from an abrupt
exit, the runtime owner can reclaim a socket at the reserved path only when it
is owned by the effective user, has one link, and a Unix stream connection is
definitively refused. A successful or inconclusive probe leaves the socket
alone. Graceful shutdown cancels active connections, closes the listener, and
unlinks the socket only if the path still refers to the inode it bound. The
store and runtime lock are released after serving ends.

Filesystem permissions are the access control. Clients running as the daemon
user are trusted to use the API. The daemon assumes that root and the same user
keep the selected directories, their ancestors, and lock entries stable during
use. They should reserve the socket path and avoid racing socket replacement
against startup or shutdown. If a replacement already exists when cleanup
checks the path, cleanup leaves it in place.

## Health protocol

`daemon.Client{RuntimeDir: ...}.Health(ctx)` performs a typed compatibility
and readiness check. Each connection carries a single request and response.
Both are UTF-8 JSON objects terminated by a newline, with a maximum size of
4096 bytes per frame including the newline. Field names are case sensitive.
Extra or duplicate fields are invalid. The daemon uses a two-second I/O
deadline per connection and handles up to 16 connections at a time. Canceling
the caller's context interrupts connection I/O.

A version 1 request is `{"version":1,"method":"health"}`. The successful
response is `{"version":1,"status":"ready"}`. A response with an error
contains the daemon's version and an `error` code.

| Code | Meaning |
| --- | --- |
| `invalid_request` | The frame or request shape is invalid. |
| `unsupported_version` | The request names a positive version the daemon does not support. |
| `unknown_method` | The requested method is unavailable in the specified version. |

An interrupted or expired connection can close without a response. The client
reports `ErrUnavailable` for a missing or unreachable daemon, `ErrUnsafePath`
for an unsafe socket or path, and `ErrProtocol` when the peer's reply fails the
version 1 health handshake. A caller cancellation or deadline during a call
returns the corresponding context error.
