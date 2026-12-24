# Releasing Shipit (agent runbook)

Follow this when the user asks for a release ("release v1.2.3", "publish a
new version"). That request authorizes pushing the
version tag and publishing that one GitHub Release. It does not authorize
upgrading the user's installed Shipit or stopping its daemon: do that only when asked,
with `shipit upgrade` (see the last step).

[releases.md](releases.md) is the contract for versions, `make release`,
`make publish` and the installer. This page is the order of operations.

## 1. Choose the commit and the version

- Release `origin/main` unless the user names another commit. Run
  `git fetch origin --tags` first. Never release a commit that is not on
  `origin`.
- Versions are `vX.Y.Z` annotated tags. List the existing ones with
  `git tag -l 'v*' --sort=-v:refname`. With no tag yet, the first release is
  `v0.1.0` (development builds report `0.1.0-dev`).
- When the user named a version, use it. Otherwise propose one: the next
  minor (`vX.Y+1.0`) when the commits since the last tag add or change
  behaviour, the next patch (`vX.Y.Z+1`) when they only fix it. Show the
  version and a short summary of the commits (`git log --oneline LAST..COMMIT`)
  and get the user's confirmation before creating the tag, because a pushed
  tag is permanent.
- Refuse a version that already exists as a tag or a release
  (`gh release view vX.Y.Z --repo nsoufr/shipit`).

## 2. Use a clean, separate worktree

`make release` and `make publish` refuse any untracked file, and the main
checkout usually has some (for example `.claude/`). Never clean the user's
checkout. Build from a detached worktree outside the repository:

```sh
COMMIT=$(git rev-parse origin/main)          # or the commit the user named
WT=$(mktemp -d "${TMPDIR:-/tmp}/shipit-release.XXXXXX")
git worktree add --detach "$WT" "$COMMIT"
cd "$WT"
```

Run every following command from `$WT`. Remove it at the end with
`git worktree remove "$WT"` from the main checkout.

## 3. Check the gate for that exact commit

A release needs a full `make validate` for the exact commit. Look for an
existing receipt in the main checkout's ignored
`artifacts/validation/*/…/validate/` whose `commit` file (or the task's
TODO evidence) names `$COMMIT`, with its `exit-code` and `make.log`. If
there is none, run it from `$WT` with stdout and stderr redirected to
retained files:

```sh
V=artifacts/validation/release-vX.Y.Z/validate; mkdir -p "$V"
echo "$COMMIT" > "$V/commit"
make validate VALIDATION_DIR="$V" > "$V/make.log" 2>&1; echo $? > "$V/exit-code"
```

`artifacts/` is ignored; anything written elsewhere in `$WT` makes the
release refuse the checkout.

It takes a long time; run it in the background. Exit 0 is required. On
any failure, report it with the log lines and stop. Never change a test budget,
skip stages or treat a failure as acceptable without the user's decision. Copy the evidence to
the main checkout's `artifacts/validation/release-vX.Y.Z/` before the
worktree is removed.

## 4. Tag and build

```sh
git tag -a vX.Y.Z -m 'Shipit X.Y.Z' "$COMMIT"
make release        # prints bin/releases/X.Y.Z-COMMIT
make release-journey
```

`make release` runs in the pinned dev container (Docker and Docker Compose
on the host; no host Go). Check that the printed directory holds the four
executables, `RELEASE.txt` and `SHA256SUMS`, that `RELEASE.txt` records
`tag=vX.Y.Z` and `$COMMIT`, and that `sha256sum -c SHA256SUMS` passes.
`make release-journey` exercises the packaged Linux executable and must
exit 0. If either fails, delete the local tag (`git tag -d vX.Y.Z`), report
and stop: nothing was published yet.

## 5. Push the tag and publish

`gh` must be authenticated for github.com with access to `nsoufr/shipit`
(`gh auth status`). Then, from `$WT`:

```sh
git push origin vX.Y.Z
make publish VERSION=vX.Y.Z           # draft release with the assets
gh release view vX.Y.Z --repo nsoufr/shipit --json isDraft,assets \
  --jq '{isDraft, assets: [.assets[].name]}'
make publish VERSION=vX.Y.Z PUBLISH=1 # publish the verified draft
```

The draft must list exactly `install.sh`, `RELEASE.txt`, `SHA256SUMS` and
the four `shipit-{linux,darwin}-{amd64,arm64}` executables before the
second command. `make publish` refuses a release whose assets differ; never
delete or edit a published release to get around that. Report the problem
instead.

## 6. Verify and report

- `shipit upgrade --check` on the host must name the new release as
  available (or as the installed version).
- Report the version, the commit, the release URL
  (`gh release view vX.Y.Z --repo nsoufr/shipit --json url --jq .url`),
  the gate and journey evidence paths, and the macOS caveat: Darwin
  executables are cross-built and native macOS validation is deferred.
- Remove the worktree. Keep `bin/releases` only inside it. Nothing from the
  release belongs in a commit.

## Upgrading the user's installation

Only when the user asks. `shipit upgrade` stops a running daemon, takes a
private snapshot and replaces `~/.local/bin/shipit`. It starts nothing: the
user runs `shipit` in a terminal afterwards.
Before running it, check for active work with `shipit daemon ps`. When the installed
version is v0.5.0 or earlier, the user service must be removed first (see the
README's "Moving from the user service"). Execution is normally paused; do not change that.
Run it on the user's terminal so they can confirm, or with `--yes` when they
asked for the upgrade explicitly, and report the snapshot path it prints.
