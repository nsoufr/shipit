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
shipit skills sync --keep-conflicts
shipit --json skills sync --target codex --codex-skills-dir DIR --codex-legacy-dir DIR
```

`--target codex|claude` repeats to choose targets; without it both are
tried. `--skill-backup-dir` defaults to `skill-backups` in the Shipit data
directory. `--codex-executable`, `--claude-executable` and the paired
`--codex-skills-dir`/`--codex-legacy-dir` and
`--claude-skills-dir`/`--claude-legacy-dir` override discovery as in init.
The human result lists each target with its harness version and bundle
version, then each skill as `installed`, `updated`, `unchanged`, `replaced`,
`kept`, `conflict`, `failed` or `uncertain`, with conflict, kept and backup
paths and the conflict reason; `--json` returns the same target results.
When any requested target is not `complete` the result is `partial`, it is
written to standard error with the `skills_sync` problem, and the exit
status is 1. Invalid targets or overrides exit 2 with `skills_options`; both
conflict flags together exit 2 with `invalid_arguments`. Rerunning is safe and reports unchanged skills.

## Conflicts

A conflict is an existing entry that would shadow or be overwritten by a
bundled skill:

- `edited`: a managed skill whose Shipit receipt no longer matches its bytes.
- `unmanaged`: a skill with the bundled name and no Shipit receipt.
- `unrecognized`: a destination Shipit cannot read as a skill, such as a
  directory without `SKILL.md`, a file, or a link.
- `legacy_duplicate`: another entry exposing the same name, such as a
  deprecated Codex skill, a Claude command, or a nested personal skill.

When standard input and output are terminals and `--json` is not set,
`skills sync` and `init` ask about each conflict in turn:

```text
codex skill shipit-qa conflicts with an edited managed skill.
  Bundled destination "/home/me/.agents/skills/shipit-qa/SKILL.md"
  Existing "/home/me/.agents/skills/shipit-qa"
Replacing backs up the existing entry first.
Replace it? r = replace, k = keep, ra = replace all, ka = keep all [k]:
```

Enter keeps. `ra` and `ka` answer the remaining questions of the run. Any
other answer asks again; end of input or an interrupt leaves the conflict
reported. `--replace-conflicts` and `--keep-conflicts` answer every conflict
without asking and cannot be combined. Without a terminal or a flag, or
with `--json`, conflicts are left unchanged and reported; the error message
names both flags.

Replace sets the entry aside under a hidden name in its own directory, checks
that its content still matches what was shown, and copies it to
`<backup-dir>/<target>-<skill>-<random>` with the same names, bytes,
permissions and link targets. Links are copied as links and never followed;
a directory below a link is not opened. The copy is read back and compared
before the original is removed, and the bundled skill is then published
with the usual staged write. If the content changed, the backup cannot be
made or verified, or the name is taken again, the entry is put back and the
skill is reported as `conflict` or `failed`. The result's `replaced` list
gives each replaced path, its reason and `backup_path`. Only explicit
consent replaces an unmanaged or unrecognized entry; each entry is replaced
at most once per run.

Keep leaves the entry unchanged and reports the skill as `kept` with
`kept_path` and `reason`. A kept skill counts as synchronized: the target is
`complete` and the exit status is 0 when nothing else failed. Shipit
remembers the choice in `kept-skills.json` in the backup directory, keyed by
harness, skill, path, bundle version and a SHA-256 over the entry's names,
permissions, bytes and link targets. Later runs report the same entry as
`kept` without asking, also without a terminal. Editing the entry, moving
it, or a new bundle version asks again; `--replace-conflicts` replaces it.
An entry larger than 4096 paths or 64 MiB, or containing special files,
cannot be fingerprinted: it can be kept for the run but the choice is not
remembered, and it cannot be replaced. Shipit asks while it holds the
target's writer lock, so a concurrent sync of the same target fails fast.
The overview still sends the bundled text inline for a kept skill, because
it is not the intact current bundled version.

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
installer verifies the exact bytes against a known bundled identity. Without
consent it preserves local changes, unknown versions, and unrelated files.
Companion paths are included in the result where the skill directory was
inspected. A replacement with consent backs up the whole skill directory,
companions included; see [Conflicts](#conflicts).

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
files from an earlier attempt or silently adopt an unowned directory. If a
replacement cannot remove the set-aside entry after its verified backup,
the skill is `failed`, the result names the backup and the hidden
`.shipit-replacing-*` path, and the bundled skill is not published.
