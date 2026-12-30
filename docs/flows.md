# Project flows

A flow lists a project's phases in board order and names the phase that counts as
done. New cards start queued in the first phase, or in the one given by
`task create --phase NAME`. The default statuses are `queued`, `running`,
`waiting_for_user`, `blocked`, `failed` and `complete`.

## Choose a flow

A project without a selection uses the built-in `default` flow: Backlog, Shaping,
Build, QA, Ship and TAD, with Ship as the done phase and no autopilots. The
[six-phase example](../examples/six-phase/README.md) adds optional autopilots and
provider scripts.

Define your own flows in `config.json`, and select one in the project's entry:

```json
{
  "version": 1,
  "flows": {
    "review": {
      "phases": [
        {
          "name": "intake",
          "skills": {"inspect": "skills/inspect/SKILL.md"},
          "autopilot": {
            "skill": "inspect",
            "harness": "codex",
            "default": "off",
            "retries": 5,
            "backoff": "1m",
            "timeout": "30m"
          }
        },
        {
          "name": "verify",
          "worktree": "main",
          "statuses": ["queued", "em_revisao", "complete"],
          "watchers": [
            {
              "script": "./watch-review",
              "args": ["$task_id"],
              "interval": "5m",
              "timeout": "30s",
              "statuses": ["em_revisao"]
            }
          ]
        }
      ],
      "done": "verify"
    }
  },
  "projects": {
    "<registered project ID>": {"flow": "review"}
  }
}
```

| Field | Rule |
| --- | --- |
| Flow, phase and skill names | Start with a lowercase ASCII letter, at most 32 letters, digits, underscores or hyphens. `default` and the phase name `overview` are reserved |
| `phases` | 1 to 32, with unique names |
| `skills` | Up to 16 per phase, each a `SKILL.md` file |
| `watchers` | Up to 16 per phase. See [watchers](#watch-cards-in-a-phase) |
| `worktree` | `isolated` (default) or `main` |
| `autopilot` | `skill` names a skill of the phase, and `harness` is `codex` or `claude-code`. `concurrency` defaults to 1 and `default`, the initial state, to `off`. `script` names a [supervised script](#supervise-a-phase-script) |

Paths are relative and resolve inside the source directory: the directory of
`config.json` for a user flow, the verified registered worktree for a repository
flow. Each file is limited to 1 MiB. A repository review also limits the declared
references and the recursive skill scans to 8 MiB each. JSON field names are
case-sensitive. Unknown fields, duplicate members and nulls are rejected.

## Configure phase statuses

`statuses` on a phase replaces its default statuses and sets the section order on
its tab. Declare 1 to 32 distinct identifiers that follow the naming rule.

- Every phase needs `queued`, and the done phase needs `complete`.
- A phase that declares an autopilot, even one that is off, needs `running`,
  `failed` and `blocked`.
- A watcher can filter on statuses of its phase. No filter, or an empty list,
  watches all of them.

The Overview tab keeps the default section order and appends custom statuses in
the order they first appear in the flow.

Projects that share a user flow share its configuration, but activation is checked
for each project. If a change would invalidate a card or an active execution, the
last valid definition stays in effect, also after a restart. `shipit flow show`
lists the effective statuses and explains blocked changes. Before you remove a
status, move its cards and update the watcher filters and skill instructions that
name it. History and time in status stay readable afterwards.

### Customize status icons and colors

`status_styles` on a phase sets the `icon`, the `color` or both for statuses of
that phase. What you leave out keeps its default. An icon is one visible Unicode
character, wide ones such as ⚡ included. A color is one of the terminal palette's
tones: `dim`, `warning`, `failure` or `success`. With `NO_COLOR`, icons and names
stay visible.

```json
{
  "name": "qa",
  "statuses": [
    "queued", "running", "needs_author_action", "merge_conflict",
    "needs_decision", "verification_blocked", "awaiting_review",
    "approved_by_peers", "failed", "complete"
  ],
  "status_styles": {
    "queued":               { "icon": "○", "color": "dim" },
    "running":              { "icon": "◐" },
    "needs_author_action":  { "icon": "✎", "color": "warning" },
    "merge_conflict":       { "icon": "⚡", "color": "failure" },
    "needs_decision":       { "icon": "◆", "color": "warning" },
    "verification_blocked": { "icon": "■", "color": "warning" },
    "awaiting_review":      { "icon": "◷", "color": "dim" },
    "approved_by_peers":    { "icon": "✔", "color": "success" },
    "failed":               { "icon": "✕", "color": "failure" },
    "complete":             { "icon": "✓", "color": "success" }
  }
}
```

When you edit a phase that has an autopilot, keep its required statuses and other
settings. Remove a status's style together with the status.

Phase tabs, pinned cards and task details use the style of the card's phase. On
Overview, a section uses the style that its visible cards share. If they differ,
the heading keeps the default and each card with an override shows its own icon.
Selection colors take precedence on the highlighted row.

## Review a repository flow

To keep the flow in the repository, put the definition object (with `phases` and
`done`) in `shipit.flow.json` at the root of the main worktree. Then review and
accept it:

```sh
shipit flow show
shipit --json flow validate
shipit flow accept --digest SHA256
```

- `show` displays the effective flow and the repository candidate.
- `validate` checks the candidate and its files, or the selected user flow when
  there is no candidate.
- `accept` checks that the digest you reviewed still matches, then records the
  full SHA-256 manifest in the daemon's store.
- JSON output has the candidate as `repository`, the current acceptance as
  `accepted_digest` and the phases that wait for a new one as `paused_phases`.

User flows need no acceptance. Until the first acceptance, the user or default flow
applies. Afterwards the repository definition takes precedence.

**What the manifest covers.** The flow file, every declared script, and all regular
files under each declared skill's directory, except Git metadata. Put each skill in
its own subdirectory, without the flow file in it. Files that a script sources at
runtime are not covered unless another declaration covers them; put such code in
the reviewed script when it matters.

**When something changes.**

- A changed file pauses the phases that reference it. An edited phase declaration
  pauses that phase.
- A change to the phase order or membership, to the done phase, or to the definition
  without an identifiable phase needs a full review. So does a removed or malformed
  flow.
- The daemon checks in the background and whenever you run a flow command. It keeps
  the last accepted layout and creates one inbox notice per pause.
- Only `flow accept` clears a pause. Restoring the earlier bytes does not, and
  neither does reading or resolving the notice.
- A temporary failure to read the files, such as a worktree that cannot be found,
  keeps the acceptance and the state of scripts and watchers. Three failures in a
  row create one inbox notice that names the path.

Acceptance digests the main worktree. An isolated run starts from the committed
HEAD, where the skill's directory must match the accepted digest, so commit
reviewed edits to a skill and its companions before you run them in isolation. See
[project skills](skills.md) for installation.

Cards from an earlier phase layout stay visible on Overview with their recorded
phase.

## Move a card or report a skill result

Read the card's revision with `shipit --json task get --task-id ID` and pass it
with the change:

```sh
shipit --json task move --task-id ID --revision 7 --actor operator --phase qa --status queued
shipit --json task report --task-id ID --revision 8 --actor review-skill --status waiting_for_user --summary "Review needs confirmation"
shipit --json task report --task-id ID --revision 9 --actor review-skill --status complete --summary "Review finished" --to-phase ship --to-status queued
```

- **`task move`** needs a phase and status that the flow declares, and takes an
  optional `--summary`.
- **`task report`** needs a status and a summary. Without `--to-phase` it sets the
  status in the current phase. With it, Shipit applies the destination at once, with
  the report's status unless `--to-status` names another. `--run-id` associates the
  report with a run.
- `--status` of a report must be declared in the current phase, and the resulting
  status in the destination. A report in QA can use `--status em_revisao --to-phase
  build --to-status queued` even if Build has no `em_revisao`.
- A custom report status means manual waiting: it ends the run's work without
  completing the card. Autopilot still picks only queued cards.

The JSON receipt has `task` and `audit`. The audit records the actor label, the old
and new position, summary, run ID, revision and time, and for a report its status.
Card and audit are committed together. After a revision conflict, read the card again
before you retry. The plan, pull request and recorded decisions
stay readable.

A move does not stop an interrupted process or free its slot. See
[claim release](#release-the-claim-of-a-run-without-a-card).

On the board, press [`g`](overview.md#move-a-card).

## Run a phase on autopilot

```sh
shipit project execution enable --revision N --actor NAME   # N from project execution get
shipit flow autopilot on --phase build
```

On the board, Shift+A opens the phase's menu with the same switch. The tabs and
`shipit flow show` display the setting. Turning an autopilot off, or losing trust in
the phase, prevents new launches; runs that already started finish and report
normally.

`default` sets the initial state when a project is created or a repository flow is
first accepted. Later acceptances keep your settings, and phases added later start
off.

**Which card runs.** Queued cards by priority, then creation time, then task ID, in
phases that declare an autopilot. Every live claim holds a slot of its original phase
until the process stops, even if the card has moved.

**Dependencies.**

- A prerequisite is satisfied at its first recorded entry into the done phase with
  status `complete`, or into any later phase, and stays satisfied after later moves.
  History is read with the current phase order, so reordering or renaming phases can
  change what counts.
- While execution is enabled and the phase is trusted, the daemon moves a queued card
  with unmet prerequisites to `blocked`, with the autopilot on or off, and records
  their IDs, phases and statuses. It returns a card that it blocked to `queued` once
  all are satisfied, or when the flow no longer declares an autopilot for its phase.
- A move or report clears the daemon's mark; content edits keep it. A card that
  someone else set to `blocked` stays blocked.
- Before the first acceptance of a repository flow candidate, nothing is reconciled.

**Where it runs.** Runs use the declared harness and the project's
[launch settings](configuration.md#launch-settings). `isolated` uses a Shipit-owned
checkout of the current main revision. `main` uses the verified shared checkout and
sees its local changes; keep concurrency at one when runs need it for themselves. If
the project skill is not installed, the prompt carries its text. The prompt names the
run, for `shipit task report --run-id RUN`.

**Codex sessions.** The daemon opens interactive Codex for card runs in Shipit's
private tmux server, which needs tmux 3 or later on the daemon's `PATH`. It marks the
card running once the harness has started and its pane is visible. Join the session
from any overview with the same runtime directory by its number, and leave with
Shift+←. It runs without any overview open. A final card report tells the daemon to
stop Codex. The run holds its slot until the process is confirmed stopped.

### Retries and time limit

| Field | Meaning | Default | Allowed |
| --- | --- | --- | --- |
| `retries` | Automatic retries after the first run | 5 | 0 to 10. 0 disables them |
| `backoff` | Delay before the first retry. It doubles with each failure, up to 24h | `"1m"` | 10s to 1h |
| `timeout` | Limit for one run | `"30m"` | 1m to 24h |

- An automatically selected card whose process crashes, times out or exits without a
  final report returns to `queued` in the same phase and waits. With the defaults the
  delays are 1m, 2m, 4m, 8m and 16m. When the last run fails, the card becomes
  `failed` and an inbox entry names the number of runs. A failure to prepare the
  launch, or a run canceled by the daemon, is not retried this way.
- `timeout` applies to every daemon run of the phase: automatic, retried, triggered,
  or started by `flow run`. A run keeps the limit it was launched with. At the limit
  it is stopped, recorded as timed out and handled as a process failure.
- A final `task report` ends the series even if the harness fails afterwards. A move
  or report clears the retry state. Content edits keep it, including the run's own
  pull request link.
- The schedule survives daemon restarts. If a restart cannot tell whether a launched
  process stopped, Shipit keeps its claim and creates an inbox entry for you to
  [check and release](cli.md#releasing-an-interrupted-runs-claim).
- `flow run` carries its own input, can run during the backoff, clears a pending retry
  when it claims the card, and invokes the skill once.
- A failed card keeps how many runs its series used (`failed_runs` on the board
  snapshot), such as 6 of 6, or 1 of 1 with retries disabled. Any move or report
  clears it.
- In a repository flow, editing these fields needs a new acceptance. A Shipit version
  from before `timeout` rejects a flow that declares it.

To queue a failed card again at once, press [Shift+R](overview.md#run-automations-by-hand)
on the board, or use `task move` to the same phase with `--status queued`.

A run appears in Conversations from its launch, with its
outcome (reported, failed or timed out), its number in the series, `manual` for a
triggered run, and a short reason. After an isolated run has stopped, you can
[reopen its conversation](overview.md#reopen-an-autopilot-run). Shipit keeps the
card's latest eligible workspace and cleans up older ones, except those with edits,
ambiguous ownership, an open session or a process still running in them. Runs in the main worktree and released
workspaces are display-only.

### Trigger automations by hand

```sh
shipit flow trigger --phase build --task-id ID
shipit flow script restart --phase build
shipit flow watchers run --phase qa [--task-id ID]
```

Each starts something the phase already declares, now. It needs enabled execution and
a trusted phase, never doubles work in progress, and records the actor label
(`--actor LABEL`, default `cli`), also in the daemon log. The CLI asks for
confirmation on an interactive terminal. A run-scoped credential cannot trigger.

- **`trigger`** runs the phase's autopilot skill on one queued card, ahead of
  priority order and even with the autopilot off. It is refused with `conflict` if the
  card changed since the CLI read it, is not queued in that phase, is running or
  claimed, or waits on prerequisites, and with `phase_capacity` if no slot is free. It
  never queues. The run has the phase's retry policy and an empty script input, starts
  a new retry series, and is recorded as manual in its claim, run and
  `task.retry_reset` audit. Its later retries wait for the autopilot like any queued
  card.
- **`script restart`** stops the phase's script and starts it at once, with its crash
  backoff reset. The receipt says whether a running process was stopped. It is refused
  with `conflict` unless the script should be running (autopilot on, execution enabled,
  phase trusted), and with `invalid_input` for a phase without a script.
- **`watchers run`** runs every watcher of the phase for one card or for all its cards.
  Status filters apply. A watcher already running for a card is left alone and counted
  in `running`. The interval of each started watcher restarts from this run. A phase
  without watchers returns `invalid_input`, a card in another phase `conflict`.

### Supervise a phase script

`autopilot.script` is a path relative to the flow source, such as `"./discover.sh"`.
The file must be executable by itself, for example with a shebang.

- Shipit runs a private snapshot of it in the project's verified main worktree. The
  script does its own polling.
- After an exit, Shipit restarts it after one second, doubling up to one minute.
- Turning the autopilot off, pausing execution, losing trust in the phase or stopping
  the daemon stops the script and its process group. A restarted daemon resumes it.
- It has the daemon user's permissions and environment. Inherited `SHIPIT_*` entries
  are replaced with `SHIPIT_PROJECT_ID`, `SHIPIT_PHASE`, `SHIPIT_FLOW_DIR` (the source
  directory, for sibling files), `SHIPIT_CONFIG_DIR`, `SHIPIT_DATA_DIR`,
  `SHIPIT_RUNTIME_DIR`, `SHIPIT_BIN` (the running Shipit executable) and
  `SHIPIT_FLOW_CREDENTIAL`.
- The first 64 KiB of its output are kept in the data directory at
  `phase-scripts/PROJECT_ID/PHASE/latest.log`, replaced on each launch. Keep secrets
  out of it.

A script can start the phase's skill with a JSON object of up to 16 KiB:

```sh
"$SHIPIT_BIN" --json flow run --project-id "$SHIPIT_PROJECT_ID" \
  --phase "$SHIPIT_PHASE" --input '{"candidate":"example-17"}'
```

With `--task-id ID` the input goes to a queued card of the phase, under the normal
dependency and claim checks. Without it, the run takes a slot and creates no card. Both
share the phase's concurrency. The command returns a `run_id` once admitted; if the
phase is full, the caller decides whether to try again. After a restart, a claim that
never reached its launch is released. A run whose process may still live keeps its slot
and appears in the inbox with release instructions.

## Watch cards in a phase

A watcher is a script that Shipit runs at an interval for each card of its phase that
matches its `statuses` filter. It needs enabled project execution and, in a repository
flow, a trusted phase. It does not depend on the autopilot.

| Field | Meaning |
| --- | --- |
| `script` | Path relative to the flow source |
| `args` | Arguments. `$task_id`, `$phase` and `$project_id` are replaced inside each one, which stays one argument |
| `interval` | Go duration of at least 10 seconds, measured from the previous start |
| `timeout` | Positive Go duration, default `30s` |
| `statuses` | Filter. Omitted or empty means every status |

- A card is due on the first pass after it qualifies. The daemon checks about once a
  second, never overlaps runs of one watcher and card, and starts a fresh schedule after
  a restart.
- The watcher runs as a private snapshot in the verified main worktree, with the
  environment of a [phase script](#supervise-a-phase-script) plus `SHIPIT_TASK_ID`. To
  change the card, it calls `"$SHIPIT_BIN"` with `task report` or `task move` and the
  current revision.
- A timeout stops the watcher and its process group. So does a card that stops
  qualifying, a changed watcher, paused execution or lost trust.
- Only the exit status decides failure. The first 64 KiB of output are kept at
  `phase-watchers/PROJECT_ID/PHASE/WATCHER_NUMBER/TASK_ID/latest.log` in the data
  directory, replaced on each launch. Numbers start at one, in declaration order.
- A failure or timeout creates one inbox entry for that watcher and card. Further
  failures add nothing until it is resolved; the next one after that opens a new entry.
  Each entry keeps its own log of up to 64 KiB. When the script wrote nothing, the
  entry and its log carry the exit status or signal instead, and a script that could
  not start says so in its log.

## Flow control, unattended execution and recovery

`flow accept`, `project execution enable|pause`, `flow autopilot on|off` and the manual
triggers need a confirmation with stdin and stdout attached to a terminal. This guards
against accidents. Pausing project execution stops autopilot launches, phase scripts and
watchers, and the board shows an enabled autopilot as paused.

### Run-scoped credentials

The daemon gives each agent, watcher and phase script a run-scoped credential and the
absolute path of its executable in `SHIPIT_BIN`. A process that uses it can do only this:

| Process | Allowed changes |
| --- | --- |
| Agent | Report on and move its card, link that card's pull request, create cards and inbox entries in its project |
| Watcher | Report on and move its card |
| Phase script | `flow run` for its own project and phase |

Agents and watchers with a card can also read that card, with `--project-id` and
`--task-id`: `task get`, `task artifact get|list|versions`, `task artifact export
--stdout`, `task decision get|list` and `task comment get|list`. Check the exit status of
an export before you use its bytes, because a failed one may already have written some.

**Pull request link.** An agent links the pull request it opened with `task update
--pr-url URL` and the current revision, then reads the card again, because the link
changes the revision.

- Accepted: only a missing link, or the same link again. The daemon compares the whole
  edit with the current card.
- `flow_credential_denied`: a change to the title, description, priority or labels, a
  cleared or replaced link, or a card that the run no longer holds because someone moved
  it or the run already reported its final result. Also when a Todoist import changed the
  card's content during the run.
- `invalid_input` for an invalid URL, `conflict` for an outdated revision.
- The audit event names the run and its skill. After a refusal, the `shipit-delegate`
  skill creates an inbox entry that asks you to attach the link.

The credential expires when the process exits or the daemon restarts. It limits only the
Shipit operations made with it. A process of the daemon's user can leave it out, use the
socket with full authority, and allocate a terminal for the confirmations. Containment
comes from the harness sandbox and skill permissions, or from isolation at the operating
system level that you add.

### Harness permissions

- **Codex.** Without a configured sandbox, the harness's default applies. A project or
  phase can opt into `danger-full-access`, also for runs that a phase script starts. Such a
  run acts with your full authority on whatever untrusted text is in its prompt.
- **Claude Code.** Shipit refuses `bypassPermissions`, and plan mode for unattended runs.
  In the modes that need preapproved shell calls, set `allow_shipit_cli` in the
  [launch profile](configuration.md#launch-settings). It adds Bash permission for the
  scoped Shipit commands. For an artifact export, the command must be the literal path in
  `SHIPIT_BIN` followed by `--json task artifact export --stdout`; `--output` is refused.
  Claude Code's higher-priority deny rules still apply. See
  [Claude Code permissions](https://code.claude.com/docs/en/permissions).
- **Card tools.** `shipit_mcp` in the launch profile gives a run with a card the
  [Shipit MCP server](mcp.md) for that card, with the run's credential. The tools sit
  beside the `shipit` commands: the same credential rules apply to both, and what a
  Claude Code run needs in order to launch does not change. If Claude Code cannot take
  the server, the run does not start and an inbox entry gives the reason.
- **Harness discovery.** When Shipit cannot find or accept the harness executable, for
  example a Claude Code release older than the one Shipit requires, the run does not
  start. The card fails, an inbox entry carries the discovery error, and the daemon log
  names the run and the error.

### Release the claim of a run without a card

```sh
shipit flow release-claim --run-id ID --project-id PROJECT --actor NAME --note TEXT --resolve-inbox
```

Use the run ID and project from the inbox entry. The daemon looks for live processes as it
does for [a run with a card](cli.md#releasing-an-interrupted-runs-claim), and needs
`--confirm-live` when it finds any. The release frees the slot and keeps the workspace.

## Metrics and Todoist

The `done` phase is the lead-time endpoint. See [project metrics](metrics.md).

Todoist uses the labels `shipit-status-v1-*` for the six default statuses and
`shipit-status-v2-<status>` for custom ones, with the identifier unchanged. A label is
placement evidence and grants no authority. See
[workflow projection](todoist-tracking.md#workflow-projection).
