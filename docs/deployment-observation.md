# Deployment observation

> Historical reference. It describes records written by Shipit before project
> flows. No published release has this behavior or its setup commands.
> Use `shipit project probe-history [RUN_ID]` to inspect an archived probe.
> For current setup and actions, see [project flows](flows.md) and the
> [six-phase example](../examples/six-phase/README.md).

An enabled local project with an accepted deployment probe can observe tracked pull requests after authenticated SCM confirms the actual merge revision. Review and accept the script with `shipit project probe`. The script runs with the daemon user's permissions and can reach local files and network services. Review the exact bytes and the commands they invoke before accepting.

The daemon writes the accepted bytes in a private scratch directory and runs them with `/bin/sh` from that directory. It passes through `HOME`, `PATH`, `LANG`, `LC_ALL` and explicitly scoped `SHIPIT_DELIVERY_*` variables from the daemon environment. Read-only provider access can use those scoped variables or the provider's usual user configuration. The daemon omits the build SCM token environment variable. It retains validated structured evidence and error categories. Keep credentials out of all probe output.

The input is one JSON object with `repository` (provider, string ID and full name), `pull_request` (string ID and numeric number), `expected_merged_revision`, `services` and `environments`. Output must be one JSON object within 16 KiB with `state` of pending, deployed, failed or unknown. A confirmed deployment requires a stable `deployment_id`, the actual full `deployed_revision` and nonempty `evidence` references. Supply `deployed_at` in RFC3339 when the provider gives the actual time. Shipit preserves the first confirmation separately and uses it as the identified time source when the actual time is missing.

For a single configured service and environment, complete top-level evidence may cover that scope. For larger scopes, `targets` accounts for every listed service and environment pair. Each target has `service`, `environment`, `state`, `deployed_revision` and `evidence`. A pair absent from the actual delivery topology may use `not_applicable` with supporting evidence and no revision. Every scoped service and environment must have at least one applicable confirmed pair. An unverified relationship between a later revision and the expected merge remains unknown. Keep the actual revision in the probe output.

An investigation may include `gap_requirements` in the candidate and probe input. Each requirement binds the exact `gap` text to its one-based `index` in the accepted `gaps` array. Use `kind: runtime_untested` when only live execution or access remains untested and complete runtime evidence can verify the accepted scope. Use `kind: required_target` with a specific `service` and `environment` when a particular rollout needs confirmation. A required target can extend the baseline scope. Provide a `gap_resolutions` entry with its `index`, `service`, `environment`, actual `deployed_revision`, and nonempty `evidence`. Every required target must match the expected full revision. Each required gap needs exactly one entry. Top-level evidence can still establish a single baseline target.

Gaps without a matching classification leave delivery unknown. Existing accepted candidates with free-text gaps retain their script bytes, acceptance, and history. Investigate and accept a new candidate with explicit classifications to establish delivery. The human and JSON probe review expose the classifications and required targets alongside the exact candidate.

Active observations share project and global capacity with task execution and probe setup. The probe times out after 20 seconds. A positively stopped attempt can be polled again after delay. If the daemon cannot prove the process stopped, it preserves the claim and records an inbox item for operator investigation. A private process group provides stop evidence for the observed process and descendants that remain in that group. A probe must keep its commands in that group and wait for them. The daemon probes the group for up to five seconds after the probe exits before preserving the claim.

`shipit task get` and `shipit task list` show current delivery separately from workflow state. A parent completes when every child in its implementation graph has current delivery proof. A parent's completion carries no deployment ID. A confirmed deployment can be referenced by multiple distinct task receipts.
