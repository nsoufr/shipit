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

Automatic preliminary investigation for enabled local projects uses the `investigate` route. An omitted model selects the configured harness's native default. The daemon checks the provider's batch and native resume interfaces using its own `PATH`. The executable and skill directory overrides on `shipit init` apply to that command's skill discovery and installation. [Project execution and investigation](project-execution.md#preliminary-investigation).

Project discovery runs Git on the supplied worktree directory. A project key is the lowercase SHA-256 digest of the canonical absolute path to Git's common directory. The main checkout and all linked worktrees resolve to the same key. A separate clone has its own key. Moving the common directory changes the key, so a moved repository needs to be associated with its configuration again.
