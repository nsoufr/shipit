# Handoff: Overview board redesign

Written 2026-12-10 from the design canvas "Shipit screens", frame "Board · Overview tab".
Canvas (private to Nando): https://claude.ai/artifact/NuPYFcNJFQvbG4uBwjKWCB#artboard-Main

This is a design proposal, not an accepted task. PRODUCT.md stays authoritative and
AGENTS.md's protocol applies. Three parts of the design conflict with the current
contract (section 2), so nothing here should be implemented until the coordinator has
approved those changes and added a numbered task to TODO.md.

**Status, 2026-12-10:** approved. The decisions in section 2 are recorded in PRODUCT.md
and TODO.md Tasks 46–48: truecolor with ANSI-16 fallback, unpainted background,
three-row tabs from 30 rows, an 80% configurable quota threshold, and the throughput
endpoints in docs/metrics.md. Token sources start with a read-only check of what each
harness actually reports (Task 48).

**Addenda, 2026-12-11 to 2026-12-15:** sections 9 to 11 were added after that
approval. Section 9 redraws task details: an agent sidebar on every task tab, a
Details tab, skills and actions in the footer, and no Native tab. Sections 10 and 11
are rules for every screen: never show an entity ID alone, and every reference can
be focused and opened. The product owner approved all three as product direction on
2026-12-15. PRODUCT.md and docs/overview.md state the contract, TODO.md Tasks 60–63
split the work, and each task lists the decisions still open before it starts. The canvas's other board frames now carry the tab menu too; section 5
says how a selected phase tab and a stale board look.

**Addendum, 2026-12-23:** section 12 replaces the Move card form with a picker opened
by `g`. The product owner approved the design; PRODUCT.md "Move card picker" states
the contract and TODO.md Task 73 covers it. One deviation: Ctrl-U clears the note but
is not advertised, because PRODUCT.md keeps Control keys silent.

Base the work on `origin/main` (`8b07abb` when this was written). The local `main`
checkout was at `24cedc5`, 19 commits behind, and lacks the dispatch keys, search and
the Overview tab that the design assumes.

All figures, task names and model names in the mocks are sample data.

## 1. What changes

| Area | Today (`origin/main`) | Design |
|---|---|---|
| Phase tabs | One row of labels; selected is reverse + bold, others faint | Drawn as tabs on a baseline; Overview set apart; phases joined by `›`; one colour per phase |
| Metrics row | `Delivered 3·1·0  WIP 4  TAD 2/2   m more` | `7d Delivered 3 impl · 1 parent · 0 PR   WIP 4   TAD 2/2   m quota, throughput, tokens` plus a quota warning line when a harness is near its limit |
| Metrics open (`m`) | Two rows: labelled populations, window | Adds three tables: Quota, Throughput percentiles, Tokens by vendor and model |
| Card rows | Title, session mark, phase (faint), short ID (faint) | Phase word takes its phase colour; ID stays faint |
| Selected card | Reverse video across the row, bold | Dark purple band, `▌` marker in the accent colour, regular weight |
| Bottom strip | Rule, identity line, actions line, key hints | Rule, then three labelled rows: `Task`, `Run`, `Keys` |
| Colour | ANSI-16 only: red, green, yellow, cyan | Fixed palette with a purple accent (section 4) |

Not changed: status sections, their order, glyphs and counts; the header row; every
key binding; paging; collapse and expand; stale and disconnected behaviour.

## 2. Decisions the coordinator must make first

1. **Colour model.** `internal/overview/style.go` and docs/overview.md say the overview
   uses only terminal attributes and the ANSI-16 palette, so the user's terminal theme
   decides the colours. The design uses fixed colours. Options:
   - a. Truecolor theme when the terminal supports it, ANSI-16 fallback otherwise
     (recommended; fallback mapping in section 4).
   - b. Stay ANSI-16 and accept an approximation: accent becomes magenta, phase colours
     are dropped.
2. **Token and quota accounting.** PRODUCT.md says "Token/cost accounting is deferred."
   The Quota and Tokens tables and the quota warning need that reversed, with a stated
   data source. `internal/harness/codex_events.go` already validates per-turn usage
   counters and `internal/harness/claude_notices.go` already decodes rate-limit events;
   check whether either is persisted before designing storage.
3. **New throughput intervals.** Two intervals that docs/metrics.md does not define:
   "Ready to build → PR open" and "PR open → merged", each with avg, p75, p90, p95 and
   p99. Their endpoints need exact definitions in terms of recorded evidence.
4. **Background.** The stated preference is a pure black (OLED) ground. The Overview
   frame currently shows `#0e0e12`; the other 30 frames show `#000000`. Choose one, or
   leave the terminal's own background unpainted.
5. **Tab height.** Outlined tabs need three terminal rows instead of one. On a 24-row
   terminal that is two fewer card rows. Decide a height below which the tabs fall back
   to the current one-row form.
6. **Quota warning threshold.** The design shows the warning at 86% of the weekly
   window. The threshold is not decided; 80% is a reasonable start.

Requirement stated for every metric: values are computed deterministically from
recorded evidence. Nothing is estimated by a model, and a missing endpoint is an
unknown sample, consistent with "Never invent missing historical timing".

## 3. Target screen

About 113 columns by 34 rows. Alignment here is approximate.

```
Shipit  /  kurumin                                                                 ● live · as of 14:52:07Z
╭────────────╮   ╭───────────╮ ╭───────────╮ ╭─────────╮ ╭──────╮ ╭────────╮ ╭───────╮
│ Overview 8 │   │ Backlog 1 │›│ Shaping 1 │›│ Build 2 │›│ QA 2 │›│ Ship 1 │›│ TAD 1 │
╯            ╰───┴───────────┴─┴───────────┴─┴─────────┴─┴──────┴─┴────────┴─┴───────┴───────────────────
7d Delivered 3 impl · 1 parent · 0 PR   WIP 4   TAD 2/2   m quota, throughput, tokens
! Codex week quota 86% · resets in 2d 5h

◆ Waiting for user 1 ────────────────────────────────────────────────────────────────────────────────────
    Conformidade: guardar os tokens do Doorkeeper como hash                   ● Codex  Shaping  bb7e9606
✕ Failed 1 ──────────────────────────────────────────────────────────────────────────────────────────────
  ! Corrigir timeout do worker de anexos                                               QA       9c41e07a
■ Blocked 1 ─────────────────────────────────────────────────────────────────────────────────────────────
    Migrar tokens existentes para hash no Doorkeeper                                   Build    52d12f1e
◐ Running 1 ─────────────────────────────────────────────────────────────────────────────────────────────
    Paginar a lista de documentos da base                                              QA       3ab0c5d2
○ Queued 2 ──────────────────────────────────────────────────────────────────────────────────────────────
▌   Preparar compatibilidade para hash no Doorkeeper                          ● Claude  Build    d7a93600
    Investigar lentidão na busca de documentos                                         Backlog  0f6d2b18
✓ Complete 2 ────────────────────────────────────────────────────────────────────────────────────────────
    Exportar relatório de uso da Ágata em CSV                                          Ship     71e2f9aa
    Exportar relatório de uso da Ágata em CSV                                          TAD      71e2f9aa

─────────────────────────────────────────────────────────────────────────────────────────────────────────
Task      d7a93600 · Build · Queued · rev 2    Ajustar cadastro e administração OAuth, testes e Inspector
Run        s  shipit-delegate in Claude      c custom prompt      h switch to Codex
Keys      ⏎ open task      ^F search      i inbox      ? all keys      q quit
```

The `▌` row is the selected card; its whole row sits on the selection band.

## 4. Colours

| Role | Hex | Used for | ANSI-16 fallback |
|---|---|---|---|
| Ground | `#000000` (see decision 4) | Background | Terminal default |
| Text | `#dcdce2` | Titles, values | Default foreground |
| Dim | `#8e8e98` | Labels, IDs, counts, `›` | Faint |
| Rule | `#3d3d45` | Section rules, strip rule, empty bar cells | Faint |
| Tab outline | `#55555f` | Inactive tab outlines | Faint |
| Active tab outline | `#e6e6ea`, top edge `#9050e9` | Selected tab and baseline | Bold, default foreground |
| Accent | `#b78def` | Focused status header, `▌` marker, primary key block (black text on accent) | Magenta (35) |
| Selection band | `#2a1a52` fill, `#ffffff` text | Selected card row | Reverse |
| Warning | `#e5c07b` | ◆ Waiting, ■ Blocked, `!` attention, quota warning | Yellow (33) |
| Failure | `#f0787d` | ✕ Failed | Red (31) |
| Success | `#7fd88f` | ● live, session mark, ✓ Complete | Green (32) |
| Phase: Backlog | `#a6a6b0` | Tab name, card phase word | Faint |
| Phase: Shaping | `#f49ac8` | same | Default foreground |
| Phase: Build | `#6cb0ff` | same | Default foreground |
| Phase: QA | `#f2a65a` | same | Default foreground |
| Phase: Ship | `#5fd3e6` | same | Default foreground |
| Phase: TAD | `#c3c8ff` | same | Default foreground |

Rules:
- Purple is reserved for "where you are" and "what to press": selection, focus, primary
  key. Do not use it for status or phase.
- Yellow, green and red mean status only. That is why QA and Ship moved off them.
- In ANSI-16 mode phase names carry no colour; the label still says the phase.
- `NO_COLOR` keeps attributes and drops every colour, as today. Non-terminal output
  stays plain text.
- Stale board: keep today's rule (faint), applied to the selection band and tab counts.

## 5. Components

All in `internal/overview/view.go` unless noted.

### Tabs: `tabs()`
- Seven tabs: Overview, then Backlog, Shaping, Build, QA, Ship, TAD.
- Overview is separated from Backlog by a gap of three cells; the six phases are joined
  by a dim `›` to read as a left-to-right pipeline.
- Each label is the name in bold plus its count in dim regular weight. Counts follow
  today's rule: absent when the daemon did not supply them.
- Selected tab: outline in the active colour, top edge in `#9050e9`, open at the bottom
  so it joins the board. Other tabs: outline in the tab-outline colour, closed by the
  baseline that runs the full width.
- Phase name colour per section 4. The Overview name uses the text colour.
- A selected phase tab (the Build tab frame) is drawn like the selected Overview tab:
  active outline, purple top edge, open at the bottom. Its name keeps its phase colour
  and Overview becomes an ordinary tab in the text colour.
- Disconnected board: every tab name, the selected tab's outline and its top edge are
  dim. No phase colours and no purple, so the stale state reads at a glance.
- Narrow terminals: keep today's behaviour of scrolling the row so the selected tab is
  visible. Below the height from decision 5, draw today's one-row tabs.

### Metrics, collapsed: `metricRows()`
- Row 1: `7d Delivered N impl · N parent · N PR   WIP N   TAD covered/due`, labels dim
  and figures bold, then `m` and the dim hint `quota, throughput, tokens`. The `! gaps`
  and `stale` markers stay.
- Row 2, only when a harness is at or over the warning threshold in any window:
  `! <Harness> <window> quota NN% · resets in <relative time>`. `!` and the percentage
  are warning colour and bold; the reset text is dim. One row per harness over the
  threshold, most used first. No row when nothing is over.
- `Metrics unavailable` and `Metrics catching up` are unchanged.

### Metrics, open (`m`)
Keep today's two rows and add three tables below them. The canvas version that showed
them inline is in the canvas version history (10 Dec 2026, 16:08Z, before the collapse).

```
Quota       5h window              used   resets        Week                   used   resets
Claude      ██████████░░░░░░░░░░   52%    16:10Z        ██████░░░░░░░░░░░░░░   31%    Mon 09:00Z
Codex       ████░░░░░░░░░░░░░░░░   18%    17:35Z        █████████████████░░░   86%    Sat 21:00Z

Throughput · 30d               n      avg      p75      p90      p95      p99
Ready to build → PR open      14    1h52m    2h31m    4h08m    5h44m    9h12m
PR open → merged              12    5h20m    6h45m   14h10m    1d02h    2d07h

Tokens · 30d · 58.1M total       in      out    cache    total    share
Anthropic                      3.5M     1.5M    36.2M    41.2M      71%
  claude-opus-5-5              2.1M     0.9M    24.8M    27.8M      48%
  claude-sonnet-5-5            1.4M     0.6M    11.4M    13.4M      23%
OpenAI                         1.8M     0.7M    14.4M    16.9M      29%
  gpt-5-codex                  1.8M     0.7M    14.4M    16.9M      29%
```

- Quota: one row per harness; a 20-cell bar, percent used and reset time for the 5-hour
  window and for the week. Bar and percentage turn warning colour at the threshold.
  Empty cells use the rule colour.
- Throughput: sample count `n` in dim, `avg` in bold, percentiles regular. Right-aligned.
- Tokens: vendor rows in the text colour with the total in bold; model rows indented two
  cells and dim. `cache` is cache reads, kept apart from `in` because it dominates.
  `share` is the row's total over the grand total.
- Use one column grid for Throughput and Tokens so their columns line up.

### Card row: `cardLine()`
- Phase word in its phase colour, padded to seven cells; short ID stays dim. Applies on
  the Overview tab, where the phase is shown today.
- Session mark (`● Claude`, `● Codex`) stays success colour.
- Selected row: selection band across the full width, `▌` in the accent colour in the
  first cell, title and right-hand text in white, regular weight. Phase word and
  session mark are white on the band.
- Titles are regular weight in every state.

### Bottom strip: `selectedStrip()`
The same four rows as today (rule, then three), each data row now starting with a dim label padded to
ten cells:
- `Task`: short ID in bold, then dim ` · <phase> · <status> · rev N`, then the summary.
- `Run`: the dispatch actions the selected card offers today. The phase skill key is
  drawn as a block (accent fill, black bold text), followed by the skill name in bold
  and `in <harness>`; then `c custom prompt` and `h switch to <other harness>` as bold
  key plus dim label. Omit the row when the card offers no dispatch actions.
- `Keys`: `⏎ open task`, `^F search`, `i inbox`, `? all keys`, `q quit`.
- No key appears on two rows. Bindings do not change; only labels and layout do.
- Collapsed status selected: `Task` is replaced by today's `<status> · N collapsed`
  line and `⏎` reads `expand`.
- The strip keeps its current height, so the board's row budget does not change.

## 6. States and edge cases

| Case | Behaviour |
|---|---|
| Daemon disconnected | Unchanged header text; tabs, band and counts go faint as today |
| No data yet | Tabs without counts; no board rows; strip shows only `Keys` |
| No card selected | `Task` row reads `No card selected` in dim; no `Run` row |
| Harness reports no quota information | Table cell reads `unknown` in dim; no bar; never a warning |
| Interval with no measured samples | `n` is 0 and every figure is `—` |
| Few samples | Show the figures and `n`; do not hide percentiles, but the user must see `n` |
| Unknown samples | Excluded from the figures and reported the way docs/metrics.md reports unknown samples |
| Vendor with a single model | Omit the model row; the vendor row is enough |
| Title wider than the row | Truncate with `…` as today; the phase and ID columns never truncate |
| Width under about 80 columns | Collapsed metrics row drops `TAD`, then `WIP`, before wrapping; the quota warning keeps its percentage |
| Height under the tab threshold | One-row tabs (decision 5) |

Formats:
- Durations: two units, largest first: `52m`, `1h52m`, `1d02h`.
- Tokens: one decimal with a unit suffix: `58.1M`, `940.2K`.
- Reset times: relative in the collapsed warning (`resets in 2d 5h`). The tables in the
  canvas used UTC clock times; relative is recommended there too.

## 7. Suggested split into tasks

1. Presentation only, no new data: tabs, phase colours on cards, selection band, labelled
   strip, collapsed row wording. Needs decisions 1, 4 and 5 and edits to
   docs/overview.md and the comment in style.go. The `m` hint stays `more` until tasks
   2 and 3 land.
2. Throughput intervals and percentiles in the metrics report, the `shipit metrics`
   output and the open metrics view. Needs decision 3.
3. Harness usage accounting: tokens by vendor and model, quota windows, the warning row.
   Needs decisions 2 and 6 and a PRODUCT.md change.

## 8. Open questions

- What exactly is "ready to build": first audited entry into Build, or its Queued status?
- Which evidence marks "PR open" and "merged": SCM observation times or local receipts?
- What does each harness actually report about its limits, and is it enough to show a
  percentage without estimating?
- Should phase colours also appear in task details and the other board tabs?
- The Build tab, search and disconnected board frames now show the tab menu. Their
  cards, metrics rows and strips still show the earlier design, as do the project
  picker. Task frames follow sections 9 and 10 only where those sections say so.

## 9. Addendum: task details (approved 2026-12-15, Tasks 60 and 61)

Drawn from 2026-12-10 to 2026-12-15, after Tasks 46–48 were planned and while the flow
framework landed. No task covers it. All seven task tabs on the canvas follow it:

- Summary with running sessions: https://claude.ai/artifact/NuPYFcNJFQvbG4uBwjKWCB#artboard-Summary
- Summary with no session: https://claude.ai/artifact/NuPYFcNJFQvbG4uBwjKWCB#artboard-SummaryIdle
- Details: https://claude.ai/artifact/NuPYFcNJFQvbG4uBwjKWCB#artboard-Details
- Conversations: https://claude.ai/artifact/NuPYFcNJFQvbG4uBwjKWCB#artboard-Conversations
- Monitoring, a delivered task in Ship: https://claude.ai/artifact/NuPYFcNJFQvbG4uBwjKWCB#artboard-Monitoring

Comments, Artifacts and Decisions follow the same frame. Not redrawn yet: Versions and
Preview, and the dialogs that open over the tabs (Run skill, Custom prompt, End session,
Resume, Workflow actions, Open daemon run). They still sit on the old layout, apart from
the tab bar.

### What changes

| Area | Today (`origin/main`) | Design |
|---|---|---|
| Dispatch panel | Framed panel pinned between the breadcrumb and the tabs on every task tab | Gone. The agent sidebar takes the sessions; the footer takes skills, prompt, harness and workflow actions |
| Running sessions | Listed in the Dispatch panel; `r` returns to the latest, `x` ends | One row each in the agent sidebar, grouped by phase, reached by its number: `1`, `2`, … |
| Ended sessions | Only in the Conversations tab | Also in the sidebar, under their phase, hollow and without a key |
| Daemon runs | A Native tab: the latest attempt and the verified runs | No Native tab. Listed in Conversations under "Daemon runs", and in the sidebar under their phase |
| Skills | `s` runs the phase's only skill or opens a picker when there are several | Every skill of the phase in the footer, each with its own key |
| Harness | `h` switches; the panel heading names the harness | A two-state toggle at the right end of the Skills row |
| Workflow actions | `a` opens a menu | Listed in the footer on their own row |
| Task metadata | Rows in Summary | Still in Summary's main column, above Release, Delivery and the report |
| Relationships | A section of Summary | A Details tab, second in the tab bar |
| Tabs | Summary, Comments, Artifacts, Decisions, Monitoring, Native, Conversations | Summary, Details, Comments, Artifacts, Decisions, Monitoring, Conversations |

### Decision needed first

This addendum changes four things that PRODUCT.md and docs/overview.md state today:

- Task details have "a Dispatch panel pinned at the top".
- `s` opens a picker when a phase declares several skills.
- Decisions stay grouped under `a` Workflow actions.
- Daemon runs are opened from the Native tab ("Select a verified run under Native").

Approved on 2026-12-15. PRODUCT.md and docs/overview.md now state all four changes, and
TODO.md Tasks 60 and 61 carry the work.

Placeholders on the canvas, not decisions:

- The keys `s2`, `a` and `a2`, standing for "second skill", "first action" and "second
  action".
- The skill name `[second build skill]`, standing for whatever the flow declares.

### Target screen: Summary with running sessions

About 113 columns by 34 rows. Alignment is approximate.

```
Shipit / kurumin / Preparar compatibilidade para hash no Doorkeeper

 Summary   Details   Comments   Artifacts   Decisions   Monitoring   Conversations

2 sessions running · ⏎ or r returns to Claude, the latest       │ Agents · 2 running
                                                                │ In ~/dev/contribyard/kurumin
Task        Preparar compatibilidade para hash no Doorkeeper    │
            d7a93600 · revision 2                               │ Current phase · Build · 1 session, 2 runs
Phase       build                                               │ [1]  ● Claude · running · started 7m ago
Status      queued                                              │      “Implementing the Doorkeeper hash
Project     kurumin · f8d9de08                                  │      compatibility plan”
                                                                │      ◇ Claude · daemon run · 32m ago
▾ Release                                                       │      ◇ Claude · daemon run · 1h ago
PR          No linked PR                                        │ ──────────────────────────────────────────
Head        generation 0                                        │ Past phases · 1 session
Plan        Plano: compatibilidade para hash no Doorkeeper      │ [2]  ● Codex · Shaping · started 2h ago
            3cf80018/1                                          │      “Shaping: split storage check from
Decision    1 · Build decision 1                                │      the token migration”
▾ Delivery                                                      │ ──────────────────────────────────────────
No recorded delivery evidence                                   │ [v]  2 conversations, 2 daemon runs
▾ Original report                                               │ [x]  End a session
Ajustar cadastro e administração OAuth, testes e Inspector.     │
Implantar checagem de armazenamento no web e worker,            │
mantendo armazenamento plain.                                   │
─────────────────────────────────────────────────────────────────────────────────────────────────────────────
Skills     s  shipit-delegate · default    s2  [second build skill]   c custom prompt     h  Claude  Codex
Actions    a  Return to shaping    a2  Stop                                           each asks to confirm
Keys      1 2 session  x end  ? keys  tab view  ↑↓ section  space fold  esc back
```

### Target screen: the sidebar with no running session

Summary with no session (Build) and Monitoring (Ship, delivered):

```
Agents · none running                   Agents · none running
In ~/dev/contribyard/kurumin            In ~/dev/contribyard/kurumin

Current phase · Build · 1 ended, 2 runs Current phase · Ship · no session
     ○ Claude · ended 5m ago                 None yet · c starts one
     “Implementing the Doorkeeper hash  ─────────────────────────────────
     compatibility plan”                Past phases · 2 ended
     ◇ Claude · daemon run · 32m ago         ○ Claude · Build · ended 3d ago
     ◇ Claude · daemon run · 1h ago          “Export the Ágata usage report
─────────────────────────────────            as CSV”
Past phases · 1 ended                        ○ Codex · Shaping · ended 4d ago
     ○ Codex · Shaping · ended 2h ago        “Shaping: Ágata usage CSV export”
     “Shaping: split storage check from ─────────────────────────────────
     the token migration”               [v]  2 conversations · view and resume
─────────────────────────────────
[v]  2 conversations, 2 daemon runs
```

### Target screen: Conversations, main column

```
Conversations in this project's worktrees
› ● Claude · 7m ago · live
  “Implementing the Doorkeeper hash compatibility plan”
  ~/dev/contribyard/kurumin · f067e9c8-2477-456d-ad88-a57d288b46df
  Codex · 2h ago
  “Shaping: split storage check from the token migration”
  ~/dev/contribyard/kurumin · 019b3c7e-5a12-7d40-9e8f-2c61b0a4d7f3
Daemon runs · runs Shipit itself executed for this task
  Attempt     Claude · released · a3f1c07e
  ◇ Claude · daemon run · verified · 2026-12-10 14:20:11Z (32m ago) · 6f20b9d3
  ◇ Claude · daemon run · verified · 2026-12-10 13:41:56Z (1h ago) · 1d84e7a2
```

Enter on a conversation resumes it; Enter on a daemon run opens the review that the
Native tab's `a` › Open native session opens today, with the same ownership checks. The
review box is titled **Open daemon run**. When native ownership is held, the Attempt row
says so, as the Native tab does today.

### Layout, every task tab

- Breadcrumb, then the tab bar directly under it.
- Two columns from the row after the tabs to the row above the footer. The sidebar is
  44 cells: a vertical rule in the rule colour, one blank cell, 42 cells of content.
  The main column takes the rest and holds the tab's own content.
- Rows in the main column wrap to its width. A labelled row wraps under its value
  column (12 cells in, 14 for an indented row); any other row wraps 2 cells in.
- A rule across the full width, then the footer.

### Agent sidebar

The sidebar holds agents only: dispatched sessions, ended sessions and daemon runs.

- Heading: `Agents` in accent bold, then ` · N running` or ` · none running` in dim.
  Then the working directory in dim, then a blank row.
- **Current phase** group: bold `Current phase`, then in dim the phase name and counts,
  such as ` · Build · 1 session, 2 runs`. Sessions and daemon runs that belong to the
  task's current phase follow.
- A rule, then the **Past phases** group: bold `Past phases` and a count, then sessions
  and runs from earlier phases. Each of these rows names its phase.
- A rule, then `[v]  N conversations, M daemon runs` and, when a session is running,
  `[x]  End a session`.
- A current phase with nothing in it shows `None yet · c starts one` in dim, or names
  the phase's skill key when there is one.

Rows by kind:

| Kind | Marker | Row | Second row | Key |
|---|---|---|---|---|
| Running session, current phase | success `●` | `Claude · running · started 7m ago` | Its conversation title, dim, wrapped to two rows | Its number, `[1]` in accent bold |
| Running session, past phase | success `●` | `Codex · Shaping · started 2h ago`, all dim but the dot | Title | Its number |
| Ended session | dim `○` | `Claude · ended 5m ago`, all dim | Title | None; reached through `[v]` |
| Daemon run | dim `◇` | `Claude · daemon run · 32m ago`, all dim | None | None; opened from Conversations |

- Numbers count running sessions only, current phase first.
- On the Artifacts tab `v` means versions, so the conversations row there has no key.

### Main column by tab

| Tab | Main column |
|---|---|
| Summary | The session status line when sessions run; Task, Phase, Status, Project; Release (PR, Head, Plan, Decision); Delivery; Original report |
| Details | Task, then Relationships (graph, parent, children, depends on, dependents, split from, shared plan) |
| Comments, Artifacts, Decisions, Monitoring | Their content as today |
| Conversations | Conversations, then Daemon runs |

### Footer

- Skills row: each skill of the task's phase as a key block (accent fill, black bold
  text), then its name in bold; the flow's default is marked ` · default` in dim.
  `c custom prompt` follows as a bold key and dim label. This is the featured row.
- A phase with no skill shows `Ship has no phase skill` in dim instead, then
  `c custom prompt`.
- Harness toggle, right-aligned on the Skills row: `h`, then the two harness names side
  by side. The active one is a selection-colour block with white bold text, the other a
  rule-colour block. `h` flips it.
- Actions row: each workflow action the task offers as a key block in the rule colour,
  then its name in bold; a stopping action's name is in the failure colour. Dim
  `each asks to confirm` is right-aligned. Actions are drawn quieter than skills. On
  Monitoring the row reads `e Record a monitoring report` and `a More workflow actions`.
- Keys row: `1 2 session` and `x end` when sessions run, then the tab's own keys
  (`⏎ preview  v versions` on Artifacts, `⏎ resume or open` on Conversations,
  `↑↓ move  ⏎ open  space fold` on Summary), then `? keys  tab view  esc back`. No key
  appears on two rows.

### States and edge cases

| Case | Behaviour |
|---|---|
| Width under about 100 columns | Fall back to a single column, sidebar above the tab's content |
| Sidebar taller than the screen | The sidebar scrolls on its own, or past phases start folded; decide which |
| More skills than fit on the Skills row | Show as many as fit and a count of the rest, with the picker `s` opens today as the way to the others |
| Phase with no skill | The Skills row says so, then `c custom prompt` and the harness toggle |
| No workflow action available | The Actions row is omitted |
| Terminal that cannot dispatch | The reason replaces the Skills row's keys, as the strip does today |
| Launch profile applies | It must still be shown before launch; the canvas does not draw it |
| Skill not installed in the harness | The note that Shipit sends the skill inline must stay visible; the canvas does not draw it |
| More than nine running sessions | Number keys run out; decide the fallback |
| A session or run whose phase is unknown | Show it under Past phases with `phase unknown`; never guess |
| Native ownership held | The Attempt row in Conversations says so; the run's review offers nothing, as today |

### Open questions for this addendum

- Which phase does a session belong to: the phase when it was dispatched, or when it
  last ran? The canvas assumes when it was dispatched.
- Do Up and Down walk the sidebar too, or only the main column?
- Which keys do the second and later skills and the actions get?
- Does listing actions in the footer replace the `a` menu or sit beside it?
- `r` still returns to the latest session in Summary's status line while `1` and `2`
  pick one. Keep both?
- Daemon runs have no key in the sidebar. Should they get one, or is Conversations the
  only way in?

## 10. Rule for every screen: never show an entity ID alone

Stated by the product owner on 2026-12-11. It applies to every screen, existing and
future. Approved on 2026-12-15; PRODUCT.md records it and Task 62 carries it.

**The rule.** A person is reading. Wherever a screen refers to an entity, it shows the
entity's title or description when one exists, and the ID only beside it. `Task
d7a93600` on its own is never acceptable.

### How to write a reference

- One row when it fits: the name in the text colour, then ` · <short ID>` in dim.
  `Task        Preparar compatibilidade para hash no Doorkeeper · d7a93600 · revision 2`
- Two rows when it does not: the name on the first row, the ID on a dim row under it,
  aligned with the value column.
- A related task's second row also carries its phase and status:
  `bb7e9606 · Shaping · Waiting for user`.
- Confirmation boxes: the Subject opens with the name; the full ID stays on the dim row
  under it, because that is what the daemon re-checks.
- The short ID is the first eight characters, as `shortID` gives today. Plan and
  artifact revisions keep their `/N` suffix.

### What to show for each entity

| Entity | Shown first | Then, in dim |
|---|---|---|
| Task | Its title | Short ID, revision |
| Project | Its board name | Short ID |
| Plan or other artifact | Kind and the document's title | Short ID and revision, size |
| Artifact version | Kind, title and `version N` | Short ID and revision, size |
| Comment | Author, source and time | Short ID |
| Commit | Its subject line | Short hash |
| Daemon run | Harness and time | Short ID |
| Attempt | Harness and state | Short ID |
| Monitoring schedule | Monitoring plan and deployment | Short ID |
| Monitoring attempt | Window, outcome and time | Run ID |
| Inbox entry | Its message | Short ID, revision |
| Conversation | Its first message, as today | Path and conversation ID |
| Session | Harness and start time | Session name |
| Relationship graph | `N relationships` | `revision` and short ID |

### When there is no title

Never invent one. Use the recorded description (author, harness, time, state, count).
If there is none either, show the entity's kind as a word before the short ID, for
example `relationship graph · revision edae35d8`. Titles and messages are untrusted
text: pass them through the same sanitising and truncation (`…`) as card titles.

### Where the canvas applies it

Twenty-two frames were redrawn on 2026-12-11: every task tab, the artifact list,
versions and preview, the inbox entry, the harness status line and all confirmation
boxes. Left as they were:

- Board cards, which already show the title beside the ID.
- The board's bottom strip, where the ID is followed by the summary and the card's
  title is on the selected row directly above.
- Text the person typed (the commit field in Release) and the prompt shown inside a
  harness session.

Several names on the canvas are sample data made up to show the layout: the commit
subject, the investigation notes' title, the shared and release plan titles, the
monitoring inbox messages and the run times.

### What this needs from the data

- Related tasks need their title, phase and status where only their ID is read today.
- An artifact needs a title. Decide where it comes from: a recorded field, or the
  document's first heading.
- A commit subject needs a source. When Shipit has none, show `commit` and the short
  hash.
- A full ID must still be reachable when someone needs to copy it. Decide the key or
  view.

## 11. Rule for every screen: references are interactive

Stated by the product owner on 2026-12-15 and approved the same day; PRODUCT.md records it
and Task 63 carries it.

**The rule.** Every reference to another entity can be reached with the arrow keys and
opened with Enter. That includes the PR link.

- A reference is drawn underlined. The one that has focus is drawn on the selection
  colour (white text), and the key row names what Enter does there: `⏎ open project`.
- Up and Down move through references and foldable sections in reading order. Only one
  thing has focus at a time, so a section's fold marker is dim while a reference has it.
- Enter opens the entity: a task opens its details, a project its board, a plan or
  other artifact its preview, a conversation resumes, a daemon run opens its review, and
  a PR opens its page in the browser.
- References follow section 10 too: the name is what is underlined, the short ID stays
  dim beside it.

On the canvas only the idle Summary's Project row is drawn this way
(https://claude.ai/artifact/NuPYFcNJFQvbG4uBwjKWCB#artboard-SummaryIdle). No sample task
has a linked PR yet, so the PR row is not drawn; when one exists it reads like
`PR  #482 <title> · open`, underlined, and Enter opens it in the browser.

Open questions:

- A PR has to open outside the terminal. Decide the command (`open` on macOS,
  `xdg-open` on Linux) and what the screen says when neither works.
- Which of today's ID-only rows become references, and which stay plain text (graph
  revisions, run IDs)?

## 12. Move a card: the picker

Approved by the product owner on 2026-12-23. PRODUCT.md "Move card picker" and TODO.md
Task 73 record it. Where this section shows `^U clear`, the implementation keeps Ctrl-U
working but does not print it (PRODUCT.md: Control keys are silent fallbacks).
Canvas, row 6: https://claude.ai/artifact/NuPYFcNJFQvbG4uBwjKWCB#artboard-Move

**Why.** Moving a card is the slowest thing a person does on the board. On `origin/main`
(`13b7c34`) `g` opens the task and a form with four typed fields and a confirmation:

```text
g → Actor (audit label) ⏎ → Destination phase, typed by name ⏎ → Destination status, typed ⏎
  → Move summary (optional) ⏎ → y
```

The person has to remember the phase and status names and type them exactly. The
picker replaces the form: nothing is typed, and one Enter moves the card.

### What changes

1. `g` opens a picker in place, on the board and in an open task. It no longer opens
   the task first.
2. Phase and status are chosen from lists. The lists come from the project's flow, so
   only valid destinations can be chosen.
3. The audit label is not asked for. The overview sends `triggerActor` (`overview`), as
   run and requeue already do.
4. The note is optional and hidden behind `n`.
5. There is no `y` step. The picker shows the move as `from → to` with what autopilot
   will do at the destination, and Enter applies it.
6. After a move the result line offers `u undo`.

### Target screen: the picker on the board

The picker takes the place of the board rows, where the Shift+R menu is drawn today.
The header, tabs, metrics and bottom strip stay.

```text
Move Preparar compatibilidade para hash no Doorkeeper d7a93600
Phase     Backlog   Shaping   Build now   ▌QA▐   Ship   TAD
Status    › [1] ○ Queued
            [2] ◐ Running
            [3] ◆ Waiting for user
            [4] ■ Blocked
            [5] ✕ Failed
            [6] ✓ Complete
Note      none   n adds one

Build · Queued  →  QA · Queued
QA autopilot is off · nothing starts by itself
⏎ move   ← → phase   ↑ ↓ 1–6 status   n note   esc cancel
```

- Heading: `Move <title>` bold, then the short ID dim, as the run menu's `Run for`.
- Labels `Phase`, `Status`, `Note` are dim and 10 wide, the strip's label width.
- Phase row: the flow's phases in order, three spaces apart, each in its tab colour. The
  chosen phase is drawn reversed on the accent (`▌QA▐` above stands for that). The
  card's own phase carries a dim ` now`.
- Status rows: the statuses the chosen phase allows (`EffectiveStatuses`), numbered,
  with the board's glyphs and colours. The chosen row has the accent `›` and number and
  a bold name; the other numbers are dim bold. On the card's own phase its current
  status carries a dim ` · now`.
- `from → to`: the source dim, the destination bold. With nothing changed it reads
  `Build · Queued · pick another phase or status`, all dim.
- The line under it is dim and says what happens at the destination (table below).
- Bottom strip while the picker is open: `Keys      ⏎ move   esc cancel   ? all keys`.

### Target screen: the note

`n` puts the cursor in the Note row. Typed text goes to the note, so digits and `?`
are text there.

```text
Note      > Respondi no comentário: SHA-256, sem pepper▮

Shaping · Waiting for user  →  Shaping · Queued
Shaping has no autopilot · nothing starts by itself
⏎ move with this note   esc back to the picker   ^U clear
```

### Target screen: after the move

The board comes back with the card still selected and a result line under the tabs,
where trigger results go:

```text
✓ Moved to QA · Queued · Preparar compatibilidade para hash no Doorkeeper   u undo
```

`✓` and `Moved to QA · Queued` take the success colour, the title is dim, `u` is bold.

### Target screen: in an open task

The same picker in the 66-column box the form uses today, titled `Move card`. The
first two inner rows are the task title and a dim `<short id> · rev N`; the phase row
uses two spaces between phases so it fits 62 columns. `g` opens it from any task tab
that offers Move card, and `[a] Move card` opens the same box. The footer's note
beside Actions changes from `each asks to confirm` to
`g moves too · the others ask to confirm`.

### Keys

| Key | In the picker |
|---|---|
| `← →` | Previous or next phase. Stops at the ends |
| `↑ ↓` | Previous or next status |
| `1`–`9` | Choose that status. It does not move the card |
| `⏎` | Move the card. Does nothing when the destination is where the card is |
| `n` | Edit the note. `⏎` moves with it, `Esc` returns to the picker and keeps the text, `Ctrl+U` clears it |
| `Esc` | Close without moving |
| `?` | Keys overlay, except while typing the note |

On the board, `u` right after a move moves the card back. The board's Keys row gains
`g move` after `⏎ open task` whenever a card is selected and the daemon is live. The
Keys overlay reads `g  Move the selected card: pick its phase and status` and
`u  Right after a move: move the card back`.

### Rules

- **Where it opens.** On the card's own phase and status, so `g ⏎` changes nothing.
  Advancing a card is `g → ⏎`; changing only its status is `g`, a digit, `⏎`. Opening
  on the next phase would save a key, but a stray Enter could then start an agent where
  autopilot is on.
- **Status when the phase changes.** `Queued` when the phase allows it, else the phase's
  first status. Back on the card's own phase the choice returns to the card's status.
- **What is sent.** `MoveCard` at the displayed revision with
  `CardUpdate{Phase, Status, Actor: triggerActor, Summary}`. `Summary` is the note, or
  `Moved from the overview.` when there is none. The note keeps the existing summary
  limit (`maxDecisionNote`).
- **Undo.** `u` is offered only while the result line shows, which is until the next
  key. It sends `MoveCard` back to the previous phase and status at the receipt's
  revision, with the summary `Undo the move from the overview.` It does not stop a run
  that already started. If the card changed in between, the revision check fails and
  the usual conflict line shows.

The line under `from → to`:

| Destination | Line |
|---|---|
| Phase with autopilot on, status Queued | `<Phase> autopilot is on · waits for autopilot order` |
| Phase with autopilot off or paused | `<Phase> autopilot is off · nothing starts by itself` (or `is paused`) |
| Phase with no autopilot | `<Phase> has no autopilot · nothing starts by itself` |
| Any status other than Queued | `Nothing starts: only queued cards are picked up` |

### States and edge cases

- **Nothing to move.** No card selected (a collapsed status has focus), the board is
  stale or failed to load, or a move is still pending: `g` does nothing, and the Keys
  row does not offer it.
- **Search.** The picker works on the selected match. The query is kept.
- **More than nine statuses in a phase.** Digits reach the first nine, the arrows the rest.
- **A card in a phase the flow no longer has.** The phase row starts with that phase,
  dim, marked ` now`. It can be left but not chosen again.
- **Phases wider than the row.** The row scrolls with `← →`; a dim `‹` or `›` at the
  edge says more are hidden.
- **Conflict or failure.** The picker closes and the result line shows `✕` with the
  existing `actionOutcome` text, for example `Subject changed or was removed. Review
  refreshed evidence and choose again.` The board reloads.
- **No colour.** The chosen phase is reversed video and the chosen status has `›`, so
  both read without colour.

### Where the code changes

- `internal/overview/actions.go`: the move no longer goes through `fields()`,
  `withInput()` and the `y` review. `moveStatusPrompt` and `acceptsMoveStatus` give way
  to the lists. Rename task and the inbox actions keep the form.
- `internal/overview/details.go`: `acceptDetail` no longer needs the pending `g`.
- `internal/overview/model.go`: `g` opens the picker for the selected card; `u` undoes.
- `internal/overview/triggers.go`: the picker is drawn where `m.menu` is drawn, and the
  result line reuses `m.result`.
- `internal/overview/help.go`: the two key lines above, and a `Move` key list.
- Tests that pin the form: `detail_view_test.go` (`┌─ Move card`), `agents_test.go`,
  `rename_test.go`, `triggers_test.go`.

### Open questions

- One audit label, `overview`, for every move a person makes from the TUI: is that
  enough for the audit trail, or should it be the OS user or a configured name?
- `Running` is offered because the flow allows it. Should a person be able to set it
  by hand?
- The board's Keys row still prints `^F` for search although the key is Shift+F.
