# Releases

Shipit releases are executables published as GitHub Releases of the public
repository `nsoufr/shipit`. The [README](../README.md#install) has the short
version of this page.

## Install

```sh
curl -fsSL https://github.com/nsoufr/shipit/releases/latest/download/install.sh | sh
```

`install.sh` is POSIX sh. Anyone can download it, but it fetches the
executable with your GitHub access and stops with `No GitHub access` without
it: an authenticated gh for github.com, else `GITHUB_TOKEN` or `GH_TOKEN` with
read access to the repository. The token path also needs curl.

Pass options after `sh -s --`:

```sh
curl -fsSL https://github.com/nsoufr/shipit/releases/latest/download/install.sh | sh -s -- --version v1.2.3
```

| Option | Meaning |
| --- | --- |
| `--version vX.Y.Z` | Install this release instead of the latest. `X.Y.Z` and `latest` are accepted. |
| `--prefix DIR` | Install `DIR/shipit` instead of `~/.local/bin/shipit`. |
| `--repo OWNER/NAME` | Download from another repository. Default `nsoufr/shipit`. |
| `--force` | Upgrade while daemon runs are in progress or Shipit's background sessions are running. |
| `--config-dir`, `--data-dir`, `--runtime-dir DIR` | The directories to snapshot and the runtime directory whose daemon is stopped, instead of the ones Shipit resolves. |
| `--backup-dir DIR` | Where upgrade snapshots go. Default `$XDG_DATA_HOME/shipit-backups`, else `~/.local/share/shipit-backups`. |

The installer:

1. Detects Linux or macOS on amd64 or arm64.
2. Downloads that executable, `SHA256SUMS` and `RELEASE.txt`. Draft releases
   cannot be installed.
3. Verifies the executable and `RELEASE.txt` against exactly one `SHA256SUMS`
   entry each, that `RELEASE.txt` records the tag, version and platform, and
   that the executable reports that version. A failure installs nothing.
4. Stages the executable in the target directory and renames it into place.

It never starts a daemon, runs `shipit init`, installs skills or touches
harness directories. If the same executable is already installed, it changes
nothing. If another one is, it [upgrades it](#how-an-upgrade-works).

With a token, curl receives it on standard input, never in its arguments, and
sends it only to `api.github.com` over HTTPS. Redirected downloads carry no
credentials. The token is never printed, logged or stored.

curl and gh downloads are not quarantined on macOS. Shipit executables are not
signed or notarized. If you download one with a browser, verify it against
`SHA256SUMS` and then run `xattr -d com.apple.quarantine shipit-darwin-arm64`.

## Upgrade

```sh
shipit upgrade --check   # compare the installed version with the latest release
shipit upgrade           # confirm, then install the latest release
```

Then run `shipit` in a terminal to start the daemon again. Nothing checks for
or installs updates automatically. From v0.5.0 or earlier, first
[remove the user service](../README.md#moving-from-the-user-service).

| Option | Meaning |
| --- | --- |
| `--check` | Report the installed version and the release. Change nothing. Not valid with `--yes`. |
| `--yes` | Skip the interactive confirmation. |
| `--version vX.Y.Z` | Install this release instead of the latest, including an older one. |
| `--force`, `--repo`, `--backup-dir` | Passed to the installer, as above. |

The global `--config-dir`, `--data-dir` and `--runtime-dir` are passed on too.

The command finds the release through the GitHub REST API, with gh's token
(`gh auth token`), else `GITHUB_TOKEN` or `GH_TOKEN`. It downloads that
release's `install.sh` into a private temporary directory and runs it with
`/bin/sh` for its own executable. The token goes only to the API host.

- A release build reports that it is up to date at the same version. Without
  `--version`, it reports an older latest release but does not install it. A
  development build can take any release.
- It refuses a draft, a release without exactly one `install.sh` asset, and an
  installer that does not start with `#!/bin/sh`.
- The executable must be named `shipit`. A process holding a run-scoped flow
  credential is refused.
- The installer's output goes to standard error, so `--json` keeps standard
  output for the result. A failing installer is reported with its exit status.

### How an upgrade works

`shipit upgrade` and the installer do the same:

1. Resolve the directories as Shipit does: option, `SHIPIT_*_DIR`, XDG, home
   default.
2. Stop if background sessions run on `RUNTIME/tmux.sock`, unless `--force`.
3. Run the installed `shipit daemon kill`, with `--force` if given, and wait
   until the runtime lock is free. The installer signals no process itself.
4. Copy the executable, configuration and data into a new snapshot.
5. Replace the executable with an atomic rename.
6. Print the snapshot path and the rollback steps. Nothing is started.

| `daemon kill` exit | The installer |
| --- | --- |
| 0 | Continues: the daemon stopped, or none was running. |
| 6 | Stops: daemon runs are in progress. `shipit daemon ps` lists them. |
| 2 | The installed version has no `daemon kill` (v0.5.0 or earlier). The installer stops if its daemon answers `shipit health`. Otherwise it asks the new, verified executable with `daemon ps` and continues only on exit 3, which means that no daemon owns the runtime directory. If it stops, [remove the user service](../README.md#moving-from-the-user-service) and rerun. |
| other | Stops: the daemon was not stopped. Exit 7 means that a daemon still holds the runtime lock. |

A failure after the daemon stopped and before the rename leaves the previous
executable in place. Run `shipit` to start its daemon again.

A snapshot is a new directory `shipit-TIMESTAMP-PID` with mode 700. It holds
`shipit`, `config/`, `data/` and `SNAPSHOT.txt` (versions, commit and paths).
The backup directory cannot be inside the configuration or data directory.

## Update by hand

Use this for an executable you built or downloaded yourself.

1. Verify the new executable with `SHA256SUMS` and read `RELEASE.txt`. Keep
   the previous executable.
2. Note the directories that `shipit daemon ps` shows and the runs it lists.
   Stop the daemon with `shipit daemon kill`, with the same directory options,
   and confirm with `shipit daemon ps` that none is running.
3. Copy the complete configuration and data directories to a private place,
   preserving permissions. They include the database, the `artifacts` files
   that belong to it and local credentials. Also save files that your
   configuration references outside them. The runtime directory is recreated
   on start.
4. Replace the executable at the same path. From the directory of the new one:

   ```sh
   artifact=shipit-linux-amd64   # choose yours
   staged=$(mktemp "$HOME/.local/bin/.shipit.XXXXXX")
   install -m 0755 "$artifact" "$staged" && mv -f "$staged" "$HOME/.local/bin/shipit"
   ```

5. Run `shipit` in a terminal, then check `shipit daemon ps`, `shipit health`
   and your project.

Skills change only when you next run `shipit init` or `shipit skills sync`. An
intact project skill is backed up and updated. An edited or unrecognized one is
replaced only with your consent, after a backup.

## Roll back

An upgrade prints these steps with your paths.

1. Stop the daemon: `shipit daemon kill`.
2. Move the current configuration and data directories to a separate private
   location. Restoring a snapshot discards what changed since, so keep them to
   recover later changes.
3. Restore `config` and `data` from the snapshot to their original paths. Keep
   the database together with its `artifacts` files.
4. Restore the snapshot's `shipit` with a copy in the same directory and a
   rename.
5. Run `shipit` in a terminal, then check `shipit daemon ps`, `shipit health`
   and a known task.

If a skill update also needs rollback, use the backup it reported, and check
for edits made since. See [persistence](persistence.md) for database backups.

## Build from source

You need Docker with Docker Compose, not Go. From a clean checkout:

```sh
make release
```

It prints the output directory, `bin/releases/VERSION-COMMIT`, with four
executables, `RELEASE.txt` and `SHA256SUMS`. `RELEASE.txt` records the version,
the tag if there is one, the commit, the Git tree, the compiler and the build
base. Compare its commit with the checkout you meant to build.

| System | `uname -m` | Executable |
| --- | --- | --- |
| Linux | `x86_64` | `shipit-linux-amd64` |
| Linux | `aarch64` | `shipit-linux-arm64` |
| macOS | `x86_64` | `shipit-darwin-amd64` |
| macOS | `arm64` | `shipit-darwin-arm64` |

From that directory, for a first installation:

```sh
sha256sum -c SHA256SUMS         # on macOS: shasum -a 256 -c SHA256SUMS
artifact=shipit-linux-amd64     # choose yours from the table
mkdir -p "$HOME/.local/bin"
install -m 0755 "$artifact" "$HOME/.local/bin/shipit"
"$HOME/.local/bin/shipit" version
```

If Shipit is already installed, [update by hand](#update-by-hand) instead.
Release checks run the Linux executable. The macOS executables are
cross-built and have no native release check.

## Versions

A clean checkout whose commit has exactly one annotated tag `vX.Y.Z` builds
version `X.Y.Z`: `shipit version` prints `shipit X.Y.Z`, and `RELEASE.txt`
records `version=X.Y.Z` and `tag=vX.Y.Z`. Any other commit builds the
development version `0.1.0-dev`, without a `tag` line; use the commit in
`RELEASE.txt` to tell such builds apart.

Other tags, such as `v1.2` or `v1.2.3-rc1`, are ignored. The build refuses a
lightweight `vX.Y.Z` tag, two version tags on one commit, and a tag that moves
while it builds. The linker sets the version (`-X main.version=X.Y.Z`), and the
build is reproducible.

## Publish

Agents that release on request follow [releasing.md](releasing.md). Publishing
runs on the host, because the build container has no network:

```sh
git tag -a v1.2.3 -m 'Shipit 1.2.3'
make release                              # builds bin/releases/1.2.3-COMMIT
git push origin v1.2.3
make publish VERSION=v1.2.3               # draft release
make publish VERSION=v1.2.3 PUBLISH=1
```

`make publish` (`scripts/publish.sh`) requires:

- `VERSION=vX.Y.Z`, an annotated tag at `HEAD`, and a clean checkout;
- `bin/releases/X.Y.Z-COMMIT` holding exactly the four executables,
  `RELEASE.txt` and `SHA256SUMS`, with exactly one checksum entry per
  subject, checksums that verify, a manifest recording the tag and
  commit, and a host-native executable that reports `shipit X.Y.Z`;
- `gh`, authenticated for github.com.

It uploads the four executables, `SHA256SUMS`, `RELEASE.txt` and the tagged
`scripts/install.sh` with `gh release create --verify-tag`, so the tag must
already be pushed. The release is a draft unless `PUBLISH=1`.
`REPO=OWNER/NAME` selects another repository.

If the tag already has a release, publish compares its assets byte for byte. An
identical set is left unchanged, and `PUBLISH=1` publishes it when it is a
draft. A different set, including a missing or extra asset, is refused without
changes; delete or fix that release on GitHub explicitly.

## Tests

| Command, on the host | What it checks |
| --- | --- |
| `make validate` | The full development gate, in Docker |
| `make test-race-packages` | The package race suite on its own |
| `make release-test` | Versions, tagged and untagged builds, refusals and a reproducible rebuild, in a scratch clone |
| `make install-test` | The installer and publish scripts, against a fake gh, a loopback GitHub API and stub executables |
| `make release-journey` | The packaged Linux executable of the current commit: isolated daemons, real databases, synthetic harnesses, terminal handoff and interrupted-claim recovery. It first requires exactly one valid checksum for each of the five subjects in `SHA256SUMS`. |

`make install-test` never calls GitHub or touches the real `~/.local`,
`~/.config` or a real daemon. The `internal/upgrade` package and the
`TestUpgrade*` CLI tests cover `shipit upgrade`. `SHIPIT_INSTALL_API_URL`
exists only for these tests and accepts only `http://127.0.0.1:PORT`. `make
lint` runs shellcheck on the installer and the publish script.
