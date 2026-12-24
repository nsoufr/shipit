# Project flows

A flow lists phases in board order and names the phase that counts as done. New cards begin queued in the first phase, or in the phase selected by `task create --phase NAME`. The default statuses are `queued`, `running`, `waiting_for_user`, `blocked`, `failed`, and `complete`.

## Choose a flow

Existing projects without a selection use the built-in `default` flow. Its phases are Backlog, Shaping, Build, QA, Ship, and TAD, with Ship as the done phase. Existing task records, decisions, deliveries, deployments, and monitoring evidence keep their original identities and timestamps. Flow autopilot is off for this migration. The [six-phase repository example](../examples/six-phase/README.md) adds optional autopilots and provider-specific scripts.

Define reusable flows in Shipit's `config.json` and select one in the registered project's existing entry. The key below represents the repository's project ID.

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

Flow, phase, and skill names start with a lowercase ASCII letter and use at most 32 letters, digits, underscores, or hyphens. `default` names the built-in flow and `overview` is reserved for the board tab. A definition has one to 32 uniquely named phases. Each phase can name up to 16 skills and 16 watchers. A skill points to a `SKILL.md` file. The worktree mode defaults to `isolated` and can be set to `main`. An autopilot names a skill of its phase and the `codex` or `claude-code` harness. Concurrency defaults to one, initial state defaults to off, and `script` can name a supervised script.

Paths use relative names and resolve within their source directory. For user flows this is the directory containing `config.json`. For repository flows it is the verified registered worktree. Each file is limited to 1 MiB. Repository review separately bounds the declared references and recursive skill scans to 8 MiB each. JSON field names are case sensitive. Unknown fields, duplicate JSON members, and explicit nulls are rejected.

## Configure phase statuses

Set `statuses` on a phase in either configuration source. An explicit list
replaces the default statuses for that phase and determines section order on
its tab. Status identifiers follow the phase naming rule. Declare one to 32
distinct identifiers, including `queued` in every phase and `complete` in
the done phase. Any declared autopilot requires `running`, `failed`,
and `blocked`, even when switched off. A watcher can filter on statuses of its phase.
Omitting its filter or giving an empty list watches all statuses.

The Overview tab keeps its existing default section order and appends
custom statuses in the order they first appear in the flow. Projects sharing
a user flow share its configuration. Activation is checked independently per
project. If a list change would invalidate a card or active execution, the
last valid definition remains available after restart. `shipit flow show`
lists effective statuses and explains blocked changes. Move affected cards
and update any watcher filters before removing a status. Historical audit and
time in status remain readable after removal.

### Customize status icons and colors

Add `status_styles` to a phase in your user flow or in `shipit.flow.json`.
Each key must name a status in that phase. With no explicit `statuses`
list, you can style any of the six defaults. Set `icon`, `color`, or both.
Unspecified properties keep their defaults. An icon is one visible Unicode
character, including wide characters such as ⚡. Colors use the terminal
palette's `dim`, `warning`, `failure`, or `success` tone. With `NO_COLOR`
set, icons and status names remain visible.

This example shows a QA phase with custom statuses. When editing a phase
that already has an autopilot, retain its required statuses, including
`blocked`, and its other settings.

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

Phase tabs, pinned cards and task details use the card's phase style.
On Overview, a section uses the shared style of its visible cards.
If their styles differ, the heading keeps its default and each card
with an override shows its own icon. Selection colors take precedence
on the highlighted row. Remove the matching style when removing a status.
Repository flow edits follow the regular acceptance process below.

## Review a repository flow

Place just the definition object (the object containing `phases` and `done`) in `shipit.flow.json` at the root of the repository's main worktree. Run these commands from a checkout of the registered repository or supply `--repo DIR` or `--project-id ID`.

```console
shipit flow show
shipit --json flow validate
shipit flow accept --digest <repository-digest>
```

`show` displays the effective flow and the current repository candidate. `validate` checks the candidate and its referenced files, or the selected user flow when there is no candidate. `accept` checks that the reviewed digest still matches before recording the full SHA-256 manifest in the daemon's store. All three commands accept the global `--json` option. JSON exposes the candidate as `repository`, the current acceptance as `accepted_digest`, and phases waiting for reacceptance as `paused_phases`. User flows require no acceptance. Before the first repository acceptance the user or default flow still applies.

After acceptance, the repository definition takes precedence. If a referenced file changes, Shipit persists a pause for the phases that reference it. An edited phase declaration pauses that phase. Changes to phase order, phase membership, the done phase or the raw definition without an identifiable phase change require a full review. An observed removal or malformed flow requires review. A temporary observation failure, including unavailable worktree discovery, leaves existing acceptance and desired worker state in effect. The daemon checks accepted repositories in the background and inspects the current files when a user runs a flow command. It retains the last accepted layout and creates one inbox notice per pause episode. Restoring the prior bytes still requires explicit acceptance to clear a recorded pause. Only `flow accept` grants acceptance, independently of reading or resolving the notice.

The board adds tabs in flow order. In a custom flow, cards from earlier phase layouts remain visible in Overview with their recorded phase. Legacy history remains accessible from task details and the CLI.

Run `shipit skills sync` to install the current flow's skills in the project's worktree. Press `s` on a card to review its single skill or choose among several. The picker lists a declared autopilot skill first. Project skills sync and dispatch use the repository acceptance when the flow comes from the repository. Acceptance digests the main worktree. An isolated run starts from committed HEAD and checks the chosen skill directory there against the accepted digest. Newly created Shipit-owned worktrees also install repository skills from their checkout when the skill directories match. Commit reviewed edits to the skill and its companions before running them in isolation. See [project skill installation](skills.md).


## Move a card or report a skill result

Read the current card revision with `shipit --json task get --task-id ID`. Pass
that revision when updating a card. These examples assume the checkout of the
registered project. Use `--repo DIR` or `--project-id ID` to select it explicitly.

```console
shipit --json task move --task-id ID --revision 7 --actor operator --phase qa --status queued
shipit --json task report --task-id ID --revision 8 --actor review-skill --status waiting_for_user --summary "Review needs confirmation"
shipit --json task report --task-id ID --revision 9 --actor review-skill --status complete --summary "Review finished" --to-phase ship --to-status queued
```

A report requires a summary and status. Without `--to-phase`, it sets the status
in the current phase. With a destination, Shipit applies it immediately and uses
the report status when `--to-status` is omitted. Supply `--run-id` to associate
the report with a run. A move requires an explicit phase and status and accepts
an optional `--summary`. Use phase names as declared in the effective flow.

The JSON receipt contains `task` and `audit`. The audit records the actor label,
previous and new position, summary, a supplied run ID, and the revision and
time of the write. A report also records its reported status. The daemon commits
the audit and card together. A revision conflict requires rereading the card
before retrying. On the board, press `g` with a card selected or choose **Move
card** under `a` in the task summary, then review and confirm with `y`.

Moves use the destination phase's status list. Reports validate `--status`
in the current phase and the resulting status in the destination. For example,
a report in QA can use `--status em_revisao --to-phase build --to-status queued`
even if Build has no `em_revisao` status. A custom report status represents
manual waiting and ends the run's work without completing delivery. Autopilot
continues to select only queued cards. Update any skill instructions that
reference a removed status.
Existing plan, PR, delivery and monitoring evidence and decision history
remain readable. An interrupted process can hold execution capacity after
a card move. The claim release operation reconciles process ownership.

Interactive skill sessions can report outcomes through the CLI.

## Run a phase on autopilot

Enable project execution, then press **Shift+A** on a phase tab to toggle
its declared autopilot. From Overview, the same key toggles the selected
card's phase. The tabs and `shipit flow show` display each declared setting.
Turning it off prevents new launches. Skill runs that already started can
finish and report normally. A repository trust pause also prevents new launches
while preserving the stored setting for reacceptance.

Project creation and first repository acceptance use `default` to initialize
declared autopilots. Acceptance preserves existing phase settings. Later
additions and migrated projects initialize autopilots off. Shipit selects
queued cards by priority, then creation time, then task ID. A prerequisite
is satisfied at its first audited entry into the flow's done phase with status
`complete`, or at its first audited entry into a later phase. It remains
satisfied after subsequent moves under the same phase order. Shipit evaluates
historical entries using the current flow's phase order. Reordering or renaming
phases can change which recorded entries count toward a dependency.
While project execution is enabled and the phase is trusted, the daemon
moves a queued card with unmet prerequisites to `blocked` and audits their
IDs, phases and statuses. It returns its own blocked cards to `queued` once
all prerequisites are satisfied or the accepted flow no longer declares an
autopilot for the card's phase. This works with the autopilot toggle on or
off. Paused execution or an untrusted flow declaration leaves daemon blocks
in place. Prerequisite reconciliation waits for the first repository flow
acceptance when a candidate is present. The board reads the current status of the first unmet prerequisite
without changing the dependent card's revision. An explicit card move or
report clears the daemon's marker. Content edits preserve it. A card
explicitly set to `blocked` stays there until an operator or skill changes it.
Every live claim occupies a slot in its
original phase until the process stops, even if its card has since moved.
Only phases that declare autopilot can schedule queued cards automatically.

Autopilot uses the declared harness and the project's launch profile.
Isolated mode uses a Shipit-owned checkout of the current main revision.
Main mode runs in the verified shared checkout and can see its local
changes. Use concurrency one when those runs need exclusive access to that
checkout. If the current project skill is missing, the harness receives its
text inline. The prompt identifies the run so the skill can associate
`shipit task report --run-id RUN` with it.

For Codex card runs, including an explicit phase run, the daemon opens interactive
Codex in Shipit's private tmux server. This requires tmux 3 or later on the
daemon's PATH. The daemon marks the card running after the harness starts and
its pane is visible. Open the card in any Shipit overview using the same
runtime directory and press the numbered session shortcut to join it.
Shift+Left detaches that client. The session also runs with every TUI closed.
A terminal card report tells the daemon to stop Codex. The run occupies its
phase slot until Shipit confirms the process stopped. Afterward, Conversations
can resume Codex when Shipit identifies its transcript and verifies its workspace.

After an automatically selected card’s process crashes or exits without a
terminal task report, Shipit returns the
card to `queued` in the same phase and waits before launching it again. The
`retries` field counts automatic retries after the initial run (integer 0–10,
default 5, with 0 disabling retries). The `backoff` field sets the initial delay (duration
10s–1h, default `"1m"`). Each consecutive process failure doubles the delay up to 24h. The default
delays are 1m, 2m, 4m, 8m and 16m. If the sixth run fails, the card becomes
`failed` and the inbox item names the total number of runs.
Both fields follow the strict JSON rules and editing either in a repository
flow requires reacceptance of that phase's declaration.

The `timeout` field limits how long one run of the phase's skill may take
(duration 1m–24h, default `"30m"`). It applies to every daemon run of the
phase: an automatic claim, a retry, a manual trigger and a `flow run` from the
phase script. Each run keeps the limit of the declaration it was launched
with, so an edit applies from the next launch. A run that reaches its limit is
stopped, recorded as timed out and handled as a process failure. The field
follows the same strict JSON and reacceptance rules. A Shipit version from
before this field rejects a flow that declares it.

The card and audit retain the retry schedule across daemon restarts. An
explicit card move or report takes precedence over a stale exit and clears
the retry state. Content edits, including the run's own pull request link,
preserve it. A terminal `task report` ends
the series even if the harness subsequently fails. A harness-level failure
without a terminal card report and a confirmed timeout can retry. A failure preparing the launch or a
daemon cancellation follows the existing failure path. Explicit `flow run`
requests carry caller-supplied input, can run immediately during backoff,
and clear pending retry state when they claim the card. Each request invokes
the skill once.
When a restart cannot
establish whether a launched process stopped, Shipit holds its claim and shows
an inbox item for the operator to verify and release it.

Press `Shift+R` on a failed board card to queue it immediately in the same
phase. From the CLI, use `task move --phase SAME --status queued` with the
card's current revision and an actor label, replacing `SAME` with its phase.

A card failed after process failures keeps the number of runs its series
used out of its limit (`failed_runs` on the board snapshot), for example 6 of
6 runs, or 1 of 1 with retries disabled. Any card move or report clears it.

### Trigger automations by hand

Each trigger starts an automation the phase already declares, now. It needs
enabled project execution and a trusted phase, is checked again by the daemon
before anything starts, never doubles work already in progress and records
the actor label (`--actor LABEL`, default `cli`). Each CLI trigger asks for
confirmation on an interactive terminal. A run-scoped flow credential cannot
trigger.

- `shipit flow trigger --phase NAME --task-id ID` runs the phase's autopilot
  skill on one queued card at once, ahead of priority order, even with the
  phase's autopilot toggle off. The CLI reads the card's current revision
  and the daemon refuses with `conflict` if the card changed, is not queued
  in that phase, is running or already claimed, or waits on prerequisites.
  A phase with no free slot returns `phase_capacity`; the trigger never
  queues. The run is the same daemon run an automatic claim starts, with the
  phase's retry policy and an empty script input. It starts a new retry
  series, replacing a pending retry, and is recorded as manual in its claim,
  run and the `task.retry_reset` audit. Its later retries wait for the
  autopilot toggle like any queued card.
- `shipit flow script restart --phase NAME` stops the phase's supervised
  script, as a changed declaration does, and starts it again at once with its
  crash backoff reset. A script waiting out its backoff starts at once. The
  receipt says whether a running process was stopped. It is refused with
  `conflict` unless the daemon wants the script running (autopilot on,
  execution enabled, phase trusted), and with `invalid_input` for a phase
  without a script.
- `shipit flow watchers run --phase NAME [--task-id ID]` runs every watcher of
  the phase now, for one card or for every card in the phase. Status filters
  apply. A watcher already running for a card is left alone and counted in
  `running`; each started watcher's interval restarts from this run. A phase
  without watchers returns `invalid_input`, and a card in another phase
  `conflict`.

The daemon log names the actor of each trigger. `shipit session status`
shows each finished run's outcome (reported, failed or timed out), its run
number within its retry series, `manual` for triggered runs, and a short
reason.

A card's run appears in Conversations and session status starting at launch
intent. Use the native handoff to open an isolated run after Shipit confirms
the process stopped and verifies its continuation and worktree. Shipit keeps
the latest eligible workspace for the card and uses the normal cleanup checks
on older ones. Older workspaces with edits, ambiguous ownership or a held
native session are preserved. Shared main worktrees and released isolated
workspaces are display-only.

### Supervise a phase script

Set `autopilot.script` to a path relative to the flow source, for example
`"./discover.sh"`. Use an executable format such as a script with a shebang.
Shipit runs a private snapshot of the script in the project's verified main
worktree. The script owns its polling interval. Shipit restarts it after an
exit, starting with a one-second delay and doubling up to one minute. Turning
off that phase's autopilot, pausing project execution, or losing trust in the
phase stops the script and its process group. Stopping the daemon also stops
the script. A restarted daemon resumes supervision from the persisted settings.

The script inherits the daemon user's environment. Shipit replaces inherited
`SHIPIT_*` entries with `SHIPIT_PROJECT_ID`, `SHIPIT_PHASE`, `SHIPIT_FLOW_DIR`,
`SHIPIT_CONFIG_DIR`, `SHIPIT_DATA_DIR`, `SHIPIT_RUNTIME_DIR`, `SHIPIT_BIN` and
`SHIPIT_FLOW_CREDENTIAL`.
`SHIPIT_FLOW_DIR` points to the source directory for sibling files.
`SHIPIT_BIN` points to the running Shipit executable. Scripts run with the
daemon user's permissions. Keep secrets out of their output. The first 64 KiB
of combined stdout and stderr are kept in the private data directory at
`phase-scripts/PROJECT_ID/PHASE/latest.log`, replaced on each launch.

A script can invoke the phase's skill with a JSON object of up to 16 KiB.

```sh
"$SHIPIT_BIN" --json flow run --project-id "$SHIPIT_PROJECT_ID" \
  --phase "$SHIPIT_PHASE" --input '{"candidate":"example-17"}'
```

Add `--task-id ID` to attach the input to a queued card in that phase. The
normal dependency and claim checks apply. A request without a card uses a
phase slot without creating a card. Both share concurrency with queued
autopilot work. The command returns a `run_id` after admission. If the phase
is full, the caller decides whether and when to retry. On restart, Shipit
releases a prepared claim that never crossed launch intent. A run whose
process status is uncertain keeps its slot and appears in the inbox.
The inbox provides release instructions for both carded and cardless claims.

## Watch cards in a phase

With project execution enabled, each watcher runs for the cards in its phase
that match its `statuses` filter. Omit the filter or leave it empty to include
every status. Watchers run independently of the phase's autopilot. A card
becomes due on the first scheduling pass after it qualifies. Later runs are
spaced by the declared `interval`, measured from the previous start. The
daemon checks about once per second. It waits for an active run to finish
before starting the next and starts with a fresh schedule after a restart.

Set `script` to a path relative to the flow source. Use a Go duration of at
least 10 seconds for `interval` and a positive duration for `timeout`, which defaults to `30s`. Shipit
runs a private snapshot in the verified main worktree and substitutes
`$task_id`, `$phase`, and `$project_id` inside each `args` element, preserving
argument boundaries. It supplies the same environment as a supervised phase
script plus `SHIPIT_TASK_ID`. To change the card, use `"$SHIPIT_BIN"` to call
`task report` or `task move` with the card's current revision.

Shipit keeps the first 64 KiB of combined stdout and stderr in
`phase-watchers/PROJECT_ID/PHASE/WATCHER_NUMBER/TASK_ID/latest.log` in the
private data directory. It replaces the log on each launch. Watcher numbers
start at one and follow declaration order. Shipit uses the exit status to
detect failures and treats stdout and stderr as logs. A failure or timeout
records one inbox item for that watcher number and card in the phase. Further
failures coalesce until the notice is resolved. The next failure opens a
new episode. Each notice keeps a separate log limited to 64 KiB.

Losing eligibility, changing the watcher, pausing execution, or losing phase
trust stops the watcher and its process group. A timeout also stops the
group. In a repository flow, the phase must be trusted before its watcher
can launch.


## Flow control, unattended execution and recovery

Review the manifest using `shipit flow validate` and confirm the digest with
`shipit flow accept --digest SHA256`. The manifest covers the flow file, every
declared script, and the regular files recursively in each declared skill's
directory. Git metadata is excluded. Put each repository skill in a dedicated
subdirectory that does not contain the flow file. Generated files elsewhere in
the checkout do not affect skill digests. Files
that a script sources at runtime are outside the manifest unless independently
covered by a declaration. Include such code in the reviewed script when its
bytes need to be covered.

Repository acceptance, `project execution enable|pause`,
`flow autopilot on|off --phase NAME` and the manual triggers `flow trigger`,
`flow script restart` and `flow watchers run` require a confirmation with stdout and
stdin attached to a terminal. Interactive confirmation guards against
accidental control changes. Use Shift+A on the board to toggle a phase. A
project execution pause gates autopilot launches, phase scripts and watchers,
and the board shows an enabled autopilot as paused.

The daemon supplies a run-scoped credential and its absolute executable
path in `SHIPIT_BIN`. The run-scoped credential confines a delegated process
that uses it to the operations assigned to its role. An agent can report on
and move its assigned card, link that card's pull request, and create cards
and inbox items in its project.
A watcher can report on and move its assigned card. A phase script can submit
`flow run` for its own project and phase. No run-scoped credential can use
`flow trigger`, `flow script restart` or `flow watchers run`.

An agent links the pull request it opened with `task update --pr-url URL` and
the card's current revision, then rereads the card, because the link changes
its revision. The daemon compares the whole edit with the current card and
accepts only a missing link or the same link again. It refuses with
`flow_credential_denied` a change to the title, description, priority or
labels, a cleared or replaced link, and a card its run no longer holds:
one that anyone moved, or whose final result the run already reported. It also
refuses the link when a Todoist import changed the card's content during the
run. The `shipit-delegate` skill answers a refused link with an inbox item that
asks the user to attach it. An invalid URL is `invalid_input` and an outdated
revision is `conflict`. The audit event names the run and its skill. Watchers
and phase scripts cannot update a card's content.

Agents and watchers with a card grant can use these reads for that exact
project and task. Pass `--project-id` and `--task-id` to identify the card.

- `task get` reads the card and its pinned plan and decision references.
- `task artifact get`, `task artifact list` and `task artifact versions` read
  artifact metadata. `task artifact export --stdout` streams the bytes of an
  exact version. Check the exit status before using the bytes. A failed export
  reports an error on stderr and may have already emitted bytes.
- `task decision get` and `task decision list` read recorded decisions.
- `task comment get` and `task comment list` read card comments.

The credential expires at process exit or daemon restart. A process running
as the daemon user can omit the credential to use the socket with full user
authority and allocate a terminal to satisfy the CLI confirmation. The harness
sandbox and skill permissions provide containment. An OS-level isolation
boundary can further restrict a process running under the daemon user.

An unset Codex sandbox leaves its harness default in effect. The project or
phase can explicitly opt into Codex `danger-full-access`, including runs
a phase script triggers. A Codex run in this mode that receives untrusted text
in its prompt acts with the user's full authority. The run-scoped credential
limits only Shipit operations made with that credential.

Shipit refuses Claude Code `bypassPermissions`. For unattended Claude Code in modes that require preapproved shell calls, set
`allow_shipit_cli` on the applicable Claude Code launch profile. This adds
Bash permission for the scoped Shipit commands. For artifact export, use the
literal executable path supplied in `SHIPIT_BIN` followed by
`--json task artifact export --stdout`. The CLI refuses `--output` in that mode.
Plan mode is refused. Claude Code's
higher-priority deny rules still apply. See
[Claude Code permissions](https://code.claude.com/docs/en/permissions).

A temporarily unavailable observation preserves the last known script and
watcher state. Three consecutive observations of unreadable repository flow
files create one inbox notice naming the path seen on the third observation.
When the files are readable again, the episode clears and the notice stays
in the inbox. A successful observation of a changed declaration, an
execution pause or a card leaving its watched phase can stop an attempt.
Watchers run at intervals of at least 10 seconds. One open failure notice
covers a watcher and card until resolved. A subsequent failure opens a new
episode and each notice retains its own log, up to 64 KiB.

For an interrupted cardless run, use the run ID and project from its inbox
item with `shipit flow release-claim --run-id ID --project-id PROJECT --actor NAME --note TEXT --resolve-inbox`.
The daemon checks for live processes using the same workspace inspection as
a carded claim release. It requires a separate `--confirm-live` when that check
finds live processes. A release frees the phase slot and retains the workspace.

## Metrics

The flow's `done` phase sets the lead-time endpoint. The board, metrics command
and daily reports show timing, exits, queue size and autopilot outcomes for
the configured phases. See [project metrics](metrics.md).

Todoist uses the existing `shipit-status-v1-*` labels for the six default
statuses and `shipit-status-v2-<status>` for custom ones. The custom
identifier is carried verbatim, including hyphens and underscores. A
provider label is placement evidence and carries no workflow authority.
