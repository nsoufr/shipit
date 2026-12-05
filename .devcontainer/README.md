# Development container

Run `make dev` to build and start the checkout's `dev` service, then `make shell`
to open Bash in that service. Dev Containers prepares and uses the same service.
`make validate` works from either the host or the development container. The
image build fetches pinned dependencies. Both services run with loopback only.
Run Compose `down` before starting a new dev container when its definition changes.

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
