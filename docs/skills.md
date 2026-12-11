# Project skills

Each flow phase names its skills and their relative `SKILL.md` paths. An
accepted repository flow reads those files from its checkout. A named user
flow reads them relative to the directory containing `config.json`. The
default flow uses Shipit's embedded investigation, shaping, build, QA, shipping
and post-deploy verification skills. They report outcomes and move cards
through the CLI. Each authored file needs a matching
frontmatter `name`, a description and a Markdown body. A skill used in more
than one phase can share a name when its authored bytes are identical.

## Synchronize

Run these commands in a Git worktree:

```sh
shipit skills sync
shipit skills sync --target claude --keep-conflicts
shipit --json skills sync --target codex
```

Shipit installs into the repository's main worktree, even when invoked from
a linked worktree. For a bare repository, the first linked checkout serves as
the project worktree. `init` uses the same installer. Shipit also installs skills
when it prepares an owned worktree. Codex loads project skills from
`.agents/skills/<name>/SKILL.md` and Claude Code from
`.claude/skills/<name>/SKILL.md`. See the [Codex documentation](https://learn.chatgpt.com/docs/build-skills) and [Claude Code documentation](https://code.claude.com/docs/en/skills).

The installed copies are untracked. Shipit verifies the destination with Git
and adds specific directory entries to the shared local `info/exclude` file.
Git-tracked paths are preserved. An exact authored skill already in a
harness's project directory can run in place. Keep other source files in a
separate directory when
you version them in the repository. A repository flow and its referenced
bytes must be accepted through `shipit flow accept` before installation.
Default and named user flows can be synchronized in an unregistered checkout.

Both harnesses are tried by default. Repeat `--target codex|claude` to choose
targets. `--codex-executable` and `--claude-executable` override local
discovery. Probes check the harness executable and version without running
models. Automatic copies in owned worktrees require no executable probes.
Human and JSON results report each target, the outcome of each skill and any
backup path. A target that needs attention returns a partial result with
exit status 1. Rerunning sync is safe.

## Updates and conflicts

An intact Shipit copy is updated automatically after its prior bytes are
backed up. A receipt identifies the exact installed bytes. Edits, unmanaged
entries, unrecognized entries and duplicate project skill names require
consent. On an interactive terminal, `r` replaces, `k` keeps, `ra` replaces all,
`ka` keeps all, and Enter keeps. `--replace-conflicts` and `--keep-conflicts`
make these choices for noninteractive sync. Without a choice, the existing
files are preserved and the conflict is reported.

Replacement backs up the entire conflicting entry, including companions
and any links, before publishing the new skill. Backups go in
`skill-backups` in the Shipit data directory, or in the directory supplied
with `--skill-backup-dir`. A kept conflict counts as synchronized and is
remembered while both the conflict and its source skill remain unchanged.
Automatic worktree setup preserves conflicts. A changed installed copy or
an extra file in an owned worktree still blocks automatic worktree cleanup.

The board can dispatch an intact current copy by name. When the selected
harness lacks that copy in the launch worktree, the review says `sent inline`
and dispatch includes the full authored `SKILL.md` text. Repository source
files must match the current acceptance before dispatch.

## Retire earlier user-wide copies

Earlier Shipit versions installed five entries named `shipit-investigate`,
`shipit-shape`, `shipit-delegate`, `shipit-qa` and `shipit-tad`. After syncing a
project, review those exact entries under `~/.agents/skills` and the Claude
Code `skills` directory (usually `~/.claude/skills`, or below your
`CLAUDE_CONFIG_DIR`). Also check any former Codex `CODEX_HOME/skills`,
Claude `commands` or explicitly configured legacy directories you used.

For each entry, verify the Shipit receipt at the end of `SKILL.md` or confirm
its origin from your earlier installation records. Move only those
verified Shipit entries to a private backup directory outside harness
discovery roots. Keep unrelated skills, commands and any custom entries
you still want. This also avoids personal copies shadowing project skills.
