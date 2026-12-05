FROM golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34

ENV GOTOOLCHAIN=local
RUN GOBIN=/usr/local/bin go install github.com/securego/gosec/v2/cmd/gosec@v2.30.0

WORKDIR /opt/shipit/modules
COPY go.mod go.sum ./
RUN go mod download all

RUN useradd --create-home --uid 1000 shipit
ENV SHIPIT_DEVCONTAINER=1 GOCACHE=/workspace/.shipit-dev/go-build
WORKDIR /workspace
