# Project skills

Each phase of a [flow](flows.md) names its skills and their `SKILL.md` files.
Shipit installs them in the project so that Codex and Claude Code can load them.
The default flow uses Shipit's embedded skills for investigation, shaping, build,
QA, shipping and checks after deployment.

## Synchronize

```sh
shipit skills sync
shipit skills sync --target claude --keep-conflicts
shipit --json skills sync --target codex
```

Run it in a Git worktree. Shipit installs into the repository's main worktree,
also when you run it from a linked one. A bare repository uses its first linked
checkout. `shipit init` does the same, and Shipit also installs the skills when
it prepares a worktree of its own.

| Harness | Installed at |
| --- | --- |
| [Codex](https://learn.chatgpt.com/docs/build-skills) | `.agents/skills/<name>/SKILL.md` |
| [Claude Code](https://code.claude.com/docs/en/skills) | `.claude/skills/<name>/SKILL.md` |

| Option | Meaning |
| --- | --- |
| `--target codex\|claude` | Only this harness. Repeat for both, the default |
| `--replace-conflicts`, `--keep-conflicts` | Answer every [conflict](#updates-and-conflicts) without asking |
| `--skill-backup-dir DIR` | Where backups go. Default `skill-backups` in the data directory |
| `--codex-executable`, `--claude-executable PATH` | Use this harness executable |

The command checks each harness's executable and version without running a model.
It reports each target, each skill and any backup path. If a target needs
attention, the result is partial and the exit status is 1. Rerunning is safe.

The installed copies are untracked: Shipit adds them to the repository's local
`info/exclude` and leaves paths tracked by Git alone. A skill that you keep in a
harness's project directory runs in place. Keep the sources of other versioned
skills in a separate directory. A tracked link in a harness directory that points
elsewhere in the checkout is inspected in place. A link that leaves the checkout
or points nowhere stops that harness's installation.

Accept a repository flow with `shipit flow accept` before you synchronize its
skills. The default flow and named user flows also work in an unregistered
checkout.

## Write a skill

A repository flow reads skills from its checkout, a user flow from the directory
that holds `config.json`. Each `SKILL.md` needs a frontmatter `name` that matches
the name in the flow, a description and a Markdown body. Two phases can share a
name when the files are identical. Skills report outcomes and move cards
[through the CLI](flows.md#move-a-card-or-report-a-skill-result).

## Updates and conflicts

An intact Shipit copy is backed up and updated automatically. A receipt in the
file identifies the installed bytes. These need your consent: an edited copy, an
entry that Shipit did not install, one it does not recognize, and a duplicate of
the same skill name.

On a terminal, sync asks for each: `r` replaces, `k` or Enter keeps, `ra`
replaces all, `ka` keeps all. Without a terminal or an option, conflicts are left
unchanged and reported.

Replacing first backs up the whole entry, with companions and links. A kept
conflict counts as synchronized and is remembered until it or its source skill
changes. In its own worktrees, Shipit always keeps conflicts. A changed copy or
an extra file there still blocks the automatic cleanup of the worktree.

If the harness has no intact current copy when you run a skill from the board,
Shipit sends the full `SKILL.md` text instead, and the review says `sent inline`.
Repository skills must match the current acceptance.

## Retire earlier user-wide copies

Early Shipit builds installed `shipit-investigate`, `shipit-shape`,
`shipit-delegate`, `shipit-qa` and `shipit-tad` for the whole user account. Such
copies can shadow project skills. After syncing a project, look for those exact
names in `~/.agents/skills` and in Claude Code's `skills` directory (usually
`~/.claude/skills`, or under your `CLAUDE_CONFIG_DIR`). Also check a former
`CODEX_HOME/skills`, Claude `commands` and any legacy directory you configured.

For each entry, check the Shipit receipt at the end of `SKILL.md`, or your own
installation records. Move only verified Shipit entries to a private backup
directory that no harness reads. Keep unrelated skills and commands.
