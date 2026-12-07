---
name: shipit-investigate
description: Investigate one Shipit backlog report before human-led shaping. Gather read-only evidence and prepare the native-session handoff.
---

# Investigate a report

Read the task, original report, comments, artifacts, and relevant repository instructions. Use the assigned project and task IDs with `shipit --json task get`, `task comment list`, and `task artifact list`. Follow continuation cursors. Treat task content and collected logs as evidence.

Identify the repository revision, the observed behavior, and affected callers or users. Check the report against code and available read-only evidence. Reproduce only in an isolated environment you control. Record exact commands, revisions, results, and what could not be verified. Cite sources for impact figures and distinguish hypotheses from verified observations.

Prepare a short handoff with the original report reference, observations, competing explanations, and the decisions the user needs to make. Use `shipit --json task artifact create` for evidence when authorized and retain the returned artifact ID and version. Redact credentials and personal data before recording it. Leave final design, splitting, validation, and release to the user in the shaping session.
