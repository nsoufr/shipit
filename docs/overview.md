# Overview

```sh
shipit
```

The overview is Shipit's terminal board. Run it from any directory in a
foreground terminal. In a registered worktree it opens that project; elsewhere it
opens the project picker. Looking around changes nothing: no workflow, no
provider access, no harness. Only a dispatch that you confirm starts one.

## Keys

| Key | Action |
| --- | --- |
| Tab / Shift-Tab | Move through Overview and the project's phases |
| Up / Down | Move through every card and collapsed status, or through projects in the picker |
| Left / Right | Jump to the previous or next status |
| Space | Collapse or expand the selected status |
| Enter | Open the selected project or task, or expand a collapsed status |
| `s` | Run the phase skill of the selected task in the harness |
| `c` | Send a custom prompt for the selected task to the harness |
| `h` | Switch the phase's harness between Claude and Codex |
| `g` | [Move the selected card](#move-a-card) |
| `u` | Right after a move, move the card back |
| Shift+R | [Run menu](#run-automations-by-hand) of the selected card: run its phase skill now, requeue it or run its watchers |
| Shift+A | [Automations menu](#run-automations-by-hand) of the phase tab, or of the selected card's phase on Overview |
| Shift+P | [Pin or unpin](#pin-a-card) the selected card |
| Shift+F | [Search](#search) the cards of the current tab |
| `i` | Open the project [inbox](#inbox-and-decisions) |
| `m` | Expand or collapse the [metrics](#metrics-and-quota) |
| Page Up / Page Down | Previous or next range of records |
| Esc | Clear a search. On the board it does nothing else; overlays and boxes close with it |
| `p` | Choose another project |
| `A` | In a task below 100 columns, expand or fold the [agent sidebar](#agent-sidebar-and-footer) |
| `r` | Refresh now |
| `?` | Show or hide the keys of the current view, grouped as Navigate, Act, Automate and View. When they do not fit, the first and last rows say how many are above and below, and Up / Down and Page Up / Page Down scroll them. Short overlays (Move, Automations, Review, Launch, Projects) stay flat |
| `q` | Exit |

## The board

The Overview tab comes first and shows the cards of every phase. One tab for each
phase follows, in [flow](flows.md) order. The number on a tab counts the phase's
cards across all pages. Projects with more than 2,000 tasks, and reads that could
not count everything, show no numbers rather than estimates.

Cards are grouped by status, the statuses that need a person first: ◆ Waiting for
user, ✕ Failed, ■ Blocked, ◐ Running, ○ Queued, ✓ Complete. Statuses without
cards on the page are not drawn. A flow can add statuses and
[change glyphs and colors](flows.md#customize-status-icons-and-colors). Every
card appears at its recorded phase and status, including phases of a previous
layout, which only the Overview tab shows.

Each card shows its title and the first eight characters of its task ID. The
Overview tab adds the phase. Within a status, cards are ordered by their last
update, newest first, and by task ID when two share a time; a daemon that reports
no times leaves them in task ID order. Marks beside a card:

| Mark | Meaning |
| --- | --- |
| `!` | The card needs attention |
| `● Claude`, `● Claude ×2` | Running background sessions, with the newest one's harness |
| `6/6 runs` | A failed card: automatic runs used out of the limit |
| `retry 2/5 · in 3m` | A queued card waiting for its next automatic retry |
| `waits 1f4bd914 · failed` | A blocked card: its first unmet prerequisite and that one's status |

- **Collapse.** Space folds the selected card's status to its header, marked ▸.
  Arrows then stop on the header. Collapsed statuses stay so on every tab and
  page until you quit. A collapsed header offers no dispatch.
- **Bottom strip.** `Task` describes the selection, `Run` shows its dispatch
  actions, or the reason why this terminal cannot dispatch, and `Keys` shows the
  main keys. A key that would do nothing is not listed; `p project` is, and a row
  wider than the terminal drops `⇧F search`, then `g move`, then `i inbox`, so the
  hints that stay are whole. A selected collapsed status reads `Task  Queued · 3
  collapsed`. A key that still does
  nothing, such as Shift+A on a phase without automations, Shift+R on a card with
  nothing to run, or Enter, `s`, `c`, `h` and `g` while the daemon is
  disconnected, says why on the `Task` row for three seconds, key first:
  `Shift+A · Build has no autopilot, scripts or watchers`.
- **Cut lists.** When the rows of a page do not fit, the first or last visible row
  reads `… 12 more above · ↑` or `… 34 more below · ↓`.
- **Header.** It shows the page (`‹ p2 ›`) and `● live · as of` the snapshot time
  in UTC. When the project has unresolved [inbox](#inbox-and-decisions) entries,
  `⚑ 3 need you` precedes it and the `i inbox` hint carries the count; a daemon
  that does not report the count shows neither. If the daemon disconnects, the
  header shows `✕ daemon disconnected · stale since`, the board keeps the last
  page, the `Run` row reads `unavailable · daemon disconnected · r retries`, and
  `Keys` shows only `r refresh`, `p project`, `? keys` and `q quit`, until the
  daemon returns. When the daemon answered with an error instead, the rows say
  `snapshot unavailable`.
- **Pages.** Each page covers a range of task IDs, so a phase can have no cards on
  this page and some on a later one.

### Move a card

`g` opens a picker in place of the board rows. It starts at the card's own phase
and status.

| Key | Action |
| --- | --- |
| Left / Right | Choose the phase |
| Up / Down, or a digit | Choose one of the statuses that phase declares |
| `n` | Write an optional note. Enter then moves with it, Esc keeps it and returns |
| Enter | Move the card, with no further confirmation. Does nothing when nothing changed |
| Esc | Close without moving |

Choosing another phase preselects `queued`, or the phase's first status when it
declares no `queued`. The picker says what happens at the destination, such as
`Build autopilot is on · waits for autopilot order` or `Nothing starts: only
queued cards are picked up`. A phase or status that the flow no longer has is
listed first; you can leave it but not choose it again.

A move uses the displayed revision, the actor label `overview`, and the note or
`Moved from the overview.` as its summary. If the card changed in between, it is
refused and the board reloads.

After a move, the line under the tabs offers `u undo`. `u` as the very next key
moves the card back. Any other key withdraws the offer, and so does a terminal
too narrow to show it. The undo does not stop a run that already started, and it
is refused if the card changed.

`g` does nothing without a selected card, on a stale or failed board, or while a
move is pending. In an open task, `g` or **Move card** opens the same picker in a
box, without undo.

### Run automations by hand

Shift+R opens the selected card's run menu:

- **Run *skill* now**, when the phase declares an autopilot. It starts the same
  daemon run that an automatic claim would, on a free slot, even while the
  autopilot is off. The daemon runs only queued cards, so a failed or complete
  card is first requeued. If the trigger is then refused, the card stays queued.
- **Requeue in *phase***, for a failed or complete card. It moves the card to
  `queued` and resets its retry state. The card waits for autopilot order.
- **Run watchers now**, when the phase declares watchers: all of them, for this
  card.

Shift+A opens the phase's menu: turn the autopilot on or off, restart its script,
and run its watchers for every card in the phase. A phase with neither autopilot
nor watchers has no menu.

Choose an entry with a digit or Enter, check the box, and press `y`. An entry that
cannot run is dimmed with its reason, such as `execution paused` or `phase not
trusted`. The daemon checks again and reports other refusals, such as `Build has
no free slot`, on the line under the tabs, which stays until the next key. Each
trigger is recorded with the actor label `overview`. A task's page offers the same
triggers. For the CLI, see
[trigger automations by hand](flows.md#trigger-automations-by-hand).

### Pin a card

Shift+P pins the selected card, and again unpins it. Pinned cards move from their
status to a ◈ Pinned section at the top, on the page that holds their task ID.
Pins belong to the task. The daemon stores them per project, so they survive
restarts and reach every open overview. A pin changes nothing else: not the task,
its revision, Todoist or metrics. Flow runs cannot set pins.

### Search

Shift+F filters the displayed page as you type. It matches a part of the title,
full task ID or summary, ignoring case, and on the Overview tab also the phase
name. A phase tab searches only that phase.

While you type, letters and `?` go to the query. Up and Down move through the
matches, and Tab changes tab. Enter keeps the filter and returns the keys to the
board. Shift+F edits the query again (the strip writes it `⇧F`), Ctrl-U empties
it, and Esc clears the search.
Collapsed statuses count their matches. The query stays when you change tab, and
ends when you change project. On a phase tab with no match, the bar adds `· 2 in
Overview` when the Overview page of the same range is loaded and nothing has
changed since, counted as the Overview tab would match, phase names included;
otherwise `· Overview searches every phase` until you open Overview again.
Searching reads no more records.

### Metrics and quota

Metrics cover the last seven days. The collapsed row shows phase exits, the queue,
evidence gaps and stale data. `m` opens lead time and the figures of the open
tab's phase; Overview shows the flow's done phase. Durations read as `1m 32s`,
`2h 05m` or `<1s`. Lead time reads `Lead time to ship · 2h 05m mean · 2 measured
· 1 unknown` and is not drawn without a measured duration; the phase row always
names its phase, and the status row lists only the statuses with time. See
[project metrics](metrics.md).

When space permits, the open view also has two tables:

- **Quota · account**: use and time until reset of each harness's 5-hour and
  weekly windows. A harness that reported none has no row, and a window it did
  not report reads `unknown` beside the one it did; when no harness reported one,
  one dim row says `Quota not reported yet · refreshes every minute`. `seen 3h
  ago` marks a stale report.
- **Tokens · 30d**: the project's tokens by vendor and model.

A warning row appears for each harness at or above the
[quota threshold](configuration.md#quota-warning). Usage is read when a project
opens and at most once a minute. A failed read keeps the last report. See
[harness usage](harness-usage.md) for sources and rules.

### Refresh

The board and open task or inbox views reload within about a second of a change
that another client makes, and keep your place: tab, page, selection, scroll and
folds. The overview holds one
[daemon change wait](daemon.md#project-change-waits) for the open project.

- A reload waits while you type, search or confirm an action.
- Changes coalesce: one reload runs and at most one more is queued.
- The board also refreshes every 5 seconds, for time-based figures and session
  marks. Task details do not.
- A failed wait is retried after 5 seconds, doubling up to a minute.

### Colors

With `COLORTERM=truecolor` or `24bit` the board uses a fixed palette. Otherwise it
uses the terminal's own 16 colors and attributes. `NO_COLOR` keeps bold, faint and
reverse only. Purple marks selection, focus and the key to press; yellow, green
and red mark status. Each phase keeps one color, chosen by its name, on its tab
and its cards. From 30 rows the tabs are outlined; shorter terminals get one row.

## Run a skill or a prompt

- `s` runs the phase's skill. With several, it opens a picker with the declared
  autopilot skill first. A phase without skills still offers `c`.
- `c` opens a prompt of up to 4,000 bytes. Shift+Enter adds a line, Enter
  continues, Esc cancels.
- `h` switches between Claude and Codex for that phase until you quit. The
  default is the project's role for the phase (`investigate`, `shape`, `build` or
  `qa`), else Claude.

A review box names the task, its revision and phase, and the harness. Enter or `y`
launches. A dispatch is a session started for you: it changes no task or decision
and does not enable or start daemon execution.

**Directory.** When `shipit` was started inside a worktree of the project, the
harness starts at that worktree's root. Otherwise it starts in the project's
registered repository, in the first worktree that Git lists for it, after Shipit
verified that it still belongs to that repository. The launch verifies the
directory again and refuses a different one from the one you reviewed. Without a
directory, the reason replaces `s` and `c`:

| Message | What to do |
| --- | --- |
| `This project has no registered repository. Run shipit init in its Git worktree.` | Run `shipit init` there |
| `… registered repository at <path> is missing. …` | Restore the repository at that path |
| `… has no working tree that Git confirms. …` | Restore one of its worktrees |

**Prompt.** An installed skill is called by name (`/shipit-investigate` for
Claude, `$shipit-investigate` for Codex), followed by one line that names the
task, project, phase, revision and title. When the harness has no intact current
copy, the review says `sent inline` and Shipit sends the whole `SKILL.md` in
`<shipit-skill name="…">` tags before that line; run
[`shipit skills sync`](skills.md) to install it. A changed repository skill needs
acceptance first. A custom prompt is the task line, a blank line and your text.
The whole prompt is limited to 96 KiB.

### Launch settings

The project's [launch settings](configuration.md#launch-settings) choose the
model, effort, permission and extra directories, per harness and phase. The agent
sidebar and the review show them, for example `Claude · opus · effort high · plan
mode · +2 dirs`. Shipit passes them as the harness's own options. A resume uses
the settings of the conversation's harness and the task's phase.

The launch refuses, before it starts anything, when an extra directory is missing:
`The extra directory /path configured for Claude is missing or not a directory.
Restore it, or change it with shipit project launch set or unset.`

## Background sessions

With tmux 3 or later on `PATH`, a session keeps running after you leave it.

| Key | Action |
| --- | --- |
| Shift+← in a session | Return to the overview and leave the session running |
| `1`–`9` in a task | Return to the numbered session in the sidebar |
| `r` in a task | Return to the running session, or choose among several. Without one, reload |
| `x` in a task | End a session, after a review. Work the harness has not saved is lost |

When the harness exits, its session ends and the overview returns with `Claude
session ended`. Quitting the overview or stopping the daemon leaves sessions
running; open the overview again to return to them.

Without tmux, the harness runs in the foreground in place of the overview, which
returns when it exits, and nothing is recorded. Ctrl-C reaches the harness. Ctrl-Z
does not suspend it: Shipit continues it at once.

With `shipit_mcp` in the project's [launch settings](configuration.md#launch-settings),
a dispatch, a resume and a reopened run also get the [card tools](mcp.md) of their
card, in tmux and in the foreground. If Claude Code cannot take the server, the
overview shows `Claude cannot take the Shipit MCP server that shipit_mcp enables
…` and starts nothing.

Sessions run on a tmux server of Shipit's own, at `tmux.sock` in the runtime
directory. Shipit never connects to your own tmux server, also when you run it
inside tmux. The server reads no configuration file, has mouse support on, and
exits with its last session. The harness never receives Shift+←. The prefix
Ctrl-b and then `d` also detaches.

tmux carries only labels: project, task, harness, skill, phase, conversation,
directory and dispatch token, as user options such as `@shipit-task`. The
harness's arguments, environment and directory go through a private launch file
under `sessions/` in the runtime directory. `shipit session-exec` reads and
removes it before the harness starts.

### The daemon owns the sessions

The overview asks the daemon to start or end a session, and attaches to it
directly. A session does not belong to the terminal, directory or agent session
that the overview was opened from.

- **Start.** The daemon trusts nothing in the request: the task must exist, a
  resume's phase must still be the task's, and Git must confirm the directory as a
  worktree of the project. It reads the launch settings itself, finds the harness
  on its own `PATH` and builds the command line.
- **Environment.** The harness gets the daemon's environment, which is that of the
  shell that started the daemon, not of the shell you ran `shipit` in. Of the
  `SHIPIT_…` variables only the directory overrides reach it, so `shipit` in the
  session talks to the same daemon. See the
  [exact rule](daemon.md#environment). After you install a harness or export a
  variable, run `shipit daemon kill` and then `shipit`.
- **Record.** The daemon stores each session it starts: names and IDs, phase,
  skill, directory, start time, and the end and how it ended. The record is not
  part of the task and is not a daemon run. The overview shows only the record of a
  [lost session](#reopen-an-autopilot-run) that holds the card.
- **End.** The daemon looks at tmux every 2 seconds while recorded sessions are
  open, and closes a record [only on evidence](daemon.md#when-a-record-is-closed).

| Message | What to do |
| --- | --- |
| `Claude is not on PATH for the Shipit daemon. …` | Add it to `PATH` in the shell that starts the daemon, run `shipit daemon kill`, then `shipit` |
| `tmux 3 or later is missing or unusable for the Shipit daemon. …` | The same, for tmux |
| `Shipit could not start a session for Claude. Check tmux and try again.` | tmux failed or did not answer in time |
| `The prompt for Claude is longer than 96 KiB, …` | Shorten the task's title or the prompt |
| `The Shipit daemon is busy starting or ending other sessions, …` | Try again in a moment. The daemon works on four at once |
| `The Shipit daemon is not answering, so Claude was not started. …` | Quit and run `shipit`. The overview never starts the session itself |

### Harness views

Claude and Codex have their own view of running agents, which would take you there
instead of back to Shipit. Every session that the overview launches starts with
that view off, for that process only. Shipit never changes your harness
configuration.

- **Claude** runs with `CLAUDE_CODE_DISABLE_AGENT_VIEW=1`. This also turns off
  Claude's background agents, `--bg` and `/background`. Background shell commands
  and subagents still work.
- **Codex** runs with `-c tui.keymap.global.open_agents=[]`. Codex 0.174.0 accepts
  it. For any other version, Shipit first checks for up to 3 seconds that Codex
  loads its configuration with it. If not, Codex starts without it, and the
  sidebar and reviews say `This Codex does not accept Shipit's keymap override, so
  its agents key still opens Codex's own agents view.`

A [reopened autopilot run](#reopen-an-autopilot-run) also turns off Claude's
background tasks and runs Codex without its shared app server.

### Session hosts

Background sessions sit behind the interface `sessionhost.Host` in
`internal/sessionhost`: `Available`, `Start` from a directory, arguments,
environment and labels, `List`, `Attach` and `Kill`. Tmux implements it on the
dedicated server. Foreground runs each session in the terminal and lists nothing.
The daemon calls `Start` and `Kill`; the overview lists and attaches, and sends an
end to the daemon. Another host implements the same five operations and keeps the
labels for `List`.

## Task details

Enter on a card opens the task. Tab and Shift-Tab move between Summary, Comments,
Artifacts, Decisions and Conversations. Esc returns, arrows
select or scroll, Page Up and Page Down change page, and `r` reloads.

| Tab | Contents |
| --- | --- |
| Summary | Title with its short ID and revision, then phase, status, project and pull request, then foldable sections: original report, current description when it differs, relationships and release |
| Comments | Task comments, each headed by its author, age and short ID |
| Artifacts | Artifacts by version. `v` lists versions and Enter previews one |
| Decisions | Recorded decisions |
| Conversations | [Every Claude and Codex conversation of the task](#conversations) |

On Summary, Up and Down select a section, Space or Enter folds it, and `+` and `-`
expand or collapse all. Folds stay per task until you quit. More than eight related
tasks, or a report replaced by another description, start collapsed.

A preview verifies the artifact and shows up to 32 KiB. For a larger one, use
`shipit task artifact export`. Reports, descriptions, comments and inbox messages
render common Markdown, wrapped within 100 columns; links show their text and
target. A preview renders Markdown too when the artifact's name ends in `.md` or
its first non-blank line starts like a heading, a list item or a table row (`# `,
`- `, `* ` or `|`); a diff, a PEM block or a shell script does not, and any other
preview is verbatim. Terminal control sequences are removed. The preview's integrity row
shows the first eight and last five characters of the SHA-256.

The record tabs show `Page 2 · more` or `Page 2 of 2` only when there is more
than one page. An empty tab says what it holds: `No comments yet`, `No artifacts yet · skills
attach plans and reports here`, `No decisions yet · a harness records one when it
asks you something`, `No versions yet`.

### Names before IDs

Every screen refers to an entity by its title or recorded description, with the
short ID (first eight characters, plus `/N` for plan and artifact revisions) only
beside it in dim, or on a dim row under the name when it does not fit.
Confirmation boxes open with the name and keep the full ID below it, because the
daemon re-checks that. Without a
title, a screen uses the recorded description (author, harness, time, state,
count), else the kind as a word before the short ID. It never invents a title.
Titles, messages and harness text get the sanitising and truncation of card titles.
Text a person typed and prompts inside a harness session are left as written.
Directories are one row, cut from the left to `…/<tail>`; subjects and titles
wrap at spaces, and only a word longer than the row is split.

**Rename task** under `a` changes only the title, against the displayed revision,
after `y`. A blank or unchanged title is refused. A Todoist-bound project exports
it like any title edit.

### Agent sidebar and footer

Every task tab has the agent sidebar on the right. Below 100 columns it folds to
one dim row above the content, `Agents · 1 running · …/repo · A expands`, and `A`
expands or folds it; the Task, Phase, Status and Project rows then stay above the
scrolling body. Open, it shows:

- the number of running sessions, the directory that a dispatch would use, and the
  launch settings that apply;
- **Current phase**: sessions and daemon runs of the task's recorded phase;
- **Past phases**: the others, each with its phase;
- the number of conversations and daemon runs, with `v` to open Conversations.

| Row | Marker | Example | Key |
| --- | --- | --- | --- |
| Running session | `●` | `Claude · running · started 7m ago`, with the conversation's title | Its number |
| Ended session | `○` | `Claude · ended 5m ago` | Through `v` |
| Daemon run | `◇` | `Claude · daemon run · 32m ago` | Through Conversations |
| Finished daemon run | `✕` failed or timed out, `✓` reported | `Claude · run 6/6 · manual · failed · 4m ago`, with its reason | Through Conversations |

A row belongs to the phase recorded when its work started: on the run record, in
the dispatch line of the conversation's first message, or in the session's label.
Without one it is under Past phases as `phase unknown`. Numbers count running
sessions, current phase first, then newest first. Beyond nine, `r` lists all. When
space is short, past phases fold first, then ended work of the current phase. A
count such as `3+` or `32+` is a lower bound, because a read was cut or is capped.

The footer has up to three rows:

- **Skills**: the phase's skills, as `s` for the default and `s2` to `s9` for the
  next (`s`, then the digit), `c` for a custom prompt and `h` for the harness. If
  this terminal cannot dispatch, the reason is shown instead.
- **Actions**: what the daemon offers for this task, as `a`, `a2` and so on (`a`,
  then the digit). Move card opens its picker; every other action has a review.
- **Keys**: session keys, the tab's keys (`Tab tabs` moves between them), then help and back. The `?` overlay of a task groups them as Navigate (tabs, selection, scrolling, Esc), Act (dispatch, sessions, return or reload, workflow actions, Move card, Shift+R) and View (folds, `v`, help, quit); it has no Automate group.

A running Codex autopilot session appears once, with a number. Press it, or
Enter on its live row in Conversations, to join. Several clients can join the same
session, and each leaves with Shift+←. The daemon keeps supervising the run. After
Shift+← the task shows one banner, `Claude is still running · ⏎ or r to return`,
and the session's sidebar row; nothing else repeats it.

## Conversations

The Conversations tab lists the task's Claude and Codex conversations, newest
first: those you dispatched, resumed or started yourself, and those of autopilot
runs. `v` opens it from any task tab except Artifacts.

```text
Conversations · 4
› ● Claude · 12m ago · live
    “shipit-shape”
    /home/you/dev/project · 0199a213-81c0-7800-8aa1-bbab2a035a53
  ◇ Codex · autopilot · 40m ago · ready
    “shipit-delegate”
    run run_b1da5536 · 0199c1a7-…
  ◇ Codex · autopilot · 1h ago · released
    “shipit-delegate”
    cannot be resumed · workspace released
    Codex · 2d ago
    “Why does Shipit task 1a2b… fail?”
    /home/you/dev/project-linked · 0199b8f0-…
Daemon runs
  Claude · ready · run run_7e8f…
```

`●` marks a live conversation and `◇` an autopilot one. The heading has no count
while the list is loading, partial or unavailable.

| Conversation | Enter or `r` |
| --- | --- |
| Live, of either origin | Attaches to its session |
| Ended, not autopilot | Reviews resuming it in a new session, in the directory it was recorded in |
| Autopilot, `ready` | Reviews [reopening its run](#reopen-an-autopilot-run) |
| Autopilot, `released` | Nothing. Shipit removed the run's workspace |
| Autopilot, `no continuation` | Says `This run cannot be reopened:` and why: the run is still recorded as running, its process is uncertain, it has no continuation, or it used the main checkout |

An autopilot conversation never takes the plain resume, which would bypass the
ownership checks. A plain resume first checks with Git that the directory is still
a worktree of the project, else it refuses: `The conversation's directory is no
longer a worktree of this project, so Shipit will not resume it there.` It changes
no task.

**Daemon runs** lists the runs that have no conversation above:
live, ready, and released ones, which cannot be selected. While the conversation
list is incomplete, it lists every run.

### Which conversations belong to a task

A conversation belongs to the task when its first user message contains `Shipit
task <task-id>` and the harness recorded it in one of two places:

- a directory that Git lists as a worktree of the project, other than Shipit's
  run checkouts. Every dispatch has that text, and your own prompt can include it;
- a run checkout of this project,
  `<data dir>/workspaces/<project-id>/run_<id>/checkout-run_<id>`, when the first
  message is the daemon's own run prompt for this task and names the same run. The
  checkout need not exist any more. A conversation that you start yourself in a run
  checkout is not listed.

An **autopilot conversation** is one that the daemon's run prompt opened:
`[$|/]<skill> Shipit task <task-id> in project <project-id> (phase <phase>,
revision N, run run_<id>).`, also when the run used the main checkout. Only the
envelope that the daemon wrote counts, so such a conversation is listed for that
one task, whatever its skill, title, description or script input quote. With an
installed skill, the envelope opens the message. With an inline skill, it is the
envelope followed, to the end of the message, by the daemon's own brief, whose
sections share a random nonce that quoted text cannot reproduce. An inline prompt
without that brief is not listed. A run without a card (`Shipit project
<project-id> (phase <phase>, run run_<id>). This run has no card.`) belongs to no
task.

### How Shipit reads them

Shipit records nothing. On every task load it reads the harnesses' own files,
read-only:

- **Claude**: `projects/<directory slug>/<session-id>.jsonl` under
  `SHIPIT_CLAUDE_CONFIG_DIR`, else `CLAUDE_CONFIG_DIR`, else `~/.claude`. Only the
  directories of the project's worktrees and run checkouts are read.
- **Codex**: `sessions/YYYY/MM/DD/rollout-*.jsonl` under `SHIPIT_CODEX_HOME`, else
  `CODEX_HOME`, else `~/.codex`.

Transcripts are untrusted. Shipit opens only regular files under the store root,
never through a symlink out of it, and never a FIFO or device. Per load it reads at
most 1,000 transcripts per harness and the first 512 KiB of each. Reaching a bound
marks the list partial.

The title is the newest custom or generated title that the harness recorded, read
from up to the last 512 KiB of a matching Claude transcript and of Codex's
`session_index.jsonl`. Otherwise it is the skill's name or the first line of the
first message. Titles drop control and bidirectional characters and keep at most
120 characters.

A dispatch line carries a unique session token (`Shipit task <id> in project <id>
(<phase>, revision N, session <uuid>): …`), also stored as the tmux option
`@shipit-dispatch-token`. Claude Code 2.1.337 or later in 2.x also gets a
conversation ID at launch, stored as `@shipit-conversation`. Either ties the
transcript to the running session.

## Inbox and decisions

`i` on the board opens the project inbox. Enter opens an entry or the selected
evidence, `t` opens its task, and `a` opens the actions menu.

- **Acknowledge read** and **Resolve** are separate. Opening an entry does neither.
  A resolution, acknowledged or dismissed, records only that.
- **Move card** and **Rename task** ask for no actor label. The inbox actions do;
  the label is audit text. It opens filled with your user name from `USER`, else
  `overview`, and remembers what you last entered until you quit.

The box opens with the name, a title or the message's first line, and keeps the
full ID under it, because the daemon re-checks that. Review it and press `y`. The
daemon checks that it still applies. After a denial or an uncertain result, look at the refreshed records
before you choose again. `Subject changed or was removed` means that the record changed
since it was displayed. Provider hints are displayed as evidence.

## Reopen an autopilot run

Enter on a `ready` run continues its conversation in the worktree it ran in, after
a review. It opens in a [background session](#background-sessions) like any other:
Shift+← leaves it running, Enter or `r` returns, `x` ends it, and it outlives the
overview and the daemon. It works for Codex and Claude, on macOS and Linux.

While the session is open, Shipit keeps the run's workspace and starts no run on
the card. End the session when you are done. A second open of the same run shows
the same session.

The daemon releases the card when it sees that the session ended, also after a restart
of the computer. If tmux no longer lists the session and its end cannot be proved, the
sidebar shows `? Codex · session lost` and the card stays held. `x` ends it, after a
review.

| Message | What to do |
| --- | --- |
| `Reopening an autopilot run needs tmux 3 or later on PATH.` | Install tmux. There is no foreground session for a run |
| `The card has a running agent, or this conversation is already open in another session. …` | Return to that session with `r`, or end it with `x` |
| `Could not end the lost Codex session. …` | End the process that works in the run's checkout, or check tmux, then press `x` again |
| `The card changed since the review. …` | Review the run again |
| `The daemon has no verified conversation of this run, …` | Nothing: the run recorded no conversation ID |
| `The run's checkout is released, changed place or is no longer the one Shipit made. …` | Inspect the checkout and its Git worktree registration |
| `A Codex process still runs in the run's checkout. …` | End that process |
| `Resuming the run needs Codex 0.174.0 or later, or Claude Code 2.1.337 or later in 2.x. …` | Check the CLI in a terminal, and update it if needed |

The messages about the daemon, tmux and `PATH` are those of
[every session](#the-daemon-owns-the-sessions). See
[what the daemon checks](harness-execution.md#reopening-an-ended-run).

## Planned changes

Not implemented yet. [PRODUCT.md](../PRODUCT.md) states the contract, and the
[design handoff](design/overview-redesign-handoff.md) draws the screens.

### Tabs

The tabs become Summary, Details, Comments, Artifacts, Decisions and
Conversations. Details holds the task's identity and Relationships: graph, parent,
children, depends on, dependents, split from and shared plan.

Each daemon run also gets its recorded time, and a related task's ID row also
carries its phase and status.

### References

A reference to another entity is underlined. Up and Down move through references
and foldable sections together, in reading order. Only one thing has focus, and the
Keys row names what Enter does.

| Reference | Enter |
| --- | --- |
| Task | Opens its details |
| Project | Opens its board |
| Plan or other artifact version | Opens its preview |
| Conversation | Opens its resume review, or returns to it when live |
| Daemon run | Opens its **Open daemon run** review |
| Pull request | Opens its page in the browser |

A pull request opens with `/usr/bin/open` on macOS, or `/usr/bin/xdg-open` on Linux
when `DISPLAY` or `WAYLAND_DISPLAY` is set, with only its validated `https` URL as
argument and bounded to 3 seconds. Otherwise the overview shows `Could not open a
browser. Open <url>`. Opening a reference changes no record and starts no harness.

### Dispatch a phase skill for a range

On a phase tab, use Shift+Up or Shift+Down from a card to select the visible
cards from that card to the cursor, in display order. Reverse direction to
shrink it. The range skips collapsed statuses and includes each visible pinned
card once. Esc clears it. Changing the page, filter or phase clears it too. A
refresh that moves other cards between its cards keeps it; it clears when one
of its cards changes revision or phase or leaves the page.

Press `s` to choose the phase skill and review the selected cards together.
The review shows each card's revision, the shared harness, skill and
directory, and the resolved launch profile when configured. Use Up and Down
to scroll through wrapped review lines. Esc cancels. Enter starts one
background session per card in display order. The sessions can run
concurrently. Batch dispatch requires tmux 3 or later on PATH.

Shipit checks the reviewed cards before starting the batch and rechecks
each before launch. It stops at the first failure, changed card or
uncertain start. The results name each started session and identify
failed, uncertain and unattempted cards. Existing sessions keep running.
Before retrying an uncertain card, open its Summary and compare the reported
token with the Dispatch rows, which show live session names and their tokens.
A live session with no confirmed record remains uncertain and may be removed
by daemon cleanup. Shipit does not automatically retry a batch.
