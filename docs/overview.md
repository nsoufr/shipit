# Overview

Run `shipit overview` in a foreground terminal. Shipit opens the registered project for the current Git worktree. Outside a registered worktree it shows the local project picker. Use `--project-id ID` or `--repo DIR` to open a specific project, and press `p` to switch projects at any time.

| Key | Action |
| --- | --- |
| Tab / Shift-Tab | Move through Backlog, Shaping, Build, QA, Ship and TAD |
| Left / Right | Move across status columns |
| Up / Down | Select cards in the current column or projects in the picker |
| Enter | Open the selected project or task details |
| i | Open the project inbox |
| Page Up / Page Down | Browse the previous or next range of records |
| r | Refresh immediately |
| q / Ctrl-C | Exit |

Columns and cards scroll into view as you move. The board refreshes in the background and keeps the selected task by its ID when it remains on the page. Each page scans a bounded range of task IDs. A sparse page can have no cards for the current phase while later pages still contain tasks.

The Ship tab displays confirmed deliveries in Complete, including external PRs and aggregates whose workflow positions are recorded independently. A current, confirmed delivery with a matching monitoring schedule also has an independent TAD card. Its column reflects the current monitoring windows, with the next recorded window intent, latest result, and setup or outcome gaps shown for the selected card. An exclamation point marks cards with a setup or execution gap or skipped, failed or incomplete windows. Monitoring does not contribute another delivery to throughput.

Metrics cover the preceding seven days through the most recent UTC minute boundary. They report implementation, parent and external PR deliveries separately. Deployment counts use unique deployment identities. TAD coverage is covered windows out of eligible due windows. Lag, evidence gaps, unavailable metrics and stale data are shown explicitly. The board keeps its last successful page visible when the daemon disconnects and refreshes when it returns.

The dashboard reads the local daemon for both tracking backends. Viewing or navigating it does not change workflow, require provider access, or start a harness. Inbox entries are also available through `shipit inbox`. Overview is interactive and requires terminal input and output. Other Shipit commands continue to provide structured JSON.

## Details and evidence

Press Enter on a card to open the task’s canonical record. Tab and Shift-Tab
move between Summary, Comments, Artifacts, Decisions, Monitoring and Native
within details. Esc returns to the prior view. Arrows move selection or scroll,
Page Up and Page Down browse evidence pages, and r reloads the current page.
Use v on an artifact to browse its versions and Enter to preview an exact
version. The preview verifies artifacts up to 32 KiB and renders terminal-safe
text. Larger artifacts show their recorded size and digest. Export their exact
version with `shipit task artifact export`.

Summary shows task relationships, released plan and PR revision alongside
delivery evidence and its time source. Artifacts and linked inbox entries keep
QA reports, findings and verification gaps available by version. Monitoring
shows its own schedule, window decisions, attempts and evidence gaps. If a
source QA report is linked, press e to preview its exact version.

## Inbox and decisions

Press i on the board to open the project inbox. Use arrows and Enter to inspect
an entry, t to open its task, and Enter on a selected evidence reference to
preview that version. If refresh removes the selected item, use the arrows to
select another item. Press a to open the action menu. Choose an action with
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
- Summary offers **Request repair**, **Return to shaping** and **Stop** when
  the canonical task state permits. External review tasks have no implementation
  repair or return-to-shaping action.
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
