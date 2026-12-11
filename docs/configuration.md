# Shipit configuration

The [command-line documentation](cli.md) lists the directory flags and runtime path precedence.

Shipit resolves the configuration directory and data directory independently.

| Priority | Configuration directory | Data directory |
| --- | --- | --- |
| 1 | Explicit configuration directory passed by the caller | Explicit data directory passed by the caller |
| 2 | `SHIPIT_CONFIG_DIR` | `SHIPIT_DATA_DIR` |
| 3 | `$XDG_CONFIG_HOME/shipit` | `$XDG_DATA_HOME/shipit` |
| 4 | `~/.config/shipit` | `~/.local/share/shipit` |

Explicit directories and Shipit environment overrides can be relative to the working directory. Relative XDG values are ignored. Symbolic links and `..` components are resolved in filesystem order. Shipit reads `config.json` in the configuration directory and follows a symbolic link to its target. Path resolution and loading are read-only. Repository onboarding publishes configuration through the daemon. The writer serializes Shipit updates, stages the complete versioned document, and refuses to replace a symlink or foreign file. Initializing an existing project preserves unspecified routes and settings.

The optional top-level `flows` object contains reusable named definitions. A
project can select one with `projects.<project ID>.flow`. The built-in
`default` selection and repository precedence are documented in
[project flows](flows.md).

A missing configuration uses the local tracking backend, 20 executing tasks per project, and no global execution limit. A broken symbolic link in the configuration path causes a read error. A configuration file is a regular file up to 1 MiB and must declare `"version": 1`. A `global_concurrency` of zero means unlimited. Project concurrency values must be positive integers.

```json
{
  "version": 1,
  "backend": "local",
  "project_concurrency": 20,
  "global_concurrency": 0,
  "roles": {
    "investigate": {"harness": "codex", "model": "example-model"},
    "build": {"harness": "codex", "model": "example-model"},
    "qa": {"harness": "claude-code"}
  },
  "projects": {
    "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef": {
      "backend": "todoist",
      "concurrency": 6,
      "roles": {
        "build": {"harness": "claude-code"}
      }
    }
  }
}
```

A project can override its tracking backend (`local` or `todoist`), its concurrency, and any role. Each role override specifies the full route. An omitted or empty model uses the chosen harness's default. Omitted project roles inherit the global route for that role. JSON keys are case-sensitive. Unknown or duplicate keys and `null` values are rejected.

## Quota warning

`quota_warning_percent` is the harness quota use, in percent, at which the overview's collapsed metrics show a warning row for that harness. It is a whole number from 1 to 100 and defaults to 80. A window is at the threshold when its reported percentage, rounded down, reaches it: with 80, a window at 79.9% does not warn and one at 80% does. It is set in `config.json` only; no command changes it, and onboarding preserves it.

```json
{"version": 1, "quota_warning_percent": 90}
```

## Launch settings

A project's `launch` object sets how the [overview](overview.md#launch-settings) starts its Claude and Codex sessions: every dispatch kind (phase skill, skill sent inline, custom prompt) and every conversation resume. Each harness key (`claude-code` or `codex`) has an optional `default` profile and optional per-phase overrides under `phases` (`backlog`, `shaping`, `build`, `qa`, `ship`, `tad`).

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
| `sandbox` | not accepted | `-s`: `read-only`, `workspace-write` |
| `approval` | not accepted | `-a`: `on-request`, `never` |
| `add_dirs` | `--add-dir=DIR` for each | `--add-dir DIR` for each |

Permission is harness-specific rather than a common vocabulary, because Claude's permission modes and Codex's sandbox and approval policy do not map onto each other without loss. Shipit refuses `bypassPermissions` and `danger-full-access` outright; there is no opt-in, because a session the overview starts must keep the harness's own safeguards. A model is plain text that does not start with `-`, up to 200 bytes. Extra directories are clean absolute paths, at most 16 per profile, without duplicates; each must be an existing directory when a session starts, or the launch is refused and names it.

Each field resolves on its own: the phase override, else the harness's project default. A model that neither sets comes from the route of the phase's role (`investigate` for Backlog, `shape` for Shaping, `build`, `qa`) when that route names the same harness. Anything still unset passes nothing and leaves the harness's own default. A phase override's `add_dirs` replaces the default's list.

`shipit project launch get|set|unset` reads and changes these settings for a registered project without the daemon, with the same locked, staged publication as onboarding; see the [command-line documentation](cli.md#launch-settings). A configuration with invalid launch settings is rejected as a whole, like any other invalid field. The overview reads the configuration when it opens.

## Investigation

Automatic preliminary investigation for enabled local projects uses the `investigate` route. An omitted model selects the configured harness's native default. The daemon checks the provider's batch and native resume interfaces using its own `PATH`. The executable and skill directory overrides on `shipit init` apply to that command's skill discovery and installation. [Project execution and investigation](project-execution.md#preliminary-investigation).

## Project keys

Project discovery runs Git on the supplied worktree directory. A project key is the lowercase SHA-256 digest of the canonical absolute path to Git's common directory. The main checkout and all linked worktrees resolve to the same key. A separate clone has its own key. Moving the common directory changes the key, so a moved repository needs to be associated with its configuration again.
