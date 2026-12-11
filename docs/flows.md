# Project flows

A flow lists phases in board order and names the phase that counts as done. Shipit assigns new cards to the first phase with status `queued`. The six statuses are `queued`, `running`, `waiting_for_user`, `blocked`, `failed`, and `complete`.

## Choose a flow

Existing projects without a selection use the built-in `default` flow. Its phases are Backlog, Shaping, Build, QA, Ship, and TAD, with Ship as the done phase. Existing task records, decisions, deliveries, deployments, and monitoring evidence keep their original identities and timestamps. Flow autopilot is off for this migration. The existing execution control and legacy workflow continue to govern legacy cards.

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
            "default": "off"
          }
        },
        {
          "name": "verify",
          "worktree": "main",
          "watchers": [
            {
              "script": "./watch-review",
              "args": ["$task_id"],
              "interval": "5m",
              "timeout": "30s",
              "statuses": ["waiting_for_user"]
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

Paths use relative names and resolve within their source directory. For user flows this is the directory containing `config.json`. For repository flows it is the verified registered worktree. Each file is limited to 1 MiB and the complete review to 8 MiB. JSON field names are case sensitive. Unknown fields, duplicate JSON members, and explicit nulls are rejected.

## Review a repository flow

Place just the definition object (the object containing `phases` and `done`) in `shipit.flow.json` at the root of the repository's main worktree. Run these commands from a checkout of the registered repository or supply `--repo DIR` or `--project-id ID`.

```console
shipit flow show
shipit --json flow validate
shipit flow accept --digest <repository-digest>
```

`show` displays the effective flow and the current repository candidate. `validate` checks the candidate and its referenced files, or the selected user flow when there is no candidate. `accept` checks that the reviewed digest still matches before recording the full SHA-256 manifest in the daemon's store. All three commands accept the global `--json` option. JSON exposes the candidate as `repository`, the current acceptance as `accepted_digest`, and phases waiting for reacceptance as `paused_phases`. User flows require no acceptance. Before the first repository acceptance the user or default flow still applies.

After acceptance, the repository definition takes precedence. If a referenced file changes, Shipit persists a pause for the phases that reference it. An edited phase declaration pauses that phase. Changes to phase order, phase membership, the done phase or the raw definition without an identifiable phase change require a full review. An unavailable or malformed flow file also requires a full review. The daemon checks accepted repositories in the background and inspects the current files when a user runs a flow command. It retains the last accepted layout and creates one inbox notice per pause episode. Restoring the prior bytes still requires explicit acceptance to clear a recorded pause. Only `flow accept` grants acceptance, independently of reading or resolving the notice.

The board adds tabs in flow order. In a custom flow, cards from earlier phase layouts remain visible in Overview with their recorded phase. Legacy history remains accessible from task details and the CLI.

Run `shipit skills sync` to install the current flow's skills in the project's worktree. Press `s` on a card to review its single skill or choose among several. The picker lists a declared autopilot skill first. Project skills sync and dispatch use the repository acceptance when the flow comes from the repository. See [project skill installation](skills.md).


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

An actual position change switches that card to flow-managed placement. Existing
plan, PR, delivery, and monitoring evidence retains its original authority,
and historical decisions and linked subjects stay readable. The default flow's
legacy workflow and decisions continue for cards it still manages. A held
investigation claim remains held after a move and can still be released using
the original run ID. Releasing it preserves the card’s chosen position.

Interactive skill sessions can report outcomes through the CLI.

## Run a phase on autopilot

Enable project execution, then press **Shift+A** on a phase tab to toggle
its declared autopilot. From Overview, the same key toggles the selected
card's phase. The tabs and `shipit flow show` display each declared setting.
Turning it off prevents new launches. Skill runs that already started can
finish and report normally. A repository trust pause also prevents new launches
while preserving the stored setting for reacceptance.

For newly registered projects, the first use of a phase declaration records
its `default` setting. Projects already registered when autopilot was
introduced initialize off. Shipit selects queued cards by priority, then
creation time, then task ID. A prerequisite is ready when its card is
complete in the flow's done phase. Every live claim occupies a slot in its
original phase until the process stops, even if its card has since moved.
Declaring an autopilot replaces the phase's corresponding legacy scheduler,
including when the autopilot is off.

Autopilot uses the declared harness and the project's launch profile.
Isolated mode uses a Shipit-owned checkout of the current main revision.
Main mode runs in the verified shared checkout and can see its local
changes. Use concurrency one when those runs need exclusive access to that
checkout. If the current project skill is missing, the harness receives its
text inline. The prompt identifies the run so the skill can associate
`shipit task report --run-id RUN` with it.

A crash or exit without a report fails the card and creates an inbox item.
A later explicit card change takes precedence over a stale exit. When a
restart cannot establish whether a launched process stopped, Shipit holds
its claim and shows an inbox item for the operator to verify and release it.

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
`SHIPIT_CONFIG_DIR`, `SHIPIT_DATA_DIR`, `SHIPIT_RUNTIME_DIR` and `SHIPIT_BIN`.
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
Explicit claim release currently requires a card.

## Watch cards in a phase

With project execution enabled, each watcher runs for the cards in its phase
that match its `statuses` filter. Omit the filter or leave it empty to include
every status. Watchers run independently of the phase's autopilot. A card
becomes due on the first scheduling pass after it qualifies. Later runs are
spaced by the declared `interval`, measured from the previous start. The
daemon checks about once per second. It waits for an active run to finish
before starting the next and starts with a fresh schedule after a restart.

Set `script` to a path relative to the flow source. Use a positive Go duration
for `interval` and optionally for `timeout`, which defaults to `30s`. Shipit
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
failures preserve the original notice and its resolution across restarts.

Losing eligibility, changing the watcher, pausing execution, or losing phase
trust stops the watcher and its process group. A timeout also stops the
group. In a repository flow, the phase must be trusted before its watcher
can launch.


## Metrics

The flow's `done` phase sets the lead-time endpoint. The board, metrics command
and daily reports show timing, exits, queue size and autopilot outcomes for
the configured phases. See [project metrics](metrics.md).
