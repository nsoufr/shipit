# Linux systemd user service

Shipit uses a running systemd user manager in the invoking user's session.
It calls `systemctl` from an absolute search result in `PATH` with
`--user --no-pager --no-ask-password` and fixed arguments. The implementation
uses the structured `show` properties available in systemd 252 and the
same interfaces documented in systemd 262. The systemd 252 and 262 unit
parsers and a synthetic user manager exercise this contract in isolated
containers.
Native user-manager execution remains a Task 44 requirement. See the
[systemd 252 systemctl manual](https://www.freedesktop.org/software/systemd/man/252/systemctl.html)
and [current systemctl manual](https://www.freedesktop.org/software/systemd/man/latest/systemctl.html).

## Unit ownership and installation

The persistent unit is `shipit.service` in the user unit search path.
Shipit requires a clean absolute unit directory owned by the effective user
with group and other write access disabled. Ancestors may belong to root or
the effective user. Shared writable ancestors require the sticky bit.
Symbolic links in the unit directory path and ASCII controls in the unit
directory name are rejected. The line-oriented property output cannot
represent a fragment path containing a newline. Pass the same manager-searched
`--unit-dir` to each action when using an override. See the
[current systemd.unit manual](https://www.freedesktop.org/software/systemd/man/latest/systemd.unit.html)
and the [systemd 252 property renderer](https://github.com/systemd/systemd/blob/v252/src/shared/bus-print-properties.c).

The managed file is a private regular file with mode 0600, one link and a
content checksum. Shipit stages the entire unit in the same directory and
publishes it with an exclusive link. The checksum identifies edits within
the same-user filesystem trust boundary. As for the daemon directories,
the caller and root must keep the selected directories and files stable
during operations. Installation preserves existing definitions with
different contents and rejects conflicting units. Manager checks require
the canonical unit ID and the matching fragment.
Symlinks, hard links, edited units, masked units and alternate definitions
are conflicts.

Shipit accepts an empty manager drop-in list or Fedora's service-wide
`/usr/lib/systemd/user/service.d/10-timeout-abort.conf` as its sole entry.
For the Fedora policy, Shipit requires the manager to report
`TimeoutStopFailureMode=abort` and verifies the file's contents. The file and
its directories through `/` must be root-owned, with symlinks and group or
other write access excluded. The policy file must be regular with one link
and at most 32 KiB. It must contain only the `[Service]` section and the
`TimeoutStopFailureMode=abort` assignment, with optional ASCII comments,
blank lines, and spaces or tabs around those lines. Additional, missing or
ambiguous drop-ins and other settings are conflicts, including overrides of
commands, environment, and readiness. A stale definition still requires
explicit install and reload before a lifecycle operation.
[systemd.unit drop-in rules](https://www.freedesktop.org/software/systemd/man/latest/systemd.unit.html)
[systemd.service timeout failure modes](https://www.freedesktop.org/software/systemd/man/latest/systemd.service.html#TimeoutStartFailureMode=)

The unit passes the absolute Shipit executable and the resolved config,
data and runtime paths as separate `ExecStart` words. The `:` prefix
disables environment substitution. Double percent signs protect literal
percent signs, and systemd's quoted C escapes preserve spaces, quotes,
backslashes and control characters in arguments. Paths must be valid UTF-8
and contain no NUL. Byte escapes preserve supplementary-plane Unicode
noncharacters in arguments when systemd rejects the `\U` form.
Install rejects executable paths with quotes, backslashes, ASCII control
characters, glob characters or Unicode noncharacters before writing a unit
or contacting the manager.
The configuration directory is resolved with the CLI's existing precedence
and component ordering. The installation captures paths and reads no
configuration contents or credentials. See
[systemd.service command lines](https://www.freedesktop.org/software/systemd/man/latest/systemd.service.html#Command%20lines),
[systemd.syntax quoting](https://www.freedesktop.org/software/systemd/man/latest/systemd.syntax.html),
the [systemd 262 escape decoder](https://github.com/systemd/systemd/blob/v262/src/basic/escape.c),
and the [systemd 262 command parser](https://github.com/systemd/systemd/blob/v262/src/core/load-fragment.c).

After publication, installation asks the manager to reload and verifies
the unit. Repeating install with the same bytes and a current manager
definition returns the existing file. If reload or verification fails, the
file remains on disk and the CLI reports failure. An explicit install after
reconciling manager availability can complete registration from the same
file. The unit declares `WantedBy=default.target` for explicit enablement
through the user manager. The install command performs publication and
reload only.

## Readiness

`Type=notify` and `NotifyAccess=main` make systemd wait for the daemon
process itself. The generated command uses `daemon --systemd-notify`.
After opening the exclusively owned bbolt store and binding and protecting
the Unix listener, the daemon sends `READY=1` through the manager-provided
filesystem or Linux abstract `NOTIFY_SOCKET`. A failed notification
causes startup to fail and the daemon releases its owned resources.
An ordinary foreground daemon keeps its existing startup behavior.
See the [systemd.service startup contract](https://www.freedesktop.org/software/systemd/man/latest/systemd.service.html)
and [sd_notify wire protocol](https://www.freedesktop.org/software/systemd/man/latest/sd_notify.html).

Systemd's start and stop jobs use their normal blocking behavior with
`--job-mode=fail` to preserve a conflicting queued job. Shipit checks the
unit again after each job. A successful start observes `active/running`
with a main PID and no queued job. The existing active state can also
satisfy a start request. A successful stop observes `inactive/dead` with
no main PID or queued job. Shipit checks that the activation state and substate
agree for the notify service. `failed/failed` is recoverable when it has no
main PID or queued job. Systemd represents the absence of a main PID with
zero and excludes PID 1. Main PIDs must be below Linux's maximum allocation
limit of 4,194,304. Observed transitions and queued jobs report `pending`.
See the [systemd 252 service states](https://github.com/systemd/systemd/blob/v252/src/core/service.c#L44),
the [systemd 262 service states](https://github.com/systemd/systemd/blob/v262/src/core/service.c#L75),
and the [Linux PID limit](https://github.com/torvalds/linux/blob/v6.12/include/linux/threads.h#L30).

Manager start and stop timeouts are 15 seconds. Fedora's policy sends the
watchdog signal when shutdown times out and systemd applies its abort
timeout before the final kill signal. Shipit allows
20 seconds for a job or reload, three seconds per property query and one
second for the readiness datagram. Shipit retains up to 32 KiB per
systemctl stream and discards excess output. After systemctl exits, the
streams have up to 250 milliseconds to close within the command budget.

## Failure results

| Error code | Exit | Meaning |
| --- | ---: | --- |
| `service_unsupported` | 1 | The Linux service command requires Linux. |
| `service_path`, `service_executable`, `service_unit_file` | 1 | A path, executable or filesystem operation is unusable. |
| `service_conflict` | 6 | A local file or manager definition conflicts with the Shipit unit. |
| `service_manager_unavailable` | 3 | systemctl or its systemd user session is unavailable. |
| `service_manager_timeout` | 3 | A manager observation or its output streams exceeded their time budget. |
| `service_manager_output`, `service_manager_command` | 1 | The manager returned invalid or oversized output or failed the command. |
| `service_not_installed` | 5 | The managed file and manager definition are absent. |
| `service_unregistered` | 1 | The file is present and its manager definition is absent or stale. |
| `service_pending` | 1 | A queued job or state transition is in progress. |
| `service_failed` | 1 | The manager observed a failed daemon unit. |
| `service_unexpected_state` | 1 | A completed job produced a different service state. |
| `service_uncertain` | 7 | A dispatched operation or its confirmation was interrupted. |
| `canceled` | 130 | The caller interrupted an operation before dispatch. |

The manager session check uses a separate structured version query after
a failed unit query. A systemctl subprocess terminated by a signal during
preflight reports `service_manager_command`. A signal that terminates the
mutation or confirmation subprocess reports `service_uncertain`. An output
stream that remains open past its deadline reports `service_manager_timeout`
during preflight or `service_uncertain` after dispatch. These interruption
results also apply when output exceeds the stream limit. Oversized output
from a normally completed command reports `service_manager_output`. Shipit
still checks unit state after a normally completed start or stop job.
Raw systemctl output stays out of CLI diagnostics.
The unit's startup and shutdown errors can be inspected in
`journalctl --user -u shipit.service`. An interruption after dispatch
may leave the job in progress or completed. Shipit sends a lifecycle
mutation once and reports any observed state and local publication
separately. A subsequent status query can reconcile the manager state.
