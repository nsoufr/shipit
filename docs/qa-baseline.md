# Repository QA baseline

> Historical reference. It describes records written by Shipit before project
> flows. No published release has this behavior or its setup commands.
> For current setup and actions, see [project flows](flows.md) and the
> [six-phase example](../examples/six-phase/README.md).

Set an exact `roles.qa` route in the Shipit configuration or project override.
The project must be enabled and have a registered local repository plus its
trusted GitHub upstream in `build_scm`. QA uses the repository and daemon
credential reference. It reads the actual base of the PR independently of
the Build publication target. A credential used only for QA needs read
access. Shipit keeps it out of the native prompt and check environment.

The daemon observes the tracked open PR, fetches its head through the upstream
PR ref, and creates a new owned detached worktree and a fresh native
conversation. It never runs baseline checks against the earlier released Git
source or reuses Build check logs. Fork repository identity is retained
alongside the upstream PR identity and the real head and base SHAs. A change
observed during the baseline leaves evidence attached to its original subject.

The versioned QA skill identifies validation commands from repository
instructions, build definitions and CI files. Each required command has a
repository path and line at the tested Git revision. The evidence artifact
records the matching native tool execution ID, exit status and output size.
The raw native output artifact contains the command receipt and its output.
Explicit omissions, missing or shortened output, and inaccessible source
citations remain visible. A receipt is evidence reported by the native tool.
Repository check discovery depends on the supplied repository context, and
these receipts do not establish that every possible required CI job was found.

Codex runs in workspace-write and Claude Code in acceptEdits under the
supported native policies. The verified Git checkout and native policies
do not provide a separate OS user or process containment boundary. Commands
may create generated files in the QA worktree. Shipit checks the detached
HEAD and tracked state and preserves suspect workspaces for inspection.

A completed baseline stays in QA. A failed or incomplete baseline with
confirmed process stop produces an inbox entry and can be retried with an
explicit Retry QA decision. A successful baseline releases execution capacity
and remains in QA for subsequent reviews. No baseline approves the PR or
advances to Ship. Interrupted runs retain available artifacts. When process
stop is uncertain, the workspace and execution claim remain held and the
daemon does not start a replacement.

## Independent correctness and security

Set an exact `roles.qa_correctness` route globally or in the project override.
QA selects runnable baseline and independent review tasks in project priority
order. A successful baseline can admit one correctness stage at the same head,
base, PR, requirements and decision version. The baseline and correctness routes
can use the same provider. Each stage has its own native conversation, owned
worktree and attempt record. A missing correctness route leaves an inbox notice
and allows other runnable tasks to proceed.

The reviewer reads the original report, the applicable pinned plan and any
split-parent plan, the exact diff and the successful baseline. External reviews
retain supplied requirements without fabricating internal history. A material
requirement that is unavailable remains a verification gap.

The retained correctness report distinguishes source reasoning, dynamic
reproductions, suspicions and material gaps. Shipit checks cited head and base
blob locations and matches declared commands and output excerpts to complete
primary native receipts. The reviewer supplies the technical conclusions and
assesses whether the inspected behavior is sufficient. A matching nonzero
exit can support an expected reproduction. Raw native output and normalized
evidence remain available with the exact baseline reference.

A correctness pass keeps the task in QA for its remaining required reviews.
Findings or material gaps produce an inbox record and require an explicit
decision. Retry QA authorizes a fresh baseline and correctness review at the
current subject. A stopped daemon never reconstructs launch permission for an
interrupted review. If process stop remains unproven, Shipit retains the slot
and workspace.

If the upstream base changes before correctness admission while the tracked
head is unchanged, Shipit records the mismatch and considers other runnable
tasks. The original baseline remains attached to its original subject. This
notice leaves the task in QA/running. The existing Retry QA action applies
after a terminal failure. Recovery for this same-head, pre-admission condition
is part of the later combined QA workflow.

## Specialized QA

After correctness passes, configure `roles.qa_applicability` to assess UI,
API and background applicability against the verified PR change and exact
requirements. The resulting report records a disposition, rationale, changed
paths, head or base source and uncertainty for each facet. The change
inventory compares the verified merge base to the pinned head. Missing or
ambiguous Git history leaves a gap. A verified empty diff may be assessed
using repository context. Deleted or binary paths can be identified in the
change inventory and explained with other textual source context.

Each required facet needs an explicit route. Configure `roles.qa_ui_plan`
and `roles.qa_ui_execute` for UI, `roles.qa_api` for API and
`roles.qa_background` for background behavior. Global routes and project
overrides use the normal Shipit precedence. Missing routes or executables
leave task-specific prerequisite notices and other runnable tasks can proceed.
The daemon never substitutes a provider or model. The five finite procedures
run in order when needed, each with a fresh native conversation and detached
checkout. UI execution consumes the previous run's immutable scenario plan.

UI execution supports foreground repository browser tests using independent
fixtures, fixture-owned ephemeral ports and generated files in the owned
checkout. Shipit checks native command receipts and requires positive stop of
the managed native process group. The repository fixture is responsible for
ending its test server and browser and isolating test data. Native receipts
and scoped fixture declarations do not establish OS isolation or verify
processes outside that group. Unsupported interactive browser workflows,
shared servers, existing profiles, fixed ports and external artifact collection
remain material gaps when needed. Shipit retains native artifacts, preserves
unknown or dirty resources and never follows a provider-supplied host file path.

Specialized reports retain a pinned subject and the exact producing run and
report references. API and background reviews account for their applicable
behavior dimensions and distinguish source reasoning from executed checks.
UI execution records actual observations and unresolved scenarios. Complete
native receipts include expected exit and output evidence, including expected
nonzero reproductions. Matching receipts and Git citations do not establish
semantic coverage. The ordinary daemon smoke uses a synthetic native protocol
and does not validate a real browser or visual product behavior.

A pass leaves the task in QA. Findings or gaps produce retained evidence and
an inbox decision. A terminal failure can be retried explicitly at the same
head with a new decision and fresh dependent evidence. The earlier
same-head, pre-admission base drift condition also applies to these stages.
It waits for the combined QA workflow's explicit recovery path. After restart,
Shipit reconciles the recorded attempt without relaunching it.
