# Overview

Run `shipit` with no command in a foreground terminal. Shipit opens the registered project for the current Git worktree. Outside a registered worktree it shows the local project picker. Press `p` to switch projects at any time.

| Key | Action |
| --- | --- |
| Tab / Shift-Tab | Move through Overview and the project’s configured phases |
| Up / Down | Move through every card and collapsed status on the page, or through projects in the picker |
| Left / Right | Jump to the previous or next status |
| Space | Collapse or expand the selected status |
| Enter | Open the selected project or task details, or expand a collapsed status |
| s | Run the selected task's phase skill in the harness |
| c | Send a custom prompt for the selected task to the harness |
| h | Switch the harness of the selected task's phase between Claude and Codex |
| Shift+F | Search the cards of the current tab |
| Shift+A | Open the automations menu of the phase tab, or of the selected card’s phase on Overview |
| i | Open the project inbox |
| m | Expand or collapse the metrics, with phase figures, quota and token usage |
| Page Up / Page Down | Browse the previous or next range of records |
| Esc | Clear an active search, otherwise choose another project |
| p | Choose another project |
| r | Refresh immediately |
| Shift+R | Open the run menu of the selected card: run its phase skill now, requeue it or run its watchers |
| Shift+P | Pin or unpin the selected card |
| ? | Show or hide the keys for the current view |
| q | Exit |

The header names the project and shows the page and connection state on the right: `p1 ›` when later pages exist, `‹ p2 ›` in the middle and `‹ p3` on the last page, followed by `● live · as of` the snapshot time in UTC. When the daemon disconnects the header shows `✕ daemon disconnected · stale since` the last snapshot time and the stale board stays visible. Each phase tab shows how many cards that phase displays across every page of the project, and the Overview tab shows the total of every phase. The daemon counts them in the same read as the page, up to 2,000 tasks. Larger projects, older daemons and incomplete count reads show tabs without numbers rather than estimates. Each tab label is the name in bold and its count in dim text. From 30 terminal rows the tabs are outlined on three rows: the Overview tab is set apart by three cells, the phases are joined by a dim `›` as a pipeline, and the selected tab is outlined in the active colour under a purple top edge and open at the bottom, while the others are closed by a baseline across the full width. Shorter terminals get one row of tabs, the selected one in reverse video. Either way a narrow terminal scrolls the tabs so the selected tab stays visible. The snapshot reply carries the counts in an optional `phase_counts` member. Current clients accept replies without it. Older clients reject unknown reply members, so upgrade the CLI and daemon together.

The board is one full-width list under the phase tabs. Each status with cards on the current page has a header with its glyph, name and count on that page: ◆ Waiting for user, ✕ Failed, ■ Blocked, ◐ Running, ○ Queued and ✓ Complete, in that order, so the statuses that need someone to act come first. Statuses without cards on the page are not drawn. The order is for display only and does not change task status. The board opens with the first card in this order selected. The selected card sits on the selection band across the row, with an accent `▌` in its first cell, and its status header name is in the accent colour. Titles are regular weight. Each card shows its title and the first eight characters of its task ID, and an exclamation point beside a card marks attention. The list scrolls to keep the selected card visible. Space collapses the status of the selected card to its header, marked ▸ after the count, and selects that header. Up, Down, Left and Right stop on a collapsed header instead of its cards, and the strip names the status and how many cards it hides. A collapsed header offers no dispatch actions. A selected collapsed header sits on the selection band. Space or Enter on the header expands it and selects its first card. Collapsed statuses stay collapsed on every tab and page until the overview exits, and on the Overview tab a collapsed status hides its cards of every phase. When a refresh moves the selected card into a collapsed status, the selection moves to that header. The strip at the bottom is a rule and three rows, each with a dim label: `Task` shows the selected card’s short task ID in bold, then its phase, status and revision, then its summary; `Run` shows its dispatch actions; `Keys` shows `⏎ open task`, `^F search`, `i inbox`, `? all keys` and `q quit`, with `g move` after `⏎ open task` when a card is selected, the board is live and no move is pending. No key appears on two rows. After `c custom prompt` the `Run` row offers `R run…` when the card menu has a declared automation or an available requeue, and `A automations` when the card’s phase declares an autopilot; below 100 columns these two come first. With no card selected the `Task` row reads `No card selected` and there is no `Run` row; on a selected collapsed header the `Task` row is replaced by the status and how many cards it hides, there is no `Run` row and `⏎` reads `expand`. Before the first snapshot arrives only the `Keys` row is shown. The strip keeps its height, so outlined tabs cost the board only their two extra rows. The board refreshes in the background and keeps the selected task by its ID when it remains on the page. Each page scans a bounded range of task IDs. A sparse page can have no cards for the current phase while later pages still contain tasks.

The project’s [flow](flows.md) supplies the names and order of the phase tabs.
To change the glyph or its color for one phase, see
[Customize status icons and colors](flows.md#customize-status-icons-and-colors).

Overview counts and displays every card at its recorded phase and status,
including cards in phases from previous layouts.

**Move a card (Task 73).** Press `g` on a selected card to open the move picker where the board rows are; the header, tabs, metrics and strip stay. It is headed `Move <card title>` with the dim short task ID and has three labelled rows:

- `Phase`: the phases of the project flow in order, each in its phase colour. The chosen phase is on the accent key block, and the card's own phase is followed by a dim `now`. Left and Right choose the phase and stop at the ends. A row wider than the terminal scrolls with them, with a dim `‹` or `›` where phases are hidden.
- `Status`: the statuses the chosen phase declares, numbered `[1]`… with the board's glyphs. The chosen status has the accent `›` and a bold name, and the card's current status reads ` · now` on its own phase. Up and Down or a digit choose the status; digits reach the first nine. When the terminal is short the list scrolls to keep the chosen status visible.
- `Note`: `none   n adds one`, or the note. `n` edits it: typed and pasted text goes to the note (a paste while the note is not edited is ignored), digits and `?` included, Enter moves with it and Esc returns to the picker and keeps the text.

The picker opens on the card's own phase and status. Choosing another phase preselects `queued`, or the phase's first status when it declares no `queued`, and returning to the card's phase restores the card's status. Under the rows, `<Phase> · <Status>  →  <Phase> · <Status>` shows the move, or `<Phase> · <Status> · pick another phase or status` while nothing changed. The dim line below says what happens at the destination: `<Phase> autopilot is on · waits for autopilot order`; `<Phase> autopilot is off · nothing starts by itself`, or `is paused`; `<Phase> has no autopilot · nothing starts by itself`; and, for any status other than queued, `Nothing starts: only queued cards are picked up`. The last row lists the keys, `⏎ move   ← → phase   ↑ ↓ 1–6 status   n note   esc cancel`, and the strip's Keys row reads `⏎ move   esc cancel   ? all keys`.

Enter moves the card with no further confirmation, and does nothing while the destination is where the card is. Esc closes the picker without moving. The move is the regular revision-fenced card move at the displayed revision, with the `overview` actor label and the note as its summary, or `Moved from the overview.` without one. The result line under the tabs then reads `✓ Moved to <Phase> · <Status> · <title>   u undo`, and on the Overview tab the card stays selected in its new phase. The line always fits the terminal with `u undo` whole: the title is shortened, or left out, to make room, and a terminal too narrow for the hint shows the line without it and offers no undo. `u` as the very next key moves the card back to its previous phase and status at the revision the move returned, with the summary `Undo the move from the overview.`; any other key, or another result replacing the line, withdraws the offer. The undo does not stop a run that already started, and a card that changed in between is refused with `✕ Subject changed or was removed. Review refreshed evidence and choose again.` A refused or failed move shows `✕` and its outcome on the same line, and the board reloads either way.

`g` does nothing without a selected card, on a stale or failed board, or while a move is pending. It works on the selected search match and keeps the query. A card in a phase the flow no longer has shows that phase first, dim and marked `now`; it can be left but not chosen again. A card whose status its phase does not declare lists that status first, so the picker still opens on the card's position.

In an open task, `g` on the Summary and on an artifact preview, and **Move card** under `a`, open the same picker in a 66-column box titled `Move card`, or the terminal's width when narrower. Its first rows are the task title and the dim `<short ID> · rev N`. There the outcome goes to the task's output line, `Moved to <Phase> · <Status>` or the refusal, the task stays open and reloads, and there is no undo.

To rename a task, open it and choose **Rename task** under `a` in its summary (`a2` on the Actions row). The input starts with the current title, keeping only the characters you could type; edit it and press Enter, then `y` to confirm against the displayed revision. Only the title changes: description, priority, labels, phase and status stay as displayed. A blank or unchanged title is refused, and a task changed by another client since it was displayed is left alone with `Subject changed or was removed`. The rename is the same `task.update` as `shipit task update --title`, so a Todoist-bound project exports it like any other title edit.

**Manual triggers (Task 67).** Every automation of a phase can be started by hand, now. `Shift+R` on a selected card opens its run menu under the board's metrics, headed `Run for <card title>` in bold with the dim short task ID. Its entries, in this order and numbered `[1]`, `[2]`… from the top:

- `Run <skill> now`, hint `daemon run · <Harness>`, when the card's phase declares an autopilot. It starts the same daemon run an automatic claim would, on a free slot of the phase, even while the phase's autopilot toggle is off. The displayed card revision fences it. The daemon triggers only queued cards, so on a failed or complete card the overview first requeues it with the regular fenced move (its box adds the `Move` row) and then triggers the requeued revision; a refused trigger leaves the card queued, and the result line reads, for example, `✕ <title> queued in Build, not started: Build has no free slot`. Other statuses show `only queued, failed or complete cards`.
- `Requeue in <phase>`, hint `waits for autopilot order`: the regular revision-fenced move to `queued` in the same phase with the `overview` actor label, which resets the card's retry state. Only failed or complete cards can be requeued.
- `Run watchers now`, hint the watcher scripts such as `./ci_green`, when the phase declares watchers: every watcher of the phase for this card.

`Shift+A` opens the automations menu of the phase tab, or of the selected card's phase on Overview, headed `<Phase> automations` with the dim autopilot state (`· autopilot on`, `off` or `paused`): `Turn autopilot off` or `on`, `Restart script` with the script path when the phase declares a script, and `Run watchers now` with the scripts and the number of the phase's cards, for every card of the phase. A phase with neither autopilot nor watchers opens no menu.

The first available entry is marked with the accent `›`. A digit or Enter on the marked entry, which Up and Down move, opens its confirmation; Esc closes the menu. Under the menu `1–N choose   esc cancel` counts the entries that can be chosen, and the strip's Keys row reads `⏎ choose   esc cancel   ? all keys`. An entry the overview already knows cannot run is dimmed, offers no digit and names its reason: `execution paused`, `phase not trusted`, `flow paused` while a user flow has a problem, `already running` for a running card, `only queued, failed or complete cards` for a run on another status, `only failed or complete cards` for a requeue, and `autopilot is off` or `autopilot paused` for a script restart, which only a script the daemon wants running allows. The daemon re-checks every trigger and reports any other refusal, such as a full phase, after the confirmation.

Every trigger, and the autopilot toggle, opens a confirmation box titled with the entry: `Subject` names the card title and its full ID and revision, or the phase; `Starts <Harness> · <skill> · <Phase>` for a run, `Move <Phase> · <status> → <Phase> · queued` and `Resets retry state` for a requeue, `Runs <watcher> for <short ID>` or `for N cards`, `Stops` and `Starts` the script for a restart and `Autopilot on → off` for the toggle; then `Check` and `y confirm   esc cancel`. The box is 66 columns wide, and two columns narrower than a terminal below 100 columns. After `y` a result line under the tabs reports the outcome until the next key: in the success colour, for example `✓ delegate started on <title> · run <short run ID>`, `✓ <title> queued in Build · retry state reset`, `✓ ./ci_green started for 1 card · 0 already running`, `✓ ./poll_reviews.sh restarted` or `✓ Build autopilot off`; in the failure colour `✕` and the refusal, such as `✕ Build has no free slot` or the stale-subject message. Board refreshes keep the line. Each trigger is recorded with the `overview` actor label.

In task details the Actions row lists the card's available triggers after `Move card` and `Rename task`, and before them on terminals narrower than 100 columns, each trigger with the same confirmation. `Shift+R` on a task tab opens the same card menu; the Keys row does not repeat it.

A failed card shows its automatic runs in the failure colour where the retry mark goes, for example `6/6 runs`. A queued card in backoff displays the upcoming automatic retry and remaining time,
for example `retry 2/5 · in 3m`. A daemon-blocked card shows the current status of its first unmet
prerequisite, for example `waits 1f4bd914 · failed`. The audit includes all
unmet prerequisite IDs with their phases and statuses.

Press `Shift+P` to pin the selected card, and again to unpin it. Pinned cards
are listed in a ◈ Pinned section above Waiting for user, in page order, and
leave their status section, so each pinned row shows its status glyph before
the title. The Pinned section folds, counts search matches and is reached with
Left and Right like a status section. A pin belongs to the task, so a task with
both a Ship and a TAD card has both pinned. The daemon records pins for each
project, and every open overview of the project shows the change. Pins
persist across restarts. Setting a pin is idempotent, so retrying an
uncertain write is safe. A pin is a board preference only. It does not change
the task, its revision, phase, status or Todoist projection, and it is not
counted in metrics or recorded as a workflow decision. Flow runs cannot set
pins. Pinned cards are drawn from the displayed page: a project with more than
one page shows a pinned card on the page that holds its task ID. The snapshot
marks a pinned card with an optional `pinned` member and pins are set with the
`task.pin.set` daemon method. Older clients reject the unknown member once a
card is pinned, and older daemons refuse the method, so upgrade the CLI and
daemon together.

The board opens on the Overview tab, before the phase tabs. It shows the cards of every phase for the same range of task IDs in the same status sections, and each row names its phase before the short task ID in the phase’s colour, padded to the widest name among the flow’s phases and the page’s cards (seven cells for the default flow). The phase column is at most 12 cells: a longer name ends in `…` on the row, while its tab and the strip show it in full. At narrow widths the title is shortened before the phase word and the ID.

Press Shift+F to search. A search line under the tabs shows the query, how many cards on this page match out of the tab’s cards, and the tab it searches. Matching is a case-insensitive substring of a card’s title, full task ID and summary, and on the Overview tab also its phase name. A phase tab searches only that phase’s cards; the Overview tab searches every phase. The list filters as you type. While the search line has focus, letters, `?` and other shortcut keys are typed into the query; Up and Down move through the matches, Tab and Shift-Tab change tab, Backspace deletes a character and Ctrl-U empties the query. Enter keeps the filter and returns the keys to the board, where Enter opens the selected match as usual. Ctrl-F edits the current query again. Esc clears the search and shows every card; with no search active, Esc chooses another project. When the selected card stops matching, the first match is selected. Collapsed statuses stay collapsed while searching: their headers count the matching cards, and a selected header stays selected while its status has matches. A query with no matches shows `no cards match` with the query. The query stays active when you change tab and applies to the new tab’s cards. Choosing another project clears it. Searching only filters the displayed page; it does not read more records or change any task.

The board uses a fixed truecolor palette when the terminal declares it with `COLORTERM=truecolor` or `24bit`, and otherwise maps every colour to attributes and the terminal’s own ANSI-16 colours: dim text is faint, the accent is magenta, the selection band is reverse video and phase names keep the terminal’s foreground, with Backlog faint. Each phase has one colour, chosen by its ID rather than its position, and the same on its tab and on card rows: Backlog, Shaping, Build, QA, Ship and TAD keep their own, and any other flow phase gets turquoise `#40d8c0`, clay `#c08c78`, steel blue `#5f9cc8` or peach `#f2c0a8` from the FNV-1a hash of its name, so reordering a flow keeps its colours. In ANSI-16 those phases keep the terminal’s foreground. Purple marks only selection, focus and the key to press; yellow, green and red mark only status. The background is never painted, except for the selection band and the primary key block in truecolor. With `NO_COLOR` set the board keeps bold, faint and reverse and drops every colour, and output that is not a terminal is plain text. A stale board draws the selection band, the selected tab and the tab counts faint. Task details and the other views use only attributes and ANSI-16 colours.

Historical delivery and monitoring evidence is available in task details. In
the six-phase example, the Ship and TAD tabs show cards placed there by an
operator, skill, or watcher.

Metrics cover the preceding seven days through the most recent UTC minute boundary. The collapsed row shows total phase exits, the queue at the window end, evidence gaps and stale data. Press `m` for the window, lead time, and the open tab's phase figures. The Overview tab shows details for the flow's done phase. Switch to a phase tab to see its elapsed time by status, exits, queue and autopilot outcomes. Quota and 30-day tokens appear below the phase figures when space permits. See [project metrics](metrics.md).

Below the collapsed row, a warning appears for each harness at or above the configured [quota warning threshold](configuration.md#quota-warning), 80% by default. The warning gives the reported percentage, reset and age when available. A narrow terminal keeps the percentage. Unknown windows produce no warning. The board keeps its last successful page visible when the daemon disconnects and refreshes when it returns.

The `Quota · account` table has one row per harness (Claude, Codex) with a 20-cell bar, the percentage used and the time until reset of the 5-hour window and of the week. Quota belongs to the harness account. The bar and percentage turn the warning colour at the threshold and empty cells use the rule colour. A window without a current harness report reads `unknown` in dim with no bar; a stale report ends its row with `seen 3h ago`. The `Tokens · 30d · 58.1M total` table shows the open project's tokens by vendor (Anthropic, OpenAI) with `in`, `out`, `cache` (cache reads), `total` and `share` of the grand total. Vendor rows have a bold total; model rows are indented and dim, and a vendor with one model has none. Counts use one decimal and a unit (`58.1M`, `940.2K`). Skipped or malformed harness input and reached read bounds are counted below the table. [Harness usage](harness-usage.md) describes the sources, deduplication and staleness rules. The overview reads usage when a project opens and at most once a minute after that; a failed read keeps the last report, and with none the open view says `Quota and tokens unavailable`.

The dashboard reads the local daemon for both tracking backends. Viewing or navigating it does not change workflow, require provider access, or start a harness; only a reviewed dispatch starts one. Inbox entries are also available through `shipit inbox`. Overview is interactive and requires terminal input and output. Other Shipit commands continue to provide structured JSON.

## Refresh

The overview keeps one daemon change wait (`project.changes.wait`, see [the daemon](daemon.md#project-change-waits)) open for the open project, so a change another client makes, such as an agent running `shipit task update`, shows within about a second. When the wait reports a change, the board reloads and keeps the selected card. If task details or the inbox are open, the open view reloads too, in place: the tab, page, selection, scroll position and Summary folds stay as they were, and the loaded records stay on screen until the new ones arrive.

- A reload waits while input is open: the board search, or an action being chosen, reviewed, typed (a decision note or custom prompt) or run. It starts when the input closes.
- Changes coalesce: one reload runs at a time, and changes during it queue at most one more.
- Switching projects ends the wait and opens one for the new project; the project picker holds none.
- The board also still refreshes every 5 seconds, which keeps time-based figures and session markers current and is the only refresh against a daemon without change waits. Task details are not refreshed on that timer.
- A wait that fails is retried after 5 seconds, doubling up to a minute, while the 5-second refresh carries on. A daemon from before change waits answers `unknown_method`; the overview then polls until it switches project. The header shows the live, stale or disconnected state from the board reads as before.

## Running a skill or a prompt

Dispatch is the featured action. The strip's `Run` row shows the selected card's dispatch, for example `Run        s  shipit-investigate in Codex   c custom prompt   h switch to Claude`, with the phase skill's key drawn as a block in the accent colour. When this terminal cannot dispatch, the reason replaces `s` and `c`. On task details, the [footer](#agent-sidebar-and-footer) lists the phase skills, custom prompt and harness toggle, along with the available workflow actions. The `a` key opens card, inbox and native continuation actions.

- `s` runs the only skill declared for the task's phase or opens a picker for multiple skills. The default flow has a skill for each of its six phases. The board preview uses the recorded phase.
- `c` opens a prompt input. Type the prompt, press Shift+Enter for a new line and Enter to continue. Esc cancels. Prompts keep up to 4,000 bytes.
- `h` switches between Claude and Codex for that phase for the rest of the session. The default is the project's configured role harness for the phase (`investigate`, `shape`, `build` or `qa`), else Claude.

### Launch settings

The project's [launch settings](configuration.md#launch-settings), set with `shipit project launch set`, choose the model, reasoning effort, permission and extra directories each harness starts with, per phase. When any apply, the agent sidebar shows them under the directory, for the harness `h` selects and the task's canonical phase, for example `Claude · opus · effort high · plan mode · +2 dirs` or `Codex · effort high · workspace-write · approval on-request`, and the launch and resume reviews repeat the line. Every launch kind passes them as the harness's own options, before the prompt or conversation ID:

- Claude: `--add-dir=DIR` for each directory (attached with `=`, because the option takes several values and must not absorb the prompt), `--model`, `--effort` and `--permission-mode`, then `--session-id <uuid> <prompt>` or `--resume <id>`.
- Codex: after `resume` and the keymap override, `-m`, `-c model_reasoning_effort="…"`, `-s`, `-a` and `--add-dir DIR` for each directory, then the prompt or conversation ID. `codex resume` accepts all of them.

A resume uses the settings of the conversation's harness and the task's phase. The launch refuses, before starting anything, when a configured extra directory is not an existing directory: `The extra directory /path configured for Claude is missing or not a directory. Restore it, or change it with shipit project launch set or unset.` Without launch settings nothing is added and each harness uses its own defaults, except that a phase role's configured model applies to its own harness. The overview reads the configuration when it opens; reopen it after changing the settings. Daemon-recorded native sessions are unchanged.

Each request opens a review box naming the task, its revision and phase, and the harness. Press `h` there to switch the harness, then Enter or `y` to launch. Shipit leaves the overview and starts `claude` or `codex` from `PATH` in this terminal, in the task project's directory. When `shipit` was started inside a Git worktree of that project, such as a linked worktree, the harness starts at that worktree's root. Otherwise it starts in the project's registered repository, wherever `shipit` was started: the overview asks the daemon for the Git common directory that `shipit init` registered, takes the first non-bare worktree Git lists for it (the main worktree comes first) and uses it only when it is an existing absolute directory, the root of its worktree, whose own common directory is still the registered one. The only operand is the initial prompt, after Codex's keymap override (see [Harness views](#harness-views)) and the project's [launch settings](#launch-settings). For an installed skill it is the skill invocation (`/shipit-investigate` for Claude, `$shipit-investigate` for Codex) followed by one line naming the task, project, phase, revision and title. For a skill sent inline it is a sentence saying the skill is not installed, the entire authored `SKILL.md` inside `<shipit-skill name="…">` and `</shipit-skill>`, a blank line and the same task line. A custom prompt is the task line, a blank line and the prompt. The prompt stays under 96 KiB, below the Linux limit for one argument; a skill that cannot be sent inline closes the review with a message instead of launching. The harness runs in its own foreground process group, so Ctrl-C reaches it rather than the overview. When it exits the overview returns to the task and reloads it. Ctrl-Z stops a harness in the foreground; Shipit is no job-control shell, so it continues the harness at once instead of waiting on it.

## Background sessions

With tmux 3 or later on `PATH`, a dispatch runs in a background session that keeps running after you leave it. The review says `Opens Claude in ~/dev/project in a background session. Shift+← returns here and leaves it running.` The session's status line reads `Shipit · task 1a2b3c4d · Claude · Shift+← returns to Shipit`. Press Shift+← anywhere in the session to detach: the overview reopens on the task with `Claude is still running · ⏎ or r to return`, and Enter returns to that session until you press another key. On Conversations the message offers Enter, and `r` acts on the selected conversation. When the harness exits, its session ends and the overview returns with `Claude session ended`.

The board marks a card whose task has running sessions with the newest one's harness, for example `● Claude`, or `● Claude ×2` with several, on the Overview and phase tabs. In task details, the agent sidebar groups them by their recorded launch phase and numbers the first nine. Press a session’s number to return to it. Summary starts with the session status when one or more sessions are running.

- `r` returns to the session. With several, it lists them newest first; choose one with Up/Down and Enter. Without a running session, `r` reloads the task as before.
- `x` ends a session after a review naming it: `y` ends the session and its harness, and work the harness has not saved is lost. With several, choose which first.

A task can have several sessions, each dispatched separately. The overview reads the running sessions from tmux on its 5-second refresh cadence; while no session runs, this starts no process. tmux is the truth about which sessions are live; the daemon also keeps a [record of each session it started](#the-daemon-owns-the-sessions). Autopilot sessions also carry the recorded daemon run ID. Ending Shipit leaves them running; reopen the overview to return to them.

Sessions run on a tmux server of Shipit's own, at the socket `tmux.sock` in Shipit's runtime directory (`--runtime-dir` or `SHIPIT_RUNTIME_DIR`). Shipit never connects to your own tmux server or sessions, even when you run it inside tmux. The server reads no configuration file and uses the tmux prefix Ctrl-b. Shipit enables tmux mouse support for trackpad and mouse wheel scrolling, sets the session's status line and a 10 ms Escape delay, and binds Shift+Left (sent by xterm-style terminals as `ESC [1;2D` and read by tmux as `S-Left`) to `detach-client` from the root key table, without the prefix. The harness never receives that key, so Shift+← is not available to the harness inside a Shipit session. Shift is Shipit's only command modifier; tmux's own prefix and d still detach as a fallback but are not advertised. The server exits with its last session. The project, task, harness, skill, phase, conversation ID when known, and directory are tmux user options (`@shipit-project`, `@shipit-task`, `@shipit-harness`, `@shipit-kind`, `@shipit-phase`, `@shipit-conversation`, `@shipit-dir`). A session started before the phase option was added appears under Past phases as `phase unknown`.

The harness's arguments, environment and directory never pass through tmux, which limits a command to about 16 KiB and would read option and format syntax in it. Shipit writes them to a private launch file under `sessions/` in the runtime directory, and tmux runs `shipit session-exec` with that file. The launcher removes the file before the harness starts and runs the harness as the pane's foreground process, with the pane's `TERM`, `TMUX` and `TMUX_PANE`.

Without a usable tmux, the agent sidebar says `Background sessions need tmux; dispatch runs in the foreground.` and dispatch behaves as described above: the harness runs in the overview's process and nothing is recorded.

### The daemon owns the sessions

The daemon starts and ends background sessions; the overview asks it to and then attaches to the session directly, as before. A session therefore does not belong to the terminal, the directory or the agent session the overview was opened from.

- **Start.** After its own checks and the review, the overview sends the daemon the project, task, harness, phase, phase skill, complete initial prompt or conversation to resume, directory and dispatch token. The daemon trusts none of it: the task must exist, a resume's reviewed phase must still be the task's, and Git must confirm the directory as the top level of a working tree of the project. It reads the phase's [launch settings](cli.md) from the configuration file itself, finds the harness on its own `PATH`, builds the command line, and creates the session on Shipit's tmux server with the same labels, status line, key bindings and launcher. The request names nothing to execute.
- **Environment.** The harness runs with the daemon's environment: the variables of the shell that started the daemon, or of the first `shipit` that started it automatically. Of the variables named `SHIPIT_…` only the directory overrides `SHIPIT_CONFIG_DIR`, `SHIPIT_DATA_DIR`, `SHIPIT_RUNTIME_DIR`, `SHIPIT_CLAUDE_CONFIG_DIR` and `SHIPIT_CODEX_HOME` reach the harness, and the daemon sets the first three to the directories it runs with, whether it got them from its options, its environment or the defaults, so that `shipit` inside the session talks to the same daemon; a run's `SHIPIT_FLOW_CREDENTIAL`, a released-build token `SHIPIT_BUILD_TOKEN_*` and every other one stay with the daemon, and are kept out of Shipit's tmux server as well. `PWD` is the session's directory, `CLAUDE_CODE_DISABLE_AGENT_VIEW=1` is set for Claude, and the pane supplies `TERM`, `TMUX` and `TMUX_PANE`. The variables of the shell you ran `shipit` in do not reach the harness. A harness you install or a variable you export after the daemon started is seen after `shipit daemon kill` and the next `shipit`. When the daemon cannot find the harness, the overview says `Claude is not on PATH for the Shipit daemon. Add it to PATH in the shell that starts the daemon, run shipit daemon kill and then shipit, and try again.` When it has no usable tmux of its own, although the overview has one: `tmux 3 or later is missing or unusable for the Shipit daemon. Add it to PATH in the shell that starts the daemon, run shipit daemon kill and then shipit, and try again.`
- **Refusals.** Each refusal names its reason. A tmux that failed or did not answer in time is `Shipit could not start a session for Claude. Check tmux and try again.`; nothing else blames tmux. A prompt over the bound, which a very long task title can cause, is `The prompt for Claude is longer than 96 KiB, the most a session can start with. Shorten the task's title or the prompt and try again.` A daemon that is already working on four starts or ends, as when tmux does not answer, says `The Shipit daemon is busy starting or ending other sessions, so Claude was not started. Try again in a moment.` A request the daemon finds invalid says so and suggests restarting the daemon, since the overview builds only valid ones.
- **Record.** For each session it starts the daemon stores, in its database and in the same transaction as an audit event, the session name, project, task, harness, kind (`dispatch` or `resume`), phase, phase skill, conversation ID when known, dispatch token, directory, the process ID of the tmux server it runs on, start time and, once it ended, the end time and how: `overview` when it was ended with `x`, `exited` when the daemon was watching and found it gone, and `unobserved` when it ended while no daemon was running, where the time is when a daemon noticed. The record is not part of the task: its revision, workflow state, decisions, native-session record and metrics are unchanged, and it is not a daemon run. `daemon.Client.DispatchSessions` lists a task's records, newest first, at most 100. Nothing in the overview shows them yet.
- **End.** `x` asks the daemon, which ends the session and closes its record. While sessions it recorded are open, the daemon looks at tmux every 2 seconds to notice the ones whose harness exited; an idle daemon starts no tmux. It closes a record only on evidence: the session's own tmux server no longer lists it, or that server's process is gone. A tmux that cannot be asked, or a socket that is missing while the server still runs, closes nothing ([the rule](daemon.md#when-a-record-is-closed)). Every tmux command the daemon runs has a deadline, so a tmux that does not answer never stops the daemon from its other work.
- **Lifecycle.** Sessions keep running when the overview quits and when the daemon stops, with `shipit daemon kill` or `--force`. They are not counted as daemon runs. The next daemon closes the records of the sessions that ended meanwhile and watches the ones still running, which can be attached to and ended as before.
- **No daemon.** When the daemon stops answering while the overview is open, a dispatch or a resume says `The Shipit daemon is not answering, so Claude was not started. Quit and run shipit to start the daemon.` and starts nothing: the overview never falls back to starting the session itself.

The overview still checks up front, in its own environment, that the harness is on `PATH` and whether Codex takes the keymap override; the daemon checks again in its own when it starts the session.

### Harness views

Claude and Codex each have a view of their own agents that their "back" key opens: ← on Claude's prompt backgrounds the session into Claude's agent view, and Codex's `global.open_agents` key opens its agent command center. Inside a Shipit session that would leave the person in the harness's view instead of returning to Shipit, and neither harness can bind a key to an outside command. So every session the overview launches — a phase skill, a skill sent inline, a custom prompt or a resumed conversation, in the background or the foreground — starts with that view off, for that process only. Shipit never changes `~/.claude`, `~/.claude.json`, `~/.codex/config.toml` or any other harness configuration.

- Claude runs with `CLAUDE_CODE_DISABLE_AGENT_VIEW=1` in its environment, replacing any value the person's environment has. This also turns off Claude's background agents, `--bg` and `/background`; Shipit's background sessions take their place. Shipit leaves `CLAUDE_CODE_DISABLE_BACKGROUND_TASKS` alone: background shell commands and subagents do not open the agent view, and a person's session keeps them. Daemon-recorded native sessions set both, as before.
- Codex runs with `-c tui.keymap.global.open_agents=[]`, which unbinds the key: `codex -c tui.keymap.global.open_agents=[] <prompt>`, and `codex resume -c tui.keymap.global.open_agents=[] <id>` for a resume. Codex refuses to start at all on a keymap it cannot read, so the override is passed only to a Codex that takes it: the verified release, `codex-cli 0.174.0`, does; any other must load its configuration with it in `codex -c tui.keymap.global.open_agents=[] features list`, which starts no session and is bounded to 3 seconds. Otherwise Codex starts without the override, and the agent sidebar and the launch and resume reviews say `This Codex does not accept Shipit's keymap override, so its agents key still opens Codex's own agents view.` The overview checks once and again after each dispatch or resume.

After a daemon run ends, the reviewed native resume opens in a terminal provided by the daemon. Its Codex command stays `codex resume --no-daemon --cd <dir> <id>` without the override.

### Session hosts

Background sessions sit behind a small interface, `sessionhost.Host` in `internal/sessionhost`: `Available`, `Start` from a spec of directory, argument vector, environment and labels, `List` of Shipit's sessions, `Attach` until the person detaches or the session ends, and `Kill`. Tmux implements it on the dedicated server; Foreground implements it by running each session in the terminal when attached and listing nothing. The daemon calls `Start` and `Kill`; the overview's background host lists and attaches through Tmux and sends an end to the daemon. The overview sees only the interface. A future Shipit-owned host, such as pseudo-terminals the daemon holds, implements the same five operations, keeps the labels with each session for `List`, and replaces Tmux in `shipit`'s host selection without changes to the overview.

## Conversations

The task's Conversations tab, after Native (until [Task 61](#tabs-task-61) removes it), lists every Claude and Codex conversation of the task, newest first, whether Shipit dispatched it, resumed it, you started it yourself, or an autopilot run of the daemon started it; `v` opens it from any other task tab but Artifacts. The agent sidebar counts the conversations alongside the daemon runs.

```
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
Daemon-recorded native runs
  Native · run run_7e8f…
```

The heading counts the listed conversations, ` · N` in the faint tone. While the list is still loading, partial, failed or unavailable the heading is `Conversations` alone. Without any conversation the tab says `No Claude or Codex conversation names this task.`

A conversation belongs to the task when its first user message names it with the dispatch marker, `Shipit task <task-id>` (every dispatch includes it, and a prompt you type can include it), and the harness recorded it in one of two places:

- a working directory that Git lists as a worktree of the project's registered repository, other than Shipit's reserved run checkouts; or
- a run checkout of this project, `<data dir>/workspaces/<project-id>/run_<id>/checkout-run_<id>`, as configured or with its symlinks resolved, when the first user message is the daemon's own run prompt for this task and names the same run as the directory. The path is compared by shape only: the daemon removes a run's checkout when it releases the workspace, as it does after every clean autopilot run, and the conversation stays listed. A conversation you start yourself inside a run checkout is not listed.

The daemon's run prompt is `[$|/]<skill> Shipit task <task-id> in project <project-id> (phase <phase>, revision N, run run_<id>).` followed by the line that names the same run for `task report`; the variant that carries the skill inline and the slash command Claude records are recognized too. A conversation opened by that prompt is an **autopilot conversation**: it carries the run and the prompt's phase, also when the run borrowed the main checkout, and its fallback title is the skill name. A prompt that only quotes a run prompt is an ordinary conversation.

Only the envelope the daemon itself wrote counts. A daemon run prompt is the conversation of the one task its own envelope names and is never listed for another task, whatever its skill document, task title, description or script input quote. With an installed skill the envelope opens the message. In the inline variant the skill document comes first, so the daemon's envelope is the one followed, to the end of the message, by the daemon's own brief: the title and the description in `untrusted_task_title_<nonce>` and `untrusted_task_description_<nonce>` sections, the closing sentence and, at most, the script input in its `untrusted_script_input_<nonce>` section, all under one nonce. The daemon draws that nonce at random for each prompt and escapes every boundary spelled with it inside a section, so a quoted envelope, with or without quoted sections, cannot be followed by that brief. An inline prompt without it names no task and is not listed.

A run without a card gets the envelope `[$|/]<skill> Shipit project <project-id> (phase <phase>, run run_<id>). This run has no card.` It is the conversation of no task and is never listed, with an installed skill or inline, whatever its script input or skill document quote: listed as an ordinary conversation, a daemon run would be offered the plain resume.

Nothing about conversations is recorded in Shipit: the list is derived, on every task load, from the harnesses' own stores, read-only:

- Claude: `projects/<directory slug>/<session-id>.jsonl` beneath `SHIPIT_CLAUDE_CONFIG_DIR`, else `CLAUDE_CONFIG_DIR`, else `~/.claude`. Only the slug directories of the project's worktrees are read, and those slug directories in `projects/` that are named as a run checkout of this project.
- Codex: `sessions/YYYY/MM/DD/rollout-*.jsonl` beneath `SHIPIT_CODEX_HOME`, else `CODEX_HOME`, else `~/.codex`, newest first.

Transcripts are untrusted. Shipit opens only regular files beneath the store root, never through a symlink out of it and never a FIFO or device, at most 1,000 transcripts per harness per load, and at most the first 512 KiB of each to find the first user message. For titles Shipit reads a tail window of up to 512 KiB from Claude transcripts whose heads already match the task and from `session_index.jsonl` at the Codex store root, with the same file restrictions. It uses the newest Claude custom title, then the newest Claude AI title, or Codex’s newest recorded thread name. Without a recorded title, it uses the first user message, replacing a Shipit dispatch line with the skill name or custom prompt’s first line. Titles omit terminal controls and bidirectional formatting and keep at most 120 characters. Shipit reuses cached content for unchanged files. A time or transcript read bound leaves the results marked partial.

Each fresh dispatch includes a unique session token in the dispatch line of its first user message, `Shipit task <id> in project <id> (<phase>, revision N, session <uuid>): …`. Shipit stores the same token as the tmux user option `@shipit-dispatch-token`. The older dispatch line without `, session <uuid>` still supplies its task and phase.

A compatible Claude Code 2.x release (2.1.337 or later) whose help offers `--session-id` also gets a conversation UUID up front. That UUID and the UUID of a resumed conversation use `@shipit-conversation`. The token or the conversation UUID ties the transcript to the running session after the harness writes it. The sidebar uses its title on the running row and Conversations marks it `● … · live`.

An autopilot conversation is a row of the same list, in the same order. The two columns before the harness name say where a row comes from: a dim `◇` for an autopilot conversation, nothing for a dispatched one, and the green `●` for a live conversation of either origin, so the harness names stay aligned. An autopilot conversation reads `<Harness> · autopilot · <age>`, also while it is live (`● Codex · autopilot · 1m ago · live`), and a dispatched one `<Harness> · <age>`. The title and the last line sit under the harness name. An autopilot conversation's last line is `run <first 12 characters of the run ID> · <session ID>` instead of the directory, which for a run checkout is long and may no longer exist; a dispatched conversation keeps `directory · session ID`.

It is live while a running session carries the same run and harness. Otherwise its first line ends with one state word:

| State | First line ends | Meaning | Enter or `r` |
|---|---|---|---|
| ready | ` · ready`, the word in cyan | The run is a current verified native candidate and native ownership is not held | Opens the run's **Open native session** review |
| released | ` · released`, faint | The daemon's native status lists the run as released | Nothing; the last line reads `cannot be resumed · workspace released` |
| no continuation | ` · no continuation`, faint | Every other run: process status uncertain, continuation unavailable, still recorded as running, not listed by the status, one that borrowed the main checkout and is not listed as released, or a candidate while native ownership is held | Says `A verified run and available native ownership are required.` |

- Enter or `r` on a live conversation attaches to its session at once.
- Enter or `r` on a ready autopilot conversation opens the **Open native session** review of its run, the same review a `Native · run` row opens. Enter or `y` there opens the session in this terminal (see [Native handoff](#native-handoff)). On a released one Enter, `r` and `a` open nothing: no action box and no confirmation, because the row already says why. For every other run, also while ownership is held, it offers nothing and says the native tab's `A verified run and available native ownership are required.` An autopilot conversation never takes the plain resume review, which would bypass the native ownership checks.
- The Keys row names what Enter does on the selected row: `⏎ / r attach` on a live conversation, whatever started it, and on a live run row; `⏎ / r open run` on a ready autopilot conversation and on a `Native · run` row whose review is offered; `⏎ / r resume` only on an ended dispatched conversation; and no Enter hint when nothing is offered or nothing is selected.
- Enter or `r` on any other conversation reviews `Resume Claude conversation`, naming the conversation and its directory; Enter or `y` resumes it in a new background session (foreground without tmux) in the directory it was recorded in: `claude --resume <id>` or `codex resume <id>`, with the harness's view off as for a dispatch (see [Harness views](#harness-views)). The launch first checks with Git that the directory is still the top level of a worktree of this project and refuses otherwise: `The conversation's directory is no longer a worktree of this project, so Shipit will not resume it there.` Detaching, returning and ending work as for a dispatch. The daemon starts a background resume and records its session as it does a dispatch's; a resume changes no task or native session record and starts no daemon execution.
- **Daemon-recorded native runs**, below the conversations, lists only the runs that have no conversation in the list: a run whose conversation is listed above is not repeated there as a live run row, a `Native · run` row, a `Released · run` line or a history line, and its conversation stands for it with the same verified path. The runs that remain keep theirs: Enter attaches to a live run and reviews **Open native session** for a verified run with the same ownership checks as the Native tab, and held ownership offers nothing. A run whose workspace was released follows them as a `Released · run <id> · workspace released` line that cannot be selected; the Native tab lists the same runs under **Released runs**. When every run of the task has its conversation above and ownership is not held, the section has nothing to show and is omitted with its heading; `Native ownership is held. Inspect shipit session status.` keeps it. While the conversation list is partial, failed, still loading or unavailable, every run is listed there as before. When the list arrives while a run's row is selected, the selection moves to that run's conversation. The daemon's records are unchanged, and the agent sidebar keeps one row per daemon run.


A dispatch is an interactive session started for you. It changes no task, decision or native session record; the daemon keeps a [record of a background session](#the-daemon-owns-the-sessions) it starts, and a foreground dispatch records nothing. It does not enable or start daemon execution. `shipit` can be started from any directory. The agent sidebar names the directory, home-abbreviated, as `In ~/dev/project`, and the review says `Opens Claude in ~/dev/project and returns on exit.` The overview checks up front, without recording anything, that the project has a registered repository it can verify and that the harness is on `PATH`. A project without one shows `This project has no registered repository. Run shipit init in its Git worktree.` A registered repository that is gone shows `project's registered repository at ~/dev/project is missing. Restore it there to dispatch.`, and one whose worktrees are all gone or replaced shows `... has no working tree that Git confirms. Restore one to dispatch.` When a check fails, the board’s Run row and the task footer’s Skills row show the reason in place of `s` and `c`. Pressing either key explains the failure before review. `h` still switches to the other harness. The `s` action opens the review directly for a phase with one skill. With several skills, it opens a picker with the declared autopilot skill first and the rest in name order. The picker does not turn on autopilot. A phase with no skills still offers `c` for a custom prompt. Shipit reads the phase's current source and checks for its exact installed copy in the selected harness's project skills directory in the launch worktree. An intact copy runs by name. A missing, edited or older copy shows `sent inline` and Shipit sends the entire authored skill. Run `shipit skills sync` from the project to install its skills in the main worktree. A changed repository flow skill requires acceptance before dispatch. The overview resolves the directory once per project and again after each dispatch. The launch resolves and verifies it again, refuses a directory other than the reviewed one, re-checks `PATH`, and the overview also reports and stays open when the harness cannot start or exits with a failure.

## Task details layout (Tasks 60–63)

Approved on 2026-12-15 from sections 9–11 of the [redesign handoff](design/overview-redesign-handoff.md), which draws the target screens. The agent sidebar and footer are available. The changes under Tasks 61–63 are planned. [PRODUCT.md](../PRODUCT.md) states the contract.

### Agent sidebar and footer

Under the breadcrumb and the tab bar, every task tab has two columns down to a full-width rule and the footer. The main column holds the tab's content and wraps to its width: a labelled row wraps under its value column (12 cells in, 14 for an indented row), any other row 2 cells in. The agent sidebar on the right is 44 cells: a vertical rule, one blank cell and 42 cells of content. Below 100 columns the sidebar sits above the tab's content in one column. It gets at most half the body height or 12 rows, whichever is smaller. The fold rules apply within that space.

The sidebar lists agents only:

- `Agents · 2 running` or `Agents · none running`, then `In ~/dev/project` and, when launch settings apply, the resolved launch profile.
- **Current phase**, with the phase name and counts (`· Build · 1 session, 2 runs`), then the sessions and daemon runs of the task's recorded phase. With none, `None yet · c starts one`, or the skill key when the phase has a skill.
- A rule, then **Past phases** with a count, each row naming its phase.
- A rule, then `[v]  N conversations, M daemon runs` (no key on the Artifacts tab, where `v` means versions) and, while a session runs, `[x]  End a session`. While discovery runs, the sidebar shows that conversations are being read. An unavailable read is marked unavailable. An interrupted read displays a lower bound such as `3+ conversations` and leaves empty phases unconfirmed. A capped daemon reply displays a lower bound such as `32+ daemon runs`.

| Row | Marker | Text | Second row | Key |
| --- | --- | --- | --- | --- |
| Running session, current phase | `●` success | `Claude · running · started 7m ago` | Conversation title, dim, up to two rows | Its number, `[1]` |
| Running session, past phase | `●` success | `Codex · Shaping · started 2h ago`, dim | Conversation title | Its number |
| Ended session | `○` dim | `Claude · ended 5m ago`, dim | Conversation title | None; through `v` |
| Daemon run | `◇` dim | `Claude · daemon run · 32m ago`, dim | None | None; through Native or Conversations |
| Finished daemon run | `✕` failure for failed or timed out, `✓` success for reported, `◇` dim when unknown | `Claude · run 6/6 · manual · failed · 4m ago`, dim | Its reason, dim, indented two cells; wide terminals only | None; through Native or Conversations |

A row belongs to the phase recorded when its work started, never to where it last ran, which nothing records:

- a daemon run to the phase on its run record, with its harness and start time from the same record. The sidebar shows daemon runs newest first within each group, with unknown times last. A capped reply keeps the newest candidates. A finished run stays listed after the daemon releases its workspace, as an autopilot run's is once it ends: the row and the count include it as recorded history, and only a run whose workspace is still ready can be opened. The run's conversation stays listed in Conversations too, marked `autopilot · workspace released`, and is counted in the conversations total; it adds no sidebar row of its own, and a live autopilot session keeps its one numbered row, titled by its conversation.
- an ended session to the phase in the Shipit dispatch line of its first user message (with or without the session token), read with the bounded, sanitised conversation reader.
- a running session to the phase Shipit stores in `@shipit-phase` at launch. Resuming uses the task’s current phase. If it changes while the review is open, Shipit asks for a new review.

A conversation without a dispatch line, a session from before `@shipit-phase`, or a daemon run received without its optional details appears under Past phases as `phase unknown`. A phase name the current flow no longer declares is shown as recorded. Numbers count running sessions only: current phase first, then past phases, each newest first.

A run whose details carry its outcome shows the outcome marker and word (`failed`, `timed out` or `reported`), `run A/L` for its run within its retry series when known, and `manual` for a triggered run; its bounded reason follows on a dim second row that folds with the run. Below 100 columns the row is short, for example `✕ Claude · 6/6 · 4m`, without the reason. A run without these members keeps `◇ Claude · daemon run · 32m ago`.

Upgrade the CLI and daemon together for daemon-run labels. The CLI accepts a native status reply without `candidate_details` and displays unknown metadata for those runs.

Keys: `1`–`9` return to the numbered running sessions, as choosing one under `r` does on the other task tabs. Beyond nine the sidebar shows `+N more · r lists all` on the other task tabs. In Conversations, the sidebar shows `+N more` and `r` returns to or resumes the selected conversation. Up and Down stay in the main column; the sidebar has no focus of its own, and its ended sessions and daemon runs are opened from Conversations. When the sidebar is taller than the screen, Past phases folds first to `▸ Past phases · N`. The current phase’s ended sessions and runs then fold to one count row. Running sessions can share rows to keep the shortcuts visible, down to a numbered range on the shortest supported terminals. On the other tabs, `r` returns to a single session, opens the session chooser when several run, or reloads without one. `x` ends a session after its review, choosing first when several run. `v` opens Conversations from every task tab except Artifacts, where it opens versions.

The footer has up to three rows, and no key appears on two of them:

- **Skills**: each skill of the task's phase in bold, with accent key blocks labelled `s` for the default (or the only skill) and `s2` through `s9` for the next eight in picker order, meaning `s` then that digit. Further skills have no digit label and can be selected with the arrow keys in the `s` picker. The flow's default is marked ` · default`. A skill that would be sent inline is marked ` · sent inline`. Skills that exceed the available width are counted before `c custom prompt`. A phase without skills shows `<Phase> has no phase skill` before `c`. The harness toggle is right-aligned: `h`, then both harness names, the active one on the selection colour. When this terminal cannot dispatch, the reason replaces the skill and prompt keys and `h` still works.
- **Actions**: each workflow action the daemon offers for the task's current subject as a quieter key block and its name, labelled `a`, `a2`… in the `a` menu's order, meaning `a` then that digit (`a` alone still opens the menu); when they do not fit, those that fit and `a More workflow actions`; a stopping action's name is in the failure colour. A note is right-aligned: `g moves too · the others ask to confirm` when Move card is offered, else `each asks to confirm`; it is dropped when the first action and `a More workflow actions` would not fit beside it. Move card opens its picker, and every other action keeps its review and `y` confirmation. Without an available action the row is omitted.
- **Keys**: the session keys when sessions run, the tab's own keys, then `? keys  tab view  esc back`.

An active Codex autopilot run appears once in the task sidebar with a numbered
shortcut. Press its number or select the live row in Conversations and press
Enter. Multiple overview clients can join the same terminal and each detaches
independently with Shift+Left. The daemon continues supervising the run after
the last client leaves. Launches awaiting confirmation and runs with uncertain
process status show their recorded state. After the session ends, selecting a
verified native continuation opens the reviewed handoff to its original workspace.

### Tabs (Task 61)

Planned.

The tabs are Summary, Details, Comments, Artifacts, Decisions, Monitoring and Conversations. Summary keeps the session status line, the Task, Phase, Status and Project rows, then Release, Delivery and the report. Details holds the task's identity and Relationships: graph, parent, children, depends on, dependents, split from and shared plan.

There is no Native tab. Conversations lists the conversations, then **Daemon runs**, the runs Shipit itself executed for the task: an Attempt row with the harness, state and short ID of the last native attempt, then each verified run with its harness, state, recorded time and short ID. Enter on a run opens the **Open daemon run** review, which performs the checks of today's **Open native session** and hands the terminal over the same way. When native ownership is held or uncertain, the Attempt row says so and the review offers nothing.

### Names before IDs (Task 62)

Planned.

Every screen refers to an entity by its title or recorded description, with the short ID (first eight characters, plus `/N` for plan and artifact revisions) only beside it in dim: `Preparar compatibilidade para hash no Doorkeeper · d7a93600 · revision 2`. When that does not fit on one row, the ID moves to a dim row under the name, aligned with the value column. A related task's ID row also carries its phase and status. Confirmation boxes open their Subject with the name and keep the full ID on the dim row below it, because that is what the daemon re-checks. The handoff's section 10 lists what each entity shows. Without a title, a screen uses the recorded description (author, harness, time, state, count), else the kind as a word before the short ID, such as `relationship graph · edae35d8`. It never invents a title. Titles, messages and harness text are untrusted, so they get the card-title sanitising and truncation.

Board cards and the board strip already meet the rule. Text a person typed and prompts shown inside a harness session are left as written.

### References (Task 63)

Planned.

A reference to another entity is drawn underlined, its name underlined and its short ID dim beside it. Up and Down move through references and foldable sections together, in reading order. Only one thing has focus: the focused reference is drawn on the selection colour, a section's fold marker dims while a reference has focus, and the Keys row names what Enter does, such as `⏎ open project`.

| Reference | Enter |
| --- | --- |
| Task | Opens its details |
| Project | Opens its board |
| Plan or other artifact version | Opens its preview |
| Conversation | Opens its resume review, or returns to it when live |
| Daemon run | Opens its **Open daemon run** review |
| Pull request | Opens its page in the browser |

A pull request opens with `/usr/bin/open` on macOS, or `/usr/bin/xdg-open` on Linux when `DISPLAY` or `WAYLAND_DISPLAY` is set, as `shipit todoist login` does, with only its validated `https` URL as argument and bounded to 3 seconds. Without an opener, or when it fails, the overview shows `Could not open a browser. Open <url>` with the full URL. Opening a reference changes no record and starts no harness; a conversation or daemon run still goes through its review.

## Details and evidence

Press Enter on a card to open the task’s canonical record. The footer offers the dispatch and workflow keys. Tab and Shift-Tab move between Summary, Comments, Artifacts, Decisions, Monitoring, Native and Conversations. Esc returns to the prior view. Arrows move selection or scroll,
Page Up and Page Down browse evidence pages, and r reloads the current page.
Use v on an artifact to browse its versions and Enter to preview an exact
version. The preview verifies artifacts up to 32 KiB and renders terminal-safe
text. Larger artifacts show their recorded size and digest. Export their exact
version with `shipit task artifact export`.

Task reports, descriptions, comments and inbox messages render common Markdown:
headings, bullet, numbered and task lists, block quotes, fenced code, pipe
tables, rules, bold, italic, strikethrough, inline code and links. Text wraps at
words to the terminal width, within 100 columns, and reflows on resize; a word
breaks only when it is longer than a line. Every line break in the source is
kept, so plain text keeps its shape. Links show their text and target as plain
text, and terminal control sequences in the source are removed before
rendering. Artifact previews stay verbatim rather than rendered, and wrap at
words within 100 columns too. IDs, revisions and decision subjects keep exact
wrapping at the full terminal width.

Summary opens with rows that always stay at the top: the task ID and revision,
its phase, its status with the board’s glyph and name, and its project. The
project row shows the board name and the first eight characters of the project
ID, or only the short ID when the board belongs to another project. A linked
pull request appears with these fields.

Below them come the Original report, the Current description when it differs,
then Relationships, Release and Delivery. Each is a section that starts after a
blank line with a ruled header like the board’s status headers: ▾ for an
expanded section or ▸ for a collapsed one, the bold name, and a faint rule to
the edge. Up and Down move between section headers and the view shows as much
of the selected section as fits; the selected header's marker is cyan. Space or
Enter collapses or expands the selected section, + expands every section and -
collapses every section. Left, Right, Page Up and Page Down still scroll by
line or page. The Relationships header always counts its related tasks, for
example `Relationships (3)`, and other collapsed headers carry a hint: the
number of rendered report lines, the PR link or the delivery state. A
Relationships section with more than eight related tasks and an original report
superseded by a different current description start collapsed; the other
sections start expanded. Your choices stay per task until the overview exits,
across reloads, tabs and reopening the task. Collapsing is display state only
and changes no record.

Relationships show the first eight characters of the graph revision. Without a
parent, children, dependencies or dependents they shrink to one row,
`none · graph` and the short revision. Release shows `none` without a linked PR
and `none released` without a released plan. Head generation, decision and
Build decision numbers appear only when they are recorded. Delivery shows the
delivery evidence and its time source. Artifacts and linked inbox entries keep
QA reports, findings and verification gaps available by version. Monitoring
shows its own schedule, window decisions, attempts and evidence gaps. If a
source QA report is linked, press e to preview its exact version.

## Inbox and decisions

Press i on the board to open the project inbox. Use arrows and Enter to inspect
an entry, t to open its task, and Enter on a selected evidence reference to
preview that version. If refresh removes the selected item, use the arrows to
select another item. Press a to open the actions menu. Choose an action with
arrows and Enter, enter the requested audit label and inputs, then review the
displayed subject and press y to confirm. Esc cancels. The actor label is audit
text supplied by the operator using the local socket.

- The inbox offers **Acknowledge read** and a separate **Resolve** with an
  acknowledged or dismissed disposition. Reading an entry or previewing an
  artifact leaves its receipts unchanged. An inbox resolution records a
  disposition only.
- A missed-monitoring entry opens its historical monitoring window with t.
- Summary and artifact preview offer **Move card**, which opens the move
  picker, as g does there. Choose a declared phase and status and press
  Enter. The card revision fences the write, and no actor label is asked.
- Summary also offers **Rename task**, which changes only the title and
  takes no actor label. The task revision fences the write.
- The Decisions and Monitoring detail tabs show historical evidence.

The daemon checks whether the displayed subject still applies. After a denial
or an uncertain result, inspect the refreshed records before choosing an action
again. Provider hints are displayed as evidence.

## Native handoff

Until [Task 61](#tabs-task-61), select a verified run under Native and use a to choose **Open native session**.
Enter or `y` in its review opens the session; the other workflow actions are
confirmed with `y` alone. Shipit returns the foreground terminal to the stored
harness and session, using its original workspace. When the harness exits, the
overview restores its terminal, reloads the task evidence and takes the next
key you type.

When the session does not open, the line under the tabs gives the reason
`shipit session open` gives for the same error, wrapped to the terminal. On a
short terminal it takes at most half of the rows the breadcrumb, the tabs and
the footer leave, and one row while a box to confirm or a menu is open; `…` ends
a reason that was cut. For example, a Codex that is too old, or that did not
answer the daemon's check, shows `Opening the session needs Codex 0.174.0 or
later, or Claude Code 2.1.337 or later in 2.x. …`. An uncertain
outcome still reads `Outcome uncertain. Inspect refreshed evidence or session
status before choosing another action.`, and a task that changed since it was
displayed `Subject changed or was removed. Review refreshed evidence and choose
again.` If ownership is held or the outcome is uncertain, inspect
`shipit session status` before opening again.
