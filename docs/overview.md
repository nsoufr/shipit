# Overview

Run `shipit` with no command in a foreground terminal. Shipit opens the registered project for the current Git worktree. Outside a registered worktree it shows the local project picker. Press `p` to switch projects at any time.

| Key | Action |
| --- | --- |
| Tab / Shift-Tab | Move through Overview, Backlog, Shaping, Build, QA, Ship and TAD |
| Up / Down | Move through every card and collapsed status on the page, or through projects in the picker |
| Left / Right | Jump to the previous or next status |
| Space | Collapse or expand the selected status |
| Enter | Open the selected project or task details, or expand a collapsed status |
| s | Run the selected task's phase skill in the harness |
| c | Send a custom prompt for the selected task to the harness |
| h | Switch the harness of the selected task's phase between Claude and Codex |
| Ctrl-F | Search the cards of the current tab |
| i | Open the project inbox |
| m | Expand or collapse the metrics, with the quota, throughput and token tables |
| Page Up / Page Down | Browse the previous or next range of records |
| Esc | Clear an active search, otherwise choose another project |
| p | Choose another project |
| r | Refresh immediately |
| ? | Show or hide the keys for the current view |
| q / Ctrl-C | Exit |

The header names the project and shows the page and connection state on the right: `p1 ›` when later pages exist, `‹ p2 ›` in the middle and `‹ p3` on the last page, followed by `● live · as of` the snapshot time in UTC. When the daemon disconnects the header shows `✕ daemon disconnected · stale since` the last snapshot time and the stale board stays visible. Each phase tab shows how many cards that phase displays across every page of the project, and the Overview tab shows the total of every phase. The daemon counts them in the same read as the page, up to 2,000 tasks. Larger projects, older daemons and incomplete count reads show tabs without numbers rather than estimates. Each tab label is the name in bold and its count in dim text. From 30 terminal rows the tabs are outlined on three rows: the Overview tab is set apart by three cells, the phases are joined by a dim `›` as a pipeline, and the selected tab is outlined in the active colour under a purple top edge and open at the bottom, while the others are closed by a baseline across the full width. Shorter terminals get one row of tabs, the selected one in reverse video. Either way a narrow terminal scrolls the tabs so the selected tab stays visible. The snapshot reply carries the counts in an optional `phase_counts` member. Current clients accept replies without it. Older clients reject unknown reply members, so upgrade the CLI and daemon together.

The board is one full-width list under the phase tabs. Each status with cards on the current page has a header with its glyph, name and count on that page: ◆ Waiting for user, ✕ Failed, ■ Blocked, ◐ Running, ○ Queued and ✓ Complete, in that order, so the statuses that need someone to act come first. Statuses without cards on the page are not drawn. The order is for display only and does not change task status. The board opens with the first card in this order selected. The selected card sits on the selection band across the row, with an accent `▌` in its first cell, and its status header name is in the accent colour. Titles are regular weight. Each card shows its title and the first eight characters of its task ID, and an exclamation point beside a card marks attention. The list scrolls to keep the selected card visible. Space collapses the status of the selected card to its header, marked ▸ after the count, and selects that header. Up, Down, Left and Right stop on a collapsed header instead of its cards, and the strip names the status and how many cards it hides. A collapsed header offers no dispatch actions. A selected collapsed header sits on the selection band. Space or Enter on the header expands it and selects its first card. Collapsed statuses stay collapsed on every tab and page until the overview exits, and on the Overview tab a collapsed status hides its cards of every phase. When a refresh moves the selected card into a collapsed status, the selection moves to that header. The strip at the bottom is a rule and three rows, each with a dim label: `Task` shows the selected card’s short task ID in bold, then its phase, status and revision, then its summary; `Run` shows its dispatch actions; `Keys` shows `⏎ open task`, `^F search`, `i inbox`, `? all keys` and `q quit`. No key appears on two rows. With no card selected the `Task` row reads `No card selected` and there is no `Run` row; on a selected collapsed header the `Task` row is replaced by the status and how many cards it hides, there is no `Run` row and `⏎` reads `expand`. Before the first snapshot arrives only the `Keys` row is shown. The strip keeps its height, so outlined tabs cost the board only their two extra rows. The board refreshes in the background and keeps the selected task by its ID when it remains on the page. Each page scans a bounded range of task IDs. A sparse page can have no cards for the current phase while later pages still contain tasks.

The project’s [flow](flows.md) supplies the names and order of the phase tabs.
For a custom flow, Overview counts and displays every card, including cards in
phases from previous layouts. The tabs follow the current phase list. The
default flow retains the separate display of delivery and monitoring.

Press `g` on a selected card to move it, or choose **Move card** under `a` in its summary. Enter a phase from the project flow, a status and an actor label. Press `y` to confirm against the displayed revision.

The board opens on the Overview tab, before the phase tabs. It shows the cards of every phase for the same range of task IDs in the same status sections, and each row names its phase before the short task ID, padded to seven cells in the phase’s colour. A delivered task with monitoring has a Ship card and a separate TAD card, and each can be selected. For the default flow, Overview reads every phase of the page at once and shows the result only when every phase read succeeds.

Press Ctrl-F to search. A search line under the tabs shows the query, how many cards on this page match out of the tab’s cards, and the tab it searches. Matching is a case-insensitive substring of a card’s title, full task ID and summary, and on the Overview tab also its phase name. A phase tab searches only that phase’s cards; the Overview tab searches every phase. The list filters as you type. While the search line has focus, letters, `?` and other shortcut keys are typed into the query; Up and Down move through the matches, Tab and Shift-Tab change tab, Backspace deletes a character and Ctrl-U empties the query. Enter keeps the filter and returns the keys to the board, where Enter opens the selected match as usual. Ctrl-F edits the current query again. Esc clears the search and shows every card; with no search active, Esc chooses another project. When the selected card stops matching, the first match is selected. Collapsed statuses stay collapsed while searching: their headers count the matching cards, and a selected header stays selected while its status has matches. A query with no matches shows `no cards match` with the query. The query stays active when you change tab and applies to the new tab’s cards. Choosing another project clears it. Searching only filters the displayed page; it does not read more records or change any task.

The board uses a fixed truecolor palette when the terminal declares it with `COLORTERM=truecolor` or `24bit`, and otherwise maps every colour to attributes and the terminal’s own ANSI-16 colours: dim text is faint, the accent is magenta, the selection band is reverse video and phase names keep the terminal’s foreground, with Backlog faint. Purple marks only selection, focus and the key to press; yellow, green and red mark only status. The background is never painted, except for the selection band and the primary key block in truecolor. With `NO_COLOR` set the board keeps bold, faint and reverse and drops every colour, and output that is not a terminal is plain text. A stale board draws the selection band, the selected tab and the tab counts faint. Task details and the other views use only attributes and ANSI-16 colours.

The Ship tab displays confirmed deliveries in Complete, including external PRs and aggregates whose workflow positions are recorded independently. A current, confirmed delivery with a matching monitoring schedule also has an independent TAD card. Its status reflects the current monitoring windows, with the next recorded window intent, latest result, and setup or outcome gaps shown for the selected card. An exclamation point marks cards with a setup or execution gap or skipped, failed or incomplete windows. Monitoring does not contribute another delivery to throughput.

Metrics cover the preceding seven days through the most recent UTC minute boundary. The collapsed row reads `7d Delivered N impl · N parent · N PR   WIP N   TAD covered/due` with dim labels and bold figures, then a gap marker, `stale` when the daemon is disconnected and `m quota, throughput, tokens`. A terminal too narrow for it drops TAD and then WIP before cutting the row. Below it, one row per harness whose account quota is at or over the warning threshold (`quota_warning_percent` in [configuration](configuration.md#quota-warning), default 80%) reads `! Codex week quota 86% · resets in 2d 5h`, most used first, with `· seen 40m ago` when the report is stale; a narrow terminal keeps the percentage and drops the reset text. No row appears when nothing is over the threshold, and a window whose use is unknown never warns. Press m for the labelled populations, deployments and the metric window, and below them the Quota, `Throughput · 30d` and `Tokens · 30d` tables. Its rows, `Ready to build → PR open` and `PR open → merged`, show implementation tasks' sample count `n` (dim), average (bold) and nearest-rank p75, p90, p95 and p99 over the trailing 30 days, each sample counted at its interval's end as described in [metrics](metrics.md#throughput-intervals). Durations use at most two units (`52m`, `1h52m`, `1d02h`); an interval without measured samples shows `n` 0 and `—` for every figure, and unknown samples are counted after the row as `+N unknown`. The figures sit on one right-aligned column grid that the Tokens table shares. The tables appear only with complete metrics; lagging, unavailable or timed-out metrics keep their single row. 
The `Quota · account` table has one row per harness (Claude, Codex) with a 20-cell bar, the percentage used and the time until reset of the 5-hour window and of the week. Quota belongs to the harness account, not the open project. The bar and percentage turn the warning colour at the threshold and empty cells use the rule colour. A window without a current harness report reads `unknown` in dim with no bar; a stale report ends its row with `seen 3h ago`. The `Tokens · 30d · 58.1M total` table shows the open project's tokens by vendor (Anthropic, OpenAI) with `in`, `out`, `cache` (cache reads), `total` and `share` of the grand total. Vendor rows have a bold total; model rows are indented and dim, and a vendor with one model has none. Counts use one decimal and a unit (`58.1M`, `940.2K`). Skipped or malformed harness input and reached read bounds are counted below the table. [Harness usage](harness-usage.md) describes the sources, deduplication and staleness rules. The overview reads usage when a project opens and at most once a minute after that; a failed read keeps the last report, and with none the open view says `Quota and tokens unavailable`.

The metrics report implementation, parent and external PR deliveries separately. Deployment counts use unique deployment identities. TAD coverage is covered windows out of eligible due windows. Lag, evidence gaps, unavailable metrics and stale data are shown explicitly. The board keeps its last successful page visible when the daemon disconnects and refreshes when it returns.

The dashboard reads the local daemon for both tracking backends. Viewing or navigating it does not change workflow, require provider access, or start a harness; only a reviewed dispatch starts one. Inbox entries are also available through `shipit inbox`. Overview is interactive and requires terminal input and output. Other Shipit commands continue to provide structured JSON.

## Running a skill or a prompt

Dispatch is the featured action. The strip's `Run` row shows the selected card's dispatch, for example `Run        s  shipit-investigate in Codex   c custom prompt   h switch to Claude`, with the phase skill's key drawn as a block in the accent colour. When this terminal cannot dispatch, the reason replaces `s` and `c`. Task details pin a framed Dispatch panel between the breadcrumb and the tabs, on every task tab and while the Summary scrolls or folds:

```
╭─ Dispatch → Codex ─────────────────────────────────────────────╮
│ [s]  Run skill  shipit-investigate                             │
│ [c]  Send a custom prompt                                      │
│ [h]  Switch to Claude                                          │
╰────────────────────────────────────────────────────────────────╯
```

Phases without a skill show only `c` and `h` with a short note. Terminals narrower than 32 columns or shorter than 18 rows show the one-line row instead. The key hints of the board and of task details lead with `s run skill` and `c prompt`. The `a` key opens Workflow actions: decisions and native continuation, never dispatch.

- `s` runs the bundled skill of the task's canonical phase: Backlog runs `shipit-investigate`, Shaping `shipit-shape`, Build `shipit-delegate` and QA `shipit-qa`. Ship and TAD cards have no phase skill. Stopped tasks, tasks completed outside Shipit and external PR reviews have no phase skill either. `shipit-delegate` and `shipit-qa` act only inside a running daemon Build or QA run, so `s` is offered there only while the task is running; otherwise the panel and `s` name why and the decision needed first, and `c` stays available. The board previews the skill from the card's displayed phase; the review uses the canonical task.
- `c` opens a prompt input. Type the prompt, press Ctrl-J for a new line and Enter to continue. Esc cancels. Prompts keep up to 4,000 bytes.
- `h` switches between Claude and Codex for that phase for the rest of the session. The default is the project's configured role harness for the phase (`investigate`, `shape`, `build` or `qa`), else Claude.

### Next step

The Dispatch panel and the board's `Run` row suggest the next step from the canonical phase, status and the decisions the daemon's own check allows (the board card carries that list). Where the phase skill can act, its `s` entry is the suggestion: `shipit-investigate` in Backlog, `shipit-shape` in Shaping. A failed, stopped or completed task adds `Next: a → …` with the decisions to choose under `a` in its details, for example `Request repair · Return to shaping · Stop · Mark done outside Shipit` for a failed Build and `Return to shaping · Mark done outside Shipit` for a stopped task. Retry QA is suggested as the `shipit task decision retry-qa` command. Suggestions are display only; every decision still goes through the review and `y` confirmation below.

### Launch settings

The project's [launch settings](configuration.md#launch-settings), set with `shipit project launch set`, choose the model, reasoning effort, permission and extra directories each harness starts with, per phase. When any apply, the Dispatch panel shows them under the directory, for the harness `h` selects and the task's canonical phase, for example `Claude · opus · effort high · plan mode · +2 dirs` or `Codex · effort high · workspace-write · approval on-request`, and the launch and resume reviews repeat the line. Every launch kind passes them as the harness's own options, before the prompt or conversation ID:

- Claude: `--add-dir=DIR` for each directory (attached with `=`, because the option takes several values and must not absorb the prompt), `--model`, `--effort` and `--permission-mode`, then `--session-id <uuid> <prompt>` or `--resume <id>`.
- Codex: after `resume` and the keymap override, `-m`, `-c model_reasoning_effort="…"`, `-s`, `-a` and `--add-dir DIR` for each directory, then the prompt or conversation ID. `codex resume` accepts all of them.

A resume uses the settings of the conversation's harness and the task's phase. The launch refuses, before starting anything, when a configured extra directory is not an existing directory: `The extra directory /path configured for Claude is missing or not a directory. Restore it, or change it with shipit project launch set or unset.` Without launch settings nothing is added and each harness uses its own defaults, except that a phase role's configured model applies to its own harness. The overview reads the configuration when it opens; reopen it after changing the settings. Daemon-recorded native sessions are unchanged.

Each request opens a review box naming the task, its revision and phase, and the harness. Press `h` there to switch the harness, then Enter or `y` to launch. Shipit leaves the overview and starts `claude` or `codex` from `PATH` in this terminal, in the task project's directory. When `shipit` was started inside a Git worktree of that project, such as a linked worktree, the harness starts at that worktree's root. Otherwise it starts in the project's registered repository, wherever `shipit` was started: the overview asks the daemon for the Git common directory that `shipit init` registered, takes the first non-bare worktree Git lists for it (the main worktree comes first) and uses it only when it is an existing absolute directory, the root of its worktree, whose own common directory is still the registered one. The only operand is the initial prompt, after Codex's keymap override (see [Harness views](#harness-views)) and the project's [launch settings](#launch-settings). For an installed skill it is the skill invocation (`/shipit-investigate` for Claude, `$shipit-investigate` for Codex) followed by one line naming the task, project, phase, revision and title. For a skill sent inline it is a sentence saying the skill is not installed, the bundled skill's description and Markdown body inside `<shipit-skill name="…">` and `</shipit-skill>`, a blank line and the same task line. A custom prompt is the task line, a blank line and the prompt. The prompt stays under 96 KiB, below the Linux limit for one argument; a skill that cannot be sent inline closes the review with a message instead of launching. The harness runs in its own foreground process group, so Ctrl-C reaches it rather than the overview. When it exits the overview returns to the task and reloads it. Ctrl-Z stops a harness in the foreground; Shipit is no job-control shell, so it continues the harness at once instead of waiting on it.

## Background sessions

With tmux 3 or later on `PATH`, a dispatch runs in a background session that keeps running after you leave it. The review says `Opens Claude in ~/dev/project in a background session. Ctrl+Shift+← or Ctrl-b d returns here and leaves it running.` The session's status line reads `Shipit · task 1a2b3c4d · Claude · Ctrl+Shift+← or Ctrl-b d returns to Shipit`. Press Ctrl+Shift+Left anywhere in the session, or Ctrl-b then d, to detach: the overview reopens on the task with `Claude is still running · ⏎ or r to return`, and Enter returns to that session until you press another key. When the harness exits, its session ends and the overview returns with `Claude session ended`.

The board marks a card whose task has running sessions with the newest one's harness, for example `● Claude`, or `● Claude ×2` with several, on the Overview and phase tabs. The task's Dispatch panel lists them:

```
╭─ Dispatch → Claude ────────────────────────────────────────────╮
│ [r]  Return to Claude session (started 12m ago)                │
│ [x]  End session                                               │
│ [s]  Run skill  shipit-shape                                   │
│ [c]  Send a custom prompt                                      │
│ [h]  Switch to Codex                                           │
╰────────────────────────────────────────────────────────────────╯
```

- `r` returns to the session. With several, it lists them newest first; choose one with Up/Down and Enter. Without a running session, `r` reloads the task as before.
- `x` ends a session after a review naming it: `y` ends the session and its harness, and work the harness has not saved is lost. With several, choose which first.

A task can have several sessions, each dispatched separately. The overview reads the running sessions from tmux on its 5-second refresh cadence; while no session runs, this starts no process. Sessions are not recorded anywhere in Shipit: tmux is their only record, they change no workflow state, and they start no daemon execution. Ending Shipit leaves them running; reopen the overview to return to them.

Sessions run on a tmux server of Shipit's own, at the socket `tmux.sock` in Shipit's runtime directory (`--runtime-dir` or `SHIPIT_RUNTIME_DIR`). Shipit never connects to your own tmux server or sessions, even when you run it inside tmux. The server reads no configuration file, so keys are tmux's defaults (prefix Ctrl-b) and Shipit sets only the session's status line, an Escape delay of 10 ms and one key binding: Ctrl+Shift+Left, which xterm-style terminals send as `ESC [1;6D` and tmux reads as `C-S-Left`, runs `detach-client` from the root key table, without the prefix. The harness never receives that chord. Terminals or desktops that keep Ctrl+Shift+Left for themselves leave Ctrl-b d. The server exits with its last session. Each session's project, task, harness, skill and directory are tmux user options (`@shipit-project`, `@shipit-task`, `@shipit-harness`, `@shipit-kind`, `@shipit-conversation`, `@shipit-dir`), and the overview lists only sessions that carry them.

The harness's arguments, environment and directory never pass through tmux, which limits a command to about 16 KiB and would read option and format syntax in it. Shipit writes them to a private launch file under `sessions/` in the runtime directory, and tmux runs `shipit session-exec` with that file. The launcher removes the file before the harness starts and runs the harness as the pane's foreground process, with the pane's `TERM`, `TMUX` and `TMUX_PANE`.

Without a usable tmux, the panel says `Background sessions need tmux; dispatch runs in the foreground.` and dispatch behaves as described above.

### Harness views

Claude and Codex each have a view of their own agents that their "back" key opens: ← on Claude's prompt backgrounds the session into Claude's agent view, and Codex's `global.open_agents` key opens its agent command center. Inside a Shipit session that would leave the person in the harness's view instead of returning to Shipit, and neither harness can bind a key to an outside command. So every session the overview launches — a phase skill, a skill sent inline, a custom prompt or a resumed conversation, in the background or the foreground — starts with that view off, for that process only. Shipit never changes `~/.claude`, `~/.claude.json`, `~/.codex/config.toml` or any other harness configuration.

- Claude runs with `CLAUDE_CODE_DISABLE_AGENT_VIEW=1` in its environment, replacing any value the person's environment has. This also turns off Claude's background agents, `--bg` and `/background`; Shipit's background sessions take their place. Shipit leaves `CLAUDE_CODE_DISABLE_BACKGROUND_TASKS` alone: background shell commands and subagents do not open the agent view, and a person's session keeps them. Daemon-recorded native sessions set both, as before.
- Codex runs with `-c tui.keymap.global.open_agents=[]`, which unbinds the key: `codex -c tui.keymap.global.open_agents=[] <prompt>`, and `codex resume -c tui.keymap.global.open_agents=[] <id>` for a resume. Codex refuses to start at all on a keymap it cannot read, so the override is passed only to a Codex that takes it: the verified release, `codex-cli 0.174.0`, does; any other must load its configuration with it in `codex -c tui.keymap.global.open_agents=[] features list`, which starts no session and is bounded to 3 seconds. Otherwise Codex starts without the override, and the dispatch panel and the launch and resume reviews say `This Codex does not accept Shipit's keymap override, so its agents key still opens Codex's own agents view.` The overview checks once and again after each dispatch or resume.

Daemon-recorded native sessions (Workflow actions) run in the daemon's own terminal, not in Shipit's tmux server, so their Codex command stays `codex resume --no-daemon --cd <dir> <id>` without the override.

### Session hosts

Background sessions sit behind a small interface, `sessionhost.Host` in `internal/sessionhost`: `Available`, `Start` from a spec of directory, argument vector, environment and labels, `List` of Shipit's sessions, `Attach` until the person detaches or the session ends, and `Kill`. Tmux implements it on the dedicated server; Foreground implements it by running each session in the terminal when attached and listing nothing. The overview sees only the interface. A future Shipit-owned host, such as pseudo-terminals the daemon holds, implements the same five operations, keeps the labels with each session for `List`, and replaces Tmux in `shipit`'s host selection without changes to the overview.

## Conversations

The task's Conversations tab, after Native, lists every Claude and Codex conversation of the task, newest first, whether Shipit dispatched it, resumed it, or you started it yourself; `v` opens it from any other task tab but Artifacts. The Dispatch panel counts them as `[v]  3 conversations · view and resume`.

```
Conversations in this project's worktrees
› ● Claude · 12m ago · live
    “/shipit-shape Shipit task 1a2b… in project …”
    /home/you/dev/project · 0199a213-81c0-7800-8aa1-bbab2a035a53
  Codex · 2d ago
    “Why does Shipit task 1a2b… fail?”
    /home/you/dev/project-linked · 0199b8f0-…
Daemon-recorded native runs
  Native · run 3c4d…
```

A conversation belongs to the task when its first user message names it with the dispatch marker, `Shipit task <task-id>` (every dispatch prompt starts with it, and a prompt you type can include it), and the harness recorded it in a working directory that Git lists as a worktree of the project's registered repository. Nothing about conversations is recorded in Shipit: the list is derived, on every task load, from the harnesses' own stores, read-only:

- Claude: `projects/<directory slug>/<session-id>.jsonl` beneath `SHIPIT_CLAUDE_CONFIG_DIR`, else `CLAUDE_CONFIG_DIR`, else `~/.claude`. Only the slug directories of the project's worktrees are read.
- Codex: `sessions/YYYY/MM/DD/rollout-*.jsonl` beneath `SHIPIT_CODEX_HOME`, else `CODEX_HOME`, else `~/.codex`, newest first.

Transcripts are untrusted. Shipit opens only regular files beneath the store root, never through a symlink out of it and never a FIFO or device, at most 1,000 transcripts per harness per load, and only the first 512 KiB of each, stopping at the first user message. A transcript that has not changed since the last load is not read again. The summary is the first line of the first user message without terminal controls or bidirectional formatting, at most 120 characters.

A Claude dispatch names its conversation up front with `--session-id <uuid>` when the `claude` on `PATH` is a compatible Claude Code 2.x release (2.1.337 or later) whose help offers the option; otherwise it starts as before and the conversation is still found in the store. The session carries the UUID as the tmux user option `@shipit-conversation`, and so does a resumed session, so the list marks a conversation that is running as `● … · live`.

- Enter or `r` on a live conversation returns to its session at once.
- Enter or `r` on any other conversation reviews `Resume Claude conversation`, naming the conversation and its directory; Enter or `y` resumes it in a new background session (foreground without tmux) in the directory it was recorded in: `claude --resume <id>` or `codex resume <id>`, with the harness's view off as for a dispatch (see [Harness views](#harness-views)). The launch first checks with Git that the directory is still the top level of a worktree of this project and refuses otherwise: `The conversation's directory is no longer a worktree of this project, so Shipit will not resume it there.` Detaching, returning and ending work as for a dispatch. A resume records nothing and starts no daemon execution.
- The daemon-recorded native runs listed below the conversations keep their verified path: Enter reviews **Open native session** with the same ownership checks as the Native tab, and held ownership offers nothing.

Conversations a dispatch started in Codex are found once Codex has written them; their running session is not marked live, because Codex takes no conversation ID at launch.

A dispatch is an interactive session started for you. Shipit records nothing about it and it changes no task, decision or native session record. It does not enable or start daemon execution. `shipit` can be started from any directory. The panel names the directory, home-abbreviated, as `In ~/dev/project`, and the review says `Opens Claude in ~/dev/project and returns on exit.` The overview checks up front, without recording anything, that the project has a registered repository it can verify and that the harness is on `PATH`. A project without one shows `This project has no registered repository. Run shipit init in its Git worktree.` A registered repository that is gone shows `project's registered repository at ~/dev/project is missing. Restore it there to dispatch.`, and one whose worktrees are all gone or replaced shows `... has no working tree that Git confirms. Restore one to dispatch.` When a check fails, the panel title says unavailable, the reason and what to do lead the panel, `s` and `c` are dimmed and pressing them shows the reason instead of a review; the board row shows the reason in place of `s` and `c`. `h` still switches to the other harness. The harness does not need the skill installed: Shipit carries the bundle. The overview reads, without side effects, whether the harness's personal root holds the intact current bundled version of the phase skill, verified by its receipt and digest as the installer does: `$CLAUDE_CONFIG_DIR/skills` (default `~/.claude/skills`) for Claude and `~/.agents/skills` for Codex. `SHIPIT_CLAUDE_SKILLS_DIR` and `SHIPIT_CODEX_SKILLS_DIR` name the root instead when the skills were installed with an explicit `--claude-skills-dir` or `--codex-skills-dir`. An installed skill shows `Run skill shipit-shape (installed in Claude)` and runs by name. A missing, edited, older or unrecognized skill shows `(sent inline)` with the note `Not installed in Claude, so Shipit sends its full text; run shipit skills sync to install.`, the board row shows `Run shipit-shape (inline)` and the review says the same. Nothing blocks `s`. The panel resolves the directory once per project and again after each dispatch. The launch resolves and verifies it again, refuses a directory other than the reviewed one, re-checks `PATH`, and the overview also reports and stays open when the harness cannot start or exits with a failure.

## Details and evidence

Press Enter on a card to open the task’s canonical record. The action row under the tabs offers the dispatch keys above. Tab and Shift-Tab
move between Summary, Comments, Artifacts, Decisions, Monitoring and Native
within details. Esc returns to the prior view. Arrows move selection or scroll,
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
ID, or only the short ID when the board belongs to another project. When the
task is in Shaping, waiting for the user, not stopped, not an external review,
and its verified relationship graph has no children, a Next row points to the
release path: open Artifacts, preview the plan with Enter and press a. This is
the same condition that lets a plan preview offer Release, and the row records
no decision.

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
Build decision numbers appear only when they are recorded. The Release
confirmation keeps the full graph revision in its subject. Delivery shows the
delivery evidence and its time source. Artifacts and linked inbox entries keep
QA reports, findings and verification gaps available by version. Monitoring
shows its own schedule, window decisions, attempts and evidence gaps. If a
source QA report is linked, press e to preview its exact version.

## Inbox and decisions

Press i on the board to open the project inbox. Use arrows and Enter to inspect
an entry, t to open its task, and Enter on a selected evidence reference to
preview that version. If refresh removes the selected item, use the arrows to
select another item. Press a to open the Workflow actions menu. Choose an action with
arrows and Enter, enter the requested audit label and inputs, then review the
displayed subject and press y to confirm. Esc cancels. The actor label is audit
text supplied by the operator using the local socket.

- The inbox offers **Acknowledge read** and a separate **Resolve** with an
  acknowledged or dismissed disposition. Reading an entry or previewing an
  artifact leaves its receipts unchanged. An inbox resolution records a
  disposition only.
- A missed-monitoring entry opens its linked monitoring window with t.
  The current missed window offers run, skip or reschedule. Reschedule takes
  an RFC 3339 timestamp with a timezone.
- Summary offers **Request repair**, **Return to shaping**, **Stop** and
  **Mark done outside Shipit** when the daemon's check of the canonical task
  allows them, including for stopped tasks. External review tasks have no
  implementation repair or return-to-shaping action. Mark done asks for the
  actor, a required note and optional space-separated commit references, then
  shows them with the subject for review before y records `complete`. It is not
  offered for a task with confirmed delivery.
- To **Release**, open the exact plan artifact version, review its preview, and
  use a. Release binds the task, plan, PR and displayed graph revision. Enter
  the full reviewed Git commit for registered source-bound projects. A legacy
  unbound release still needs the reviewed graph revision when the commit is
  left blank.
- External QA source selection and baseline recovery use
  `shipit task retry-qa`. Deployment probe and tracking-backend decisions use
  their specialized CLI operations.

The daemon checks whether the displayed subject still applies. After a denial
or an uncertain result, inspect the refreshed records before choosing an action
again. Provider hints are displayed as evidence.

## Native handoff

Select a verified run under Native and use a to choose **Open native session**.
Shipit returns the foreground terminal to the stored harness and session,
using its original workspace. The overview then restores its terminal and
reloads the task evidence. If ownership is held or the outcome is uncertain,
inspect `shipit session status` before opening again.
