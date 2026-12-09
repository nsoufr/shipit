# Overview

Run `shipit overview` in a foreground terminal. Shipit opens the registered project for the current Git worktree. Outside a registered worktree it shows the local project picker. Use `--project-id ID` or `--repo DIR` to open a specific project, and press `p` to switch projects at any time.

| Key | Action |
| --- | --- |
| Tab / Shift-Tab | Move through Backlog, Shaping, Build, QA, Ship and TAD |
| Up / Down | Move through every card and collapsed status on the page, or through projects in the picker |
| Left / Right | Jump to the previous or next status |
| Space | Collapse or expand the selected status |
| Enter | Open the selected project or task details, or expand a collapsed status |
| i | Open the project inbox |
| m | Expand or collapse the metrics row |
| Page Up / Page Down | Browse the previous or next range of records |
| p / Esc | Choose another project |
| r | Refresh immediately |
| ? | Show or hide the keys for the current view |
| q / Ctrl-C | Exit |

The header names the project and shows the page and connection state on the right: `p1 ›` when later pages exist, `‹ p2 ›` in the middle and `‹ p3` on the last page, followed by `● live · as of` the snapshot time in UTC. When the daemon disconnects the header shows `✕ daemon disconnected · stale since` the last snapshot time and the stale board stays visible. Each phase tab shows how many cards that phase displays across every page of the project. The daemon counts them in the same read as the page, up to 2,000 tasks. Larger projects, older daemons and incomplete count reads show tabs without numbers rather than estimates. The snapshot reply carries the counts in an optional `phase_counts` member. Current clients accept replies without it. Older clients reject unknown reply members, so upgrade the CLI and daemon together.

The board is one full-width list under the phase tabs. Each status with cards on the current page has a header with its glyph, name and count on that page: ◆ Waiting for user, ✕ Failed, ■ Blocked, ◐ Running, ○ Queued and ✓ Complete, in that order, so the statuses that need someone to act come first. Statuses without cards on the page are not drawn. The order is for display only and does not change task status. The board opens with the first card in this order selected. The selected card is shown in reverse video across the row, and its status header is highlighted. Each card shows its title and the first eight characters of its task ID, and an exclamation point beside a card marks attention. The list scrolls to keep the selected card visible. Space collapses the status of the selected card to its header, marked ▸ after the count, and selects that header. Up, Down, Left and Right stop on a collapsed header instead of its cards, and the strip names the status and how many cards it hides. Space or Enter on the header expands it and selects its first card. Collapsed statuses stay collapsed on every phase and page until the overview exits. When a refresh moves the selected card into a collapsed status, the selection moves to that header. The strip at the bottom shows the selected card’s short task ID, revision, status and summary. The board refreshes in the background and keeps the selected task by its ID when it remains on the page. Each page scans a bounded range of task IDs. A sparse page can have no cards for the current phase while later pages still contain tasks.

The overview uses bold, faint and reverse text with the terminal’s own ANSI colours. With `NO_COLOR` set it keeps the attributes and drops colour, and output that is not a terminal is plain text.

The Ship tab displays confirmed deliveries in Complete, including external PRs and aggregates whose workflow positions are recorded independently. A current, confirmed delivery with a matching monitoring schedule also has an independent TAD card. Its status reflects the current monitoring windows, with the next recorded window intent, latest result, and setup or outcome gaps shown for the selected card. An exclamation point marks cards with a setup or execution gap or skipped, failed or incomplete windows. Monitoring does not contribute another delivery to throughput.

Metrics cover the preceding seven days through the most recent UTC minute boundary. The collapsed row shows deliveries as implementation·parent·external PR, WIP, TAD coverage and a gap marker; press m for the labelled populations, deployments and the metric window. They report implementation, parent and external PR deliveries separately. Deployment counts use unique deployment identities. TAD coverage is covered windows out of eligible due windows. Lag, evidence gaps, unavailable metrics and stale data are shown explicitly. The board keeps its last successful page visible when the daemon disconnects and refreshes when it returns.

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

Summary opens with the task ID and revision, its phase, its status with the
board’s glyph and name, and its project. The project row shows the board name
and the first eight characters of the project ID, or only the short ID when
the board belongs to another project. When the task is in Shaping, waiting for
the user, not stopped, not an external review, and its verified relationship
graph has no children, a Next row points to the release path: open Artifacts,
preview the plan with Enter and press a. This is the same condition that lets
a plan preview offer Release, and the row records no decision. The original
report and, when it changed, the current description follow. Below them,
Relationships, Release and Delivery each start after a blank line with a bold
heading and a faint rule to the edge, like the board’s status headers.
Relationships show the first eight characters of the graph revision. Without a
parent, children, dependencies or dependents they collapse to `none · graph`
and the short revision. Release shows `none` without a linked PR and
`none released` without a released plan. Head generation, decision and Build
decision numbers appear only when they are recorded. The Release confirmation
keeps the full graph revision in its subject. Delivery shows the delivery
evidence and its time source.

Reports, descriptions, comments, artifact previews and inbox messages and
hints wrap at word boundaries within 100 columns, and break a word only when it
is longer than a line. IDs, revisions and decision subjects keep exact wrapping
at the full terminal width. Artifacts and linked inbox entries keep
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
