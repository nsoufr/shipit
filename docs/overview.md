# Overview

Run `shipit overview` in a foreground terminal. Shipit opens the registered project for the current Git worktree. Outside a registered worktree it shows the local project picker. Use `--project-id ID` or `--repo DIR` to open a specific project, and press `p` to switch projects at any time.

| Key | Action |
| --- | --- |
| Tab / Shift-Tab | Move through Backlog, Shaping, Build, QA, Ship and TAD |
| Left / Right | Move across status columns |
| Up / Down | Select cards in the current column or projects in the picker |
| Enter | Open the selected project in the picker |
| Page Up / Page Down | Browse the previous or next range of records |
| r | Refresh immediately |
| q / Ctrl-C | Exit |

Columns and cards scroll into view as you move. The board refreshes in the background and keeps the selected task by its ID when it remains on the page. Each page scans a bounded range of task IDs. A sparse page can have no cards for the current phase while later pages still contain tasks.

The Ship tab displays confirmed deliveries in Complete, including external PRs and aggregates whose workflow positions are recorded independently. A current, confirmed delivery with a matching monitoring schedule also has an independent TAD card. Its column reflects the current monitoring windows, with the next recorded window intent, latest result, and setup or outcome gaps shown for the selected card. An exclamation point marks cards with a setup or execution gap or skipped, failed or incomplete windows. Monitoring does not contribute another delivery to throughput.

Metrics cover the preceding seven days through the most recent UTC minute boundary. They report implementation, parent and external PR deliveries separately. Deployment counts use unique deployment identities. TAD coverage is covered windows out of eligible due windows. Lag, evidence gaps, unavailable metrics and stale data are shown explicitly. The board keeps its last successful page visible when the daemon disconnects and refreshes when it returns.

The dashboard reads the local daemon for both tracking backends. Viewing or navigating it does not change workflow, require provider access, or start a harness. Inbox entries are available through the separate `shipit inbox` command. Overview is interactive and requires terminal input and output. Other Shipit commands continue to provide structured JSON.
