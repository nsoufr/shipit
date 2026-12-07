---
name: shipit-qa
description: Independently verify one Shipit-linked PR revision and report PASS, FINDINGS, or INCOMPLETE with reproducible evidence.
---

# Review the recorded PR head

Capture the task and PR IDs, full head and base revisions, and applicable requirements. Use the released plan for an internal change. Review in an isolated checkout at the recorded head and preserve contributor code.

For a contributor PR, derive intended behavior and post-deploy verification from the PR and linked context. Record the environment or service, check, and expected observation with their sources in the task's Shipit evidence as instructions for TAD. Record missing requirements and specific missing monitoring inputs for a user decision.

Run a fresh repository baseline and check the acceptance criteria. Independently examine correctness and security. Add API, background, or UI checks where changed behavior calls for them. Assign UI scenario planning and execution separately. Use configured routing and record a material gap when an explicitly selected model is unavailable.

For each finding record the trigger, expected and observed behavior, impact, location at the tested revision, and reproducible evidence. Distinguish verified defects from hypotheses and record missing checks. Inspect actual required provider check states and recheck the head before reporting.

Report FINDINGS for verified defects, INCOMPLETE for material verification gaps or stale evidence, and PASS only when required checks and reviews support the current head. Use Shipit JSON records for evidence and workflow outcomes. Leave failed or incomplete reviews for a user decision. Provider rules govern any approval.
