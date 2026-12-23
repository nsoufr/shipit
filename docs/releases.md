# Releases

Shipit releases are pre-built executables published as GitHub Releases of
the private `nsoufr/shipit` repository. Installing needs the user's own
GitHub access to that repository; there is no public mirror. The
[README](../README.md#install) has the install one-liners.

## Versions

`make release` builds the four executables in the pinned development
container. A clean checkout whose commit has exactly one annotated tag of
the form `vX.Y.Z` builds version `X.Y.Z`: `shipit version` reports
`shipit X.Y.Z` and `RELEASE.txt` records `version=X.Y.Z` and
`tag=vX.Y.Z` with the commit. The output directory is
`bin/releases/X.Y.Z-COMMIT`. Any other commit builds the development
version `0.1.0-dev` in `bin/releases/0.1.0-dev-COMMIT`, without a `tag`
line. Tags that are not `vX.Y.Z`, such as `v1.2` or `v1.2.3-rc1`, are
ignored. The build refuses a lightweight `vX.Y.Z` tag, two version tags
on one commit, and a tag that moves while it builds. The version is set
with the linker (`-X main.version=X.Y.Z`); the build stays reproducible.

`make release-test` checks this contract in a scratch clone: untagged and
tagged builds, the refusals and a reproducible rebuild.

## Publish

Agents releasing on request follow the ordered runbook in
[releasing.md](releasing.md).

Publishing is outward-facing and runs on the host, because the build
container has no network:

```sh
git tag -a v1.2.3 -m 'Shipit 1.2.3'
make release                      # builds bin/releases/1.2.3-COMMIT
git push origin v1.2.3
make publish VERSION=v1.2.3       # draft release
make publish VERSION=v1.2.3 PUBLISH=1
```

`make publish` (`scripts/publish.sh`) requires:

- `VERSION=vX.Y.Z`, an annotated tag at `HEAD`, and a clean checkout;
- `bin/releases/X.Y.Z-COMMIT` holding exactly the four executables,
  `RELEASE.txt` and `SHA256SUMS`, with exactly one checksum entry per
  subject, checksums that verify, a manifest recording the tag and
  commit, and a host-native executable that reports `shipit X.Y.Z`;
- `gh`, authenticated for github.com.

It uploads the four executables, `SHA256SUMS`, `RELEASE.txt` and the
tagged `scripts/install.sh` with `gh release create --verify-tag`, so the
tag must already be pushed. The release is a draft unless `PUBLISH=1`.
`REPO=OWNER/NAME` selects another repository. If the tag already has a
release, publish downloads its assets and compares them byte for byte. An
identical set is left unchanged, and `PUBLISH=1` publishes it when it is a
draft. A different set, including a missing or extra asset, is refused
without changes; delete or fix that release on GitHub explicitly.

## Installer

`scripts/install.sh` is POSIX sh and is published as a release asset.

| Option | Meaning |
| --- | --- |
| `--version vX.Y.Z` | Install this release instead of the latest. `X.Y.Z` and `latest` are accepted. |
| `--repo OWNER/NAME` | Download from another repository. Default `nsoufr/shipit`. |
| `--prefix DIR` | Install `DIR/shipit` instead of `~/.local/bin/shipit`. |
| `--force` | Upgrade while daemon runs are in progress or Shipit's background harness sessions are running. |
| `--config-dir`, `--data-dir`, `--runtime-dir DIR` | The directories to snapshot and the runtime directory whose daemon is stopped, instead of the ones Shipit resolves. |
| `--backup-dir DIR` | Where upgrade snapshots go. Default `~/.local/share/shipit-backups`. |

Downloads use gh when it is installed and authenticated
(`gh release download TAG --repo OWNER/NAME`). Otherwise the installer
uses `GITHUB_TOKEN`, or `GH_TOKEN`, with the REST API: it reads the
release, takes the numeric asset IDs, and requests
`/repos/OWNER/NAME/releases/assets/ID` with `Accept: application/octet-stream`.
curl receives the token on standard input, never in its arguments, sends
it only to `api.github.com` over HTTPS and does not follow redirects with
it. The asset redirect is fetched without credentials. The token is never
printed, logged or stored. `SHIPIT_INSTALL_API_URL` exists only for the
tests and accepts nothing but a `http://127.0.0.1:PORT` fake.

The installer verifies the executable and `RELEASE.txt` against exactly
one `SHA256SUMS` entry each (with `sha256sum` or `shasum -a 256`), checks
that `RELEASE.txt` records the tag, version and platform, and runs the
executable's `version`. A failure installs nothing. Installing the same
executable again changes nothing.

An upgrade follows the README's update contract. The installer resolves
the directories the way Shipit does (option, `SHIPIT_*_DIR`, XDG, home
default). Running background sessions on `RUNTIME/tmux.sock` stop the
upgrade unless `--force`. It then runs the installed executable's
`shipit daemon kill`, adding `--force` when it was given, and
`--runtime-dir` when that option was given. That command asks the daemon
that answers on the runtime socket to shut down and waits until it is
gone; the installer signals no process and reads no PID. The command exits
0 only when the runtime lock is free. A daemon that is starting or shutting
down holds that lock without answering: `daemon kill` then waits, and exits
7 if the lock is still held after its wait. Its outcomes:

| `daemon kill` exit | The installer |
| --- | --- |
| 0 | Continues: the daemon stopped, or none was running. |
| 6 | Stops: daemon runs are in progress. `shipit daemon ps` lists them. |
| 2 | The executable predates `daemon kill`, so it cannot say whether a daemon owns the runtime directory. The installer stops when `shipit health` answers. Otherwise it asks the new, already verified executable with `shipit daemon ps`, and continues only on its exit 3: nothing answers and the runtime lock is free. On any other exit it stops and asks you to stop the old service by hand. |
| other | Stops: the daemon was not stopped. Exit 7 is a daemon that still holds the runtime lock. |

It then takes the snapshot, stages and renames the executable and prints
the rollback steps. It restarts nothing and ends by telling you to run
`shipit` in a terminal. A failure after the daemon stopped and before the
rename leaves the previous executable in place and says the same.

Each snapshot is a new mode 700 directory `shipit-TIMESTAMP-PID` holding
`shipit`, `config/`, `data/` and `SNAPSHOT.txt` (versions, commit and
paths). The backup directory may not be inside the configuration or data
directory.

## shipit upgrade

`shipit upgrade` is the installed command for the same upgrade. The user
starts it; nothing checks for or installs updates automatically.

| Option | Meaning |
| --- | --- |
| `--check` | Report the installed version and the release, change nothing. |
| `--yes` | Skip the interactive confirmation. |
| `--version vX.Y.Z` | Install this release instead of the latest, including an older one. |
| `--force`, `--repo`, `--backup-dir` | Passed to the installer as above. |

It reads the release with the GitHub REST API (`/releases/latest` or
`/releases/tags/TAG`) using gh's token (`gh auth token`), else
`GITHUB_TOKEN` or `GH_TOKEN`. The token goes only to the API host and is
dropped on the asset redirect. A draft release, a release without exactly
one `install.sh` asset, or an installer that does not start with
`#!/bin/sh` is refused. A development build can take any release; a
release build is told it is up to date at the same version, and without
`--version` an older latest release is reported, not installed. After
confirmation on a terminal, or `--yes`, it downloads `install.sh` into a
private temporary directory and runs it with `/bin/sh`, passing
`--version TAG --repo REPO --prefix DIR` for its own resolved executable
plus the options above and any global `--config-dir`, `--data-dir` and
`--runtime-dir`. The installer's output goes to standard error, so
`--json` keeps standard output for the result; a failing installer is
reported with its exit status. The executable must be named `shipit`, and
a process holding a run-scoped flow credential is refused.
`SHIPIT_INSTALL_API_URL` applies here too, for the tests only.

## Tests

`make install-test` runs `internal/distribution` against a fake gh, a
loopback fake of the GitHub API with a separate redirect host, and stub
Shipit executables in temporary directories. It never calls GitHub or
touches the real `~/.local`, `~/.config` or a real daemon. The
`internal/upgrade` package and the `TestUpgrade*` CLI tests cover
`shipit upgrade` against a loopback fake API, a separate storage host and a
stub installer that records its arguments. The package
tests also run in `make test` and `make coverage`. `make lint` runs
shellcheck on the installer and the publish script.
