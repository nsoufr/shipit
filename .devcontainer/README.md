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
`make test-cli CLI_TEST_RUN='^TestLaunchdCLISmoke$'` runs the smoke in that
isolation. Set `CLI_TEST_COUNT` for repeated runs or `CLI_TEST_OVERLAY` to the path
of a Go overlay visible in the checkout.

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
