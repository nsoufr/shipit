FROM golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34

ENV GOTOOLCHAIN=local
# The tmux session host tests run a real tmux on a temporary dedicated socket.
# The lint gate runs shellcheck on the installer and publish scripts.
RUN apt-get update && apt-get install -y --no-install-recommends tmux=3.3a-3 shellcheck=0.9.0-1 && rm -rf /var/lib/apt/lists/*
RUN GOBIN=/usr/local/bin go install github.com/securego/gosec/v2/cmd/gosec@v2.30.0

WORKDIR /opt/shipit/modules
COPY go.mod go.sum ./
RUN go mod download all

# Exercise the vendor-path check with the synthetic user manager inside Docker.
RUN install -d -m 0755 /usr/lib/systemd/user/service.d
COPY --chown=0:0 --chmod=0644 .devcontainer/10-timeout-abort.conf /usr/lib/systemd/user/service.d/10-timeout-abort.conf

ARG USER_UID
ARG USER_GID
ARG SHIPIT_WORKSPACE
RUN group="$(getent group "$USER_GID" | cut -d: -f1)"; \
    if [ -z "$group" ]; then groupadd --gid "$USER_GID" shipit && group=shipit; fi && \
    useradd --create-home --non-unique --uid "$USER_UID" --gid "$group" shipit && \
    if [ "$SHIPIT_WORKSPACE" != /workspace ]; then ln -s -- "$SHIPIT_WORKSPACE" /workspace; fi
ENV SHIPIT_DEVCONTAINER=1 GOCACHE=/workspace/.shipit-dev/go-build
