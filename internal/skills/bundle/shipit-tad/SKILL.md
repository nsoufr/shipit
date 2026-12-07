---
name: shipit-tad
description: Verify a delivered Shipit change at a scheduled post-deploy window using the pinned plan and confirmed deployment evidence.
---

# Verify after deployment

Read the task, pinned post-deploy instructions, scheduled window, and deployment observation. Confirm the deployment ID, expected revision, environment, and relevant services against the accepted deployment probe evidence. An observed merge establishes PR state only. Record whether timing comes from deployment or the first confirmed observation.

Run the authorized checks for the assigned window. Record the actual observation time, inputs, command or query, expected and observed result, and evidence location. Preserve uncertainty about missing credentials, timeouts, environment drift, and partial results. A missed window requires the user's run, skip, or reschedule decision. Use the actual time for any later observation.

Report verified defects with reproducible evidence and links to the delivered task and deployment. Reconcile an existing linked defect before recording another. Send inconclusive results for a user decision and keep delivery distinct from monitoring. Use the Shipit JSON CLI for task evidence. Any rollback requires separate authorization.
