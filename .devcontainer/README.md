# Development container

Run `make dev` to build and start the checkout's `dev` service, then `make shell`
to open Bash in that service. Dev Containers prepares and uses the same service.
Run `make validate` from the host checkout. The Make targets `test`, `test-race`,
`coverage`, `smoke`, and `smoke-service-macos` also start containers from the host.
`make build`, `make lint`, `make security`, and the other individual smoke targets
work inside the development shell. The image build fetches pinned dependencies.
Both services run with loopback only. Run Compose `down` before starting a new
dev container when its definition changes.

The CLI tests compile the test binary and the matching real CLI in one checks
container. A fresh checks container runs those binaries. This keeps build and
earlier validation processes from consuming PID numbers used by the synthetic
launchd fixture, which reports the actual daemon PID subject to Darwin's limit.
Use `make test-cli` or `make test-cli-race` for focused CLI tests. For example,
`make test-cli CLI_TEST_RUN='^TestLaunchdCLIConflictsPreserveDefinitions$/^edited_file$'`
runs an individual subtest. Pass a Go overlay visible in the checkout through
`CLI_TEST_OVERLAY`. Environment and Make command-line assignments both accept
literal values, including dollar signs in selectors and filenames. Use the
environment for values that start with whitespace because Make removes leading
whitespace when it parses a command-line assignment.

`CLI_TEST_COUNT` defaults to 1 and accepts up to ten decimal digits with a
value from 1 through 2147483647. The compiler runs once. Each repetition runs
the entire selection in its own test process and fresh Docker PID namespace
with `-test.count=1`. The runner logs each repetition and returns failure if
any repetition fails. Ordinary test failures allow the remaining requested
runs to proceed. Interruption stops further repetitions. If Docker
cannot confirm removal of the active container, the runner reports where it
retained the staged binaries.

`make test-race` runs the full race CLI suite in four shards, one after the
other. Each shard is a fresh container and process with the fixed 12-minute
budget. The stage lists the compiled tests and deals every one to exactly one
shard, so new tests need no registration. A failed shard fails the target after
the remaining shards run. `make test-cli-race` is not sharded.

To call Docker Compose directly, first run `make compose-config` in the current
checkout. Then use `docker compose --env-file /dev/null -f .devcontainer/compose.yaml`
with `up --build --detach --no-recreate dev`, `ps`, or `down`. The generated
file is local to the checkout and assigns its project name from the absolute
checkout path. Prepare it again after moving the checkout. Compose's explicit
project-name overrides take precedence over the generated name.

The development service mounts the checkout and, for a linked worktree, its
common Git directory. The checks service only mounts the checkout. `/workspace`
resolves to the checkout inside both containers.

Coverage and gosec both report their Linux Go source inventory. Validation fails
if production files are absent from that inventory, including macOS-only source
that would need additional validation evidence.
