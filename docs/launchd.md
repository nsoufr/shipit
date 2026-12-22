# macOS launchd user service

Run the service commands as the logged-in user from that user's Aqua
session. Shipit checks the real and effective UID, the caller's manager
UID and the manager name before using the domain `gui/<uid>`. Root, a
mismatched UID, headless sessions and other launchd contexts are rejected.
The adapter uses `/bin/launchctl` with individual arguments.

## Installation and login

`shipit service install` publishes
`~/Library/LaunchAgents/com.contribyard.shipit.plist` in the local
account's home directory, then registers it with `launchctl bootstrap`.
To place the definition elsewhere, add `--unit-dir DIR` and use that absolute
directory for all four service commands. Registration uses the explicit
plist path and the same fixed label in the current Aqua manager. A different
directory does not isolate the label. The default directory is searched by launchd at GUI login.
An override outside that search directory requires an explicit install
in the new session.

On macOS the daemon also searches `/opt/homebrew/bin` and `/usr/local/bin`
after the directories on its inherited PATH. This lets the LaunchAgent find
tmux and Codex installed through Homebrew.

The agent has no launch triggers. Registration and later GUI login leave
the process stopped until an explicit start. The definition contains the
absolute executable and literal, saved configuration, data and runtime
arguments. It carries no configured credentials. Spaces, single quotes,
shell metacharacters and XML punctuation are ordinary path characters.
Control characters, double quotes, backslashes, invalid UTF-8 and Unicode
noncharacters in these arguments are rejected before publication because
the legacy observation must represent the same arguments unambiguously.

Shipit requires an owned, private regular file and trusted directory
ancestors. A synchronized staging file is linked into place without
replacing an existing definition. Repeating an identical installation
reuses that file and, if already registered, the current registration.
A competing installer can reuse a newly published file after checking its
ownership, exact bytes and current registration. An owned private file
with two links gets one fresh check after 50 milliseconds to allow
staging cleanup. An extra link still present at that check is a conflict.
A foreign, edited, linked or unsafe definition is preserved.

Each install can send one bootstrap request. After a normal rejection,
Shipit reports installed only if a fresh observation establishes an exact
registration and the owned file still has the requested bytes. Installed
describes the observed state of the service. A manager rejection can leave
a published plist with an unregistered status.
Administrative disablement may cause such a rejection. Shipit preserves
launchd eligibility and approval settings. It uses neither launchd
enablement nor a login-time launch trigger.

## Lifecycle and readiness

`start` requests a single `kickstart` for the owned agent and waits for
readiness. A fresh `service.identity` request to the saved private socket
must return the definition identity and the daemon's own PID after the
daemon opens the bbolt database and activates the socket. Shipit checks
that PID against launchd and observes the same managed PID again. A
foreground health response, cached PID, manager request acceptance or stale
socket alone cannot establish readiness.

During startup, an owned socket in the private runtime directory may
briefly retain its initial mode. `status` reports pending at that point.
`start` polls for activation and connects only when the socket has mode
`0600`. If readiness is still unconfirmed at the deadline, `start` reports
pending readiness and an uncertain result when it sent a kickstart.
After an accepted kickstart, an unchanged previous exit status without a
PID can precede a delayed launch. Start waits within the readiness budget
until it can confirm startup, observe a changed last exit status, or see
a live PID followed by an exit. Either form of exit evidence yields
`stopped` with `service_unexpected_state` for a clean exit or `failed`
with `service_failed` for a failed exit.

`stop` asks launchd to send SIGTERM to the owned job and waits for it to
leave the running state. Shipit checks any reachable socket identity before
sending the signal. If the owned socket is still awaiting its private
mode, stop reports pending without signaling. An unavailable socket
prompts a fresh manager observation. Stop reports an observed exit
without signaling and can signal the original job if its PID remains
live. A changed live PID during confirmation leaves stop pending. The
stop preserves the plist and registration. A stopped agent
can be started again. The daemon handles SIGTERM by closing its socket
and database. A failed exit remains a failure. Service lifecycle leaves
project execution and backlog unchanged.

`status` reports a missing installation, a published but unregistered
definition, a registered dormant agent, pending readiness, a confirmed
running daemon, or an observed failure. A fresh manager observation of an
exited job supersedes its earlier socket proof. A changed live PID leaves
status pending while start can poll for fresh identity and confirmation.
Conflicting registrations and unsupported or unreachable managers are
errors.

## Observation and bounds

The adapter consumes the backward-compatible legacy `launchctl list <label>`
single-job format. It checks the label, Aqua restriction, executable and
complete argument vector against the owned plist. It validates the job
fields it accepts and fails closed if the form changes. A rejected targeted
query requires a complete valid `launchctl list` table before Shipit
reports absence. If registration appears after the initial file lookup or
between the targeted and full listings, each service command can re-read
the owned plist once and confirm the registration with a fresh manager
query. The full table has tab-delimited fields and unique literal job
labels. Its status field contains an exit code, a negated signal number, or a
legacy placeholder (`-` or `???`). The single-job response carries a Darwin
wait status and may include a `TimeOut` field encoded as an unsigned
32-bit decimal integer. An earlier exit is history while a PID is present.
A running PID is checked against the daemon socket. The adapter does not parse
`print`, `print-disabled` or localized diagnostics.

The process reports its own PID and a deterministic identity derived
from the saved arguments and plist path. The identity is public. The
private runtime directory, socket permissions and same-user trust model
are described in the [daemon documentation](daemon.md). Reserve the agent
label and its file for Shipit, and avoid external launchctl replacements
during service commands. The legacy observation does not offer an atomic
compare-and-mutate operation or kernel peer credential proof.

Queries have a three-second budget, operations have a 20-second budget,
and readiness and shutdown polling have a 15-second budget. Standard
error is limited to 32 KiB for every command. Standard output is limited
to 32 KiB except for the full job listing, which has a 256 KiB limit.
Unexpected, oversized or interrupted output cannot establish absence or
success. Interrupted mutations and expired confirmation can leave the result
uncertain. Inspect status before another change. Shipit does not retry a
mutation or remove the plist or socket to compensate.

This contract uses the current macOS 26-series documentation for
`launchctl` and `launchd.plist`, including the distinction between
legacy list compatibility and newer diagnostic output. Validation in Task 11
uses synthetic launchctl processes and a real Shipit daemon and store.
Native login-domain behavior, legacy output on supported releases, plist
registration, start, stop and relogin still require native execution in
Task 44.

[Apple Terminal User Guide](https://support.apple.com/guide/terminal/script-management-with-launchd-apdc6c1077b-5d5d-4d35-9c19-60f2397b2369/2.15/mac) ·
[Apple Developer Guide to Launch Agents](https://developer.apple.com/library/archive/documentation/MacOSX/Conceptual/BPSystemStartup/Chapters/CreatingLaunchdJobs.html) ·
[macOS launchctl(1)](https://man.freebsd.org/cgi/man.cgi?apropos=0&manpath=macOS+26.7&query=launchctl&sektion=1) ·
[macOS launchd.plist(5)](https://man.freebsd.org/cgi/man.cgi?apropos=0&manpath=macOS+26.7&query=launchd.plist&sektion=5) ·
[Apple legacy launchctl formatter](https://github.com/apple-oss-distributions/launchd/blob/main/support/launchctl.c#L2731-L2776) ·
[Apple legacy TimeOut validation](https://github.com/apple-oss-distributions/launchd/blob/main/src/core.c#L2654-L2663) ·
[XNU wait status](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/sys/wait.h#L109-L149) ·
[XNU signal numbers](https://github.com/apple-oss-distributions/xnu/blob/main/bsd/sys/signal.h#L75-L132)
