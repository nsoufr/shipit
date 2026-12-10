# Personal skills

Shipit embeds one versioned bundle containing investigation, shaping, build,
QA, and post-deploy verification guidance. Its manifest lists the SHA-256 of
each authored `SKILL.md`. Update the manifest and increment its version when
publishing a changed bundle. Keep previous version and digest entries so
existing intact installations can be recognized during upgrades.

## Synchronize

`shipit skills sync` installs or updates the bundle in personal Codex and
Claude skills with the same installer as `shipit init`, without registering a
repository or contacting the daemon:

```sh
shipit skills sync
shipit skills sync --target claude
shipit --json skills sync --target codex --codex-skills-dir DIR --codex-legacy-dir DIR
```

`--target codex|claude` repeats to choose targets; without it both are
tried. `--skill-backup-dir` defaults to `skill-backups` in the Shipit data
directory. `--codex-executable`, `--claude-executable` and the paired
`--codex-skills-dir`/`--codex-legacy-dir` and
`--claude-skills-dir`/`--claude-legacy-dir` override discovery as in init.
The human result lists each target with its harness version and bundle
version, then each skill as `installed`, `updated`, `unchanged`, `conflict`,
`failed` or `uncertain`, with conflict and backup paths; `--json` returns the
same target results. When any requested target is not `complete` the result
is `partial`, it is written to standard error with the `skills_sync` problem,
and the exit status is 1. Invalid targets or overrides exit 2 with
`skills_options`. Rerunning is safe and reports unchanged skills.

The overview does not need the skills installed. When the harness lacks the
intact current version of a phase skill, dispatch sends the bundled text
inline instead; see [Overview](overview.md).

## Discovery

The installer API tries Codex and Claude Code by default. It uses their
bounded local version and help probes. The results describe the supported
local executables and personal files. The probes do not verify account
access or run models.

- Codex installs in `$HOME/.agents/skills`. It also inspects the deprecated
  `$CODEX_HOME/skills` root, which defaults to `$HOME/.codex/skills`.
  Personal Codex discovery includes nested skills and resolves directory
  links. Shipit reports the path and blocks the target when it cannot
  establish a personal skill's identity, including files exceeding the
  128 KiB discovery limit or frontmatter it cannot parse. [Codex skill locations](https://learn.chatgpt.com/docs/build-skills)
  [Codex 0.174.0 personal roots](https://github.com/openai/codex/blob/rust-v0.174.0/codex-rs/ext/skills/src/host_roots.rs)
  [Codex 0.174.0 loader](https://github.com/openai/codex/blob/rust-v0.174.0/codex-rs/ext/skills/src/loader/host.rs)
- Claude Code installs in `$CLAUDE_CONFIG_DIR/skills`, defaulting to
  `$HOME/.claude/skills`. It checks the direct skill entrypoints and
  unqualified legacy commands in the corresponding `commands` directory.
  Namespaced commands and skill support files can coexist with the bundle.
  [Claude Code personal directories](https://code.claude.com/docs/en/claude-directory)
  [Claude Code skills and legacy commands](https://code.claude.com/docs/en/skills)

Claude Code installation supports Claude Code 2.x at or after 2.1.337,
validated by capability probes. `--version` must be exactly
`X.Y.Z (Claude Code)` without leading zeros. Older releases, another major
and unrecognized output leave the target `unavailable`, with the release
found and the range required. The help probe must still advertise the print,
stream, permission and model settings options. The result reports the
detected version. Execution and native resume share this rule; see
[Harness execution](harness-execution.md).

Supply a trusted absolute backup directory in Shipit data and keep it separate
from the configured harness roots. Explicit executable and personal root
overrides are available to callers. Roots must be disjoint, with the exception
of an identical canonical and deprecated Codex path. Write locations must
use real, safely owned directories. The installer reports matching legacy
entries for user resolution and preserves both existing copies if already
present. Repository, system, enterprise, and plugin skill discovery is
outside this personal installation API.

## Updates and interruption

The final Markdown comment records the installed version and digest. The
installer verifies the exact bytes against a known bundled identity. It
preserves local changes, unknown versions, and unrelated files. Companion
paths are included in the result where the skill directory was inspected.
Keep a locally customized skill with its associated files, or move it out of
active discovery before requesting the bundled version.

An update first writes and syncs a private backup of the prior file. The
reported backup path is under the Shipit backup directory. The installer
stages and syncs the new file before publishing it. It serializes Shipit
writers for the same personal destination and rechecks prior bytes at
replacement. Concurrent editors operating as the same OS user are outside
that lock. Avoid editing a skill during installation.

After a failure, inspect the reported destination and any backup before
retrying. An interrupted initial publish can leave an empty skill directory
or a hidden staging file. Inspect those paths before removing any residue.
An update interrupted after publication is reconciled on the next run by
checking the installed bytes. A post-publication cleanup or sync failure
returns `uncertain` and keeps the backup. The installer does not remove
files from an earlier attempt or silently adopt an unowned directory.
