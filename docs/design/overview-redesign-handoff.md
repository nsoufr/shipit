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
- The canvas's other frames still show the earlier tab and strip design. They have not
  been redrawn.
