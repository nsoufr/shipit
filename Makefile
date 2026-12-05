.DEFAULT_GOAL := build

VALIDATION_DIR ?= artifacts/validation/local
export VALIDATION_DIR

checks := build test test-race coverage smoke security lint validate clean
.PHONY: dev shell $(checks)

ifeq ($(SHIPIT_DEVCONTAINER),1)

dev:
	go version

shell:
	bash

build:
	mkdir -p bin
	go build -trimpath -buildvcs=false -o bin/shipit ./cmd/shipit

test:
	go test -count=1 ./...

test-race:
	GOFLAGS=-race go test -count=1 ./...

coverage:
	bash scripts/coverage.sh

smoke:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/smoke | tee "$$VALIDATION_DIR/smoke.txt"'

security:
	mkdir -p "$$VALIDATION_DIR"
	gosec -fmt=json -out="$$VALIDATION_DIR/gosec.json" ./...

lint:
	@files=$$(find . \( -name .git -o -path ./.shipit-dev -o -path ./artifacts \) -prune \
		-o -type f -name '*.go' -exec gofmt -l {} +) || exit; \
	if [ -n "$$files" ]; then \
		printf 'Unformatted Go files:\n%s\n' "$$files"; \
		exit 1; \
	fi
	go vet ./...

.NOTPARALLEL: validate
validate: lint build test test-race coverage smoke security

clean:
	rm -f bin/shipit

else

SHIPIT_COMPOSE_PROJECT ?= contribyard-shipit-$(shell pwd -P | cksum | cut -d' ' -f1)
export SHIPIT_COMPOSE_PROJECT
compose = docker compose --env-file /dev/null --project-name "$$SHIPIT_COMPOSE_PROJECT" --file .devcontainer/compose.yaml
compose_run = $(compose) run --rm --no-deps --pull never --user "$$(id -u):$$(id -g)"

dev:
	$(compose) build dev

shell: dev
	$(compose_run) dev bash

$(checks): dev
	$(compose_run) -T checks make --no-print-directory $@

endif
