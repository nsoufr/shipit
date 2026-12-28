# Shipit configuration

Shipit reads `config.json` in its configuration directory. Without the file it
uses local tracking and the built-in flow.

```json
{
  "version": 1,
  "backend": "local",
  "roles": {
    "investigate": {"harness": "codex", "model": "example-model"},
    "build": {"harness": "codex", "model": "example-model"},
    "qa": {"harness": "claude-code"}
  },
  "projects": {
    "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef": {
      "flow": "default",
      "roles": {
        "build": {"harness": "claude-code"}
      }
    }
  }
}
```

| Field | Meaning |
| --- | --- |
| `version` | Required, `1` |
| `backend` | Tracking backend, `local` (default) or `todoist`. Todoist also needs a [verified binding](todoist-tracking.md#activate-a-project) |
| `roles` | Harness (`codex` or `claude-code`) and optional model for each role. Without a model, the harness uses its default |
| `flows` | Named flow definitions. See [project flows](flows.md#choose-a-flow) |
| `quota_warning_percent` | See [quota warning](#quota-warning) |
| `projects.<project ID>` | Overrides for one project: `backend`, `flow`, `roles` and [`launch`](#launch-settings) |

A project's role replaces the whole route of that role; roles it does not name
come from the global ones. Concurrency is set in each
[phase's autopilot](flows.md#run-a-phase-on-autopilot). The concurrency fields
of older configurations remain valid.

The file is a regular file of up to 1 MiB, or a symbolic link to one. Keys are
case-sensitive. Unknown or duplicate keys and `null` are rejected. A broken
symbolic link is an error.

`shipit init` and `shipit project launch` also write this file. They lock it,
replace it atomically and keep what you did not name. They refuse to replace a
symbolic link or a file that is not yours.

## Directories

| Priority | Configuration directory | Data directory |
| --- | --- | --- |
| 1 | `--config-dir` | `--data-dir` |
| 2 | `SHIPIT_CONFIG_DIR` | `SHIPIT_DATA_DIR` |
| 3 | `$XDG_CONFIG_HOME/shipit` | `$XDG_DATA_HOME/shipit` |
| 4 | `~/.config/shipit` | `~/.local/share/shipit` |

The two resolve independently. Options and Shipit variables can be relative to
the working directory. Relative XDG values are ignored. Symbolic links and `..`
are resolved in filesystem order. For the runtime directory, see
[daemon and directories](cli.md#daemon-and-directories).

## Quota warning

`quota_warning_percent` is the harness quota use at which the overview shows a
warning for that harness. It is a whole number from 1 to 100, 80 by default. A
reported percentage is rounded down first: with 80, 79.9% does not warn and 80%
does. Set it in `config.json`; no command changes it.

```json
{"version": 1, "quota_warning_percent": 90}
```

## Launch settings

A project's `launch` object sets the model, effort, permission and extra
directories of its Claude and Codex sessions: the ones you start or resume from
the [overview](overview.md#launch-settings), and the runs of phase autopilots.

```sh
shipit project launch set --harness claude --model opus --permission plan
```

See the [commands](cli.md#launch-settings). In the file, each harness has an
optional `default` profile and optional overrides under `phases`, for the
phases `backlog`, `shaping`, `build`, `qa`, `ship` and `tad`. Phases with other
names use the default profile.

```json
"launch": {
  "claude-code": {
    "default": {"model": "opus", "effort": "high", "permission": "plan", "add_dirs": ["/home/me/dev/shared-docs"]},
    "phases": {"build": {"permission": "acceptEdits"}}
  },
  "codex": {
    "default": {"sandbox": "workspace-write", "approval": "on-request"},
    "phases": {"qa": {"model": "example-model", "effort": "high", "sandbox": "read-only"}}
  }
}
```

| Field | Claude Code | Codex |
| --- | --- | --- |
| `model` | `--model MODEL` | `-m MODEL` |
| `effort` | `--effort`: `low`, `medium`, `high`, `xhigh`, `max` | `-c model_reasoning_effort="…"`: `none`, `minimal`, `low`, `medium`, `high`, `xhigh` |
| `permission` | `--permission-mode`: `manual`, `acceptEdits`, `auto`, `dontAsk`, `plan` | not accepted |
| `sandbox` | not accepted | `--sandbox`: `read-only`, `workspace-write`, `danger-full-access` |
| `approval` | not accepted | `-a`: `on-request`, `never` |
| `add_dirs` | `--add-dir=DIR` for each | `--add-dir DIR` for each |
| `allow_shipit_cli` | Preapproves the scoped Shipit commands of [unattended runs](flows.md#flow-control-unattended-execution-and-recovery). Only in the file | not accepted |
| `shipit_mcp` | Registers the [card tools](mcp.md) with `--mcp-config=…`. Only in the file | Registers them with `-c mcp_servers.shipit.…` |

- Shipit refuses Claude Code's `bypassPermissions`.
- Codex `danger-full-access` runs without the sandbox, with your full authority.
  Set it explicitly for a project or phase. Text output calls it `full access`.
- A model is plain text of up to 200 bytes that does not start with `-`.
- Extra directories are clean absolute paths, at most 16 per profile, without
  duplicates. If one does not exist when a session starts, the launch is refused
  and names it.
- Invalid launch settings reject the whole configuration.

Each field resolves on its own: the phase override, else the default. A model
that neither sets comes from the route of the phase's role, when that route names
the same harness: `investigate` for Backlog, `shape` for Shaping, `build` and
`qa`. Anything still unset leaves the harness's own default. A phase override's
`add_dirs` replaces the default's list.

The overview reads the configuration when it opens. Reopen it after a change.

## Project keys

A project key is the lowercase SHA-256 digest of the canonical absolute path of
Git's common directory. The main checkout and all linked worktrees share it; a
separate clone has its own. Moving the repository changes the key, so associate
it with its configuration again. `shipit init` and `shipit project list` show
the key.
