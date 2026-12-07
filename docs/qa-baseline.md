# Repository QA baseline

Set an exact `roles.qa` route in the Shipit configuration or project override.
The project must be enabled and have a registered local repository plus its
trusted GitHub upstream in `build_scm`. QA uses the repository and daemon
credential reference. It reads the actual base of the PR independently of
the Build publication target. A credential used only for QA needs read
access. Shipit keeps it out of the native prompt and check environment.

The daemon observes the tracked open PR, fetches its head through the upstream
PR ref, and creates a new owned detached worktree and a fresh native
conversation. It never runs baseline checks against the earlier released Git
source or reuses Build check logs. Fork repository identity is retained
alongside the upstream PR identity and the real head and base SHAs. A change
observed during the baseline leaves evidence attached to its original subject.

The versioned QA skill identifies validation commands from repository
instructions, build definitions and CI files. Each required command has a
repository path and line at the tested Git revision. The evidence artifact
records the matching native tool execution ID, exit status and output size.
The raw native output artifact contains the command receipt and its output.
Explicit omissions, missing or shortened output, and inaccessible source
citations remain visible. A receipt is evidence reported by the native tool.
Repository check discovery depends on the supplied repository context, and
these receipts do not establish that every possible required CI job was found.

Codex runs in workspace-write and Claude Code in acceptEdits under the
supported native policies. The verified Git checkout and native policies
do not provide a separate OS user or process containment boundary. Commands
may create generated files in the QA worktree. Shipit checks the detached
HEAD and tracked state and preserves suspect workspaces for inspection.

A completed baseline stays in QA. A failed or incomplete baseline with
confirmed process stop produces an inbox entry and can be retried with an
explicit Retry QA decision. A successful baseline releases execution capacity
and remains in QA for subsequent reviews. No baseline approves the PR or
advances to Ship. Interrupted runs retain available artifacts. When process
stop is uncertain, the workspace and execution claim remain held and the
daemon does not start a replacement.
