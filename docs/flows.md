# Project flows

A flow lists phases in board order and names the phase that counts as done. Shipit assigns new cards to the first phase with status `queued`. The six statuses are `queued`, `running`, `waiting_for_user`, `blocked`, `failed`, and `complete`.

## Choose a flow

Existing projects without a selection use the built-in `default` flow. Its phases are Backlog, Shaping, Build, QA, Ship, and TAD, with Ship as the done phase. Existing task records, decisions, deliveries, deployments, and monitoring evidence keep their original identities and timestamps. Flow autopilot is off for this migration. The existing execution control and legacy workflow continue to govern legacy cards.

Define reusable flows in Shipit's `config.json` and select one in the registered project's existing entry. The key below represents the repository's project ID.

```json
{
  "version": 1,
  "flows": {
    "review": {
      "phases": [
        {
          "name": "intake",
          "skills": {"inspect": "skills/inspect/SKILL.md"},
          "autopilot": {
            "skill": "inspect",
            "harness": "codex",
            "default": "off"
          }
        },
        {
          "name": "verify",
          "worktree": "main",
          "watchers": [
            {
              "script": "./watch-review",
              "args": ["$task_id"],
              "interval": "5m",
              "timeout": "30s",
              "statuses": ["waiting_for_user"]
            }
          ]
        }
      ],
      "done": "verify"
    }
  },
  "projects": {
    "<registered project ID>": {"flow": "review"}
  }
}
```

Flow, phase, and skill names start with a lowercase ASCII letter and use at most 32 letters, digits, underscores, or hyphens. `default` names the built-in flow and `overview` is reserved for the board tab. A definition has one to 32 uniquely named phases. Each phase can name up to 16 skills and 16 watchers. A skill points to a `SKILL.md` file. The worktree mode defaults to `isolated` and can be set to `main`. An autopilot names a skill of its phase and the `codex` or `claude-code` harness. Concurrency defaults to one, initial state defaults to off, and `script` can name a supervised script. A watcher requires a script and a positive Go duration for its interval, and can also specify arguments, a positive timeout, and a status filter.

Paths use relative names and resolve within their source directory. For user flows this is the directory containing `config.json`. For repository flows it is the verified registered worktree. Each file is limited to 1 MiB and the complete review to 8 MiB. JSON field names are case sensitive. Unknown fields, duplicate JSON members, and explicit nulls are rejected.

## Review a repository flow

Place just the definition object (the object containing `phases` and `done`) in `shipit.flow.json` at the root of the repository's main worktree. Run these commands from a checkout of the registered repository or supply `--repo DIR` or `--project-id ID`.

```console
shipit flow show
shipit --json flow validate
shipit flow accept --digest <repository-digest>
```

`show` displays the effective flow and the current repository candidate. `validate` checks the candidate and its referenced files, or the selected user flow when there is no candidate. `accept` checks that the reviewed digest still matches before recording the full SHA-256 manifest in the daemon's store. All three commands accept the global `--json` option. JSON exposes the candidate as `repository`, the current acceptance as `accepted_digest`, and phases waiting for reacceptance as `paused_phases`. User flows require no acceptance. Before the first repository acceptance the user or default flow still applies.

After acceptance, the repository definition takes precedence. If a referenced file changes, Shipit persists a pause for the phases that reference it. An edited phase declaration pauses that phase. Changes to phase order, phase membership, the done phase or the raw definition without an identifiable phase change require a full review. An unavailable or malformed flow file also requires a full review. The daemon checks accepted repositories in the background and inspects the current files when a user runs a flow command. It retains the last accepted layout and creates one inbox notice per pause episode. Restoring the prior bytes still requires explicit acceptance to clear a recorded pause. Only `flow accept` grants acceptance, independently of reading or resolving the notice.

The board adds tabs in flow order. In a custom flow, cards from earlier phase layouts remain visible in Overview with their recorded phase. Legacy history remains accessible from the task details and CLI. Task 49 stores declarations and trust decisions. Flow skill installation, free card moves, per-phase autopilot, supervised scripts, and watchers arrive in subsequent tasks.
