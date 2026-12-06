.DEFAULT_GOAL := build

VALIDATION_DIR ?= artifacts/validation/local
export VALIDATION_DIR

checks := build test test-race coverage smoke smoke-foundation smoke-store smoke-tracking smoke-history smoke-relationships smoke-workflow smoke-daemon smoke-tracking-api smoke-cli smoke-evidence smoke-workflow-cli smoke-service smoke-service-macos security lint validate clean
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
	$(MAKE) --no-print-directory -k smoke-foundation smoke-store smoke-tracking smoke-history smoke-relationships smoke-workflow smoke-daemon smoke-tracking-api smoke-cli smoke-evidence smoke-workflow-cli smoke-service smoke-service-macos

smoke-foundation:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/smoke | tee "$$VALIDATION_DIR/smoke.txt"'

smoke-store:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/storesmoke | tee "$$VALIDATION_DIR/smoke-store.txt"'

smoke-tracking:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/trackingsmoke -run "^TestLocalTrackingSmoke$$" | tee "$$VALIDATION_DIR/smoke-tracking.txt"'

smoke-history:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/trackingsmoke -run "^TestTaskHistorySmoke$$" | tee "$$VALIDATION_DIR/smoke-history.txt"'

smoke-relationships:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/trackingsmoke -run "^TestTaskRelationshipsSmoke$$" | tee "$$VALIDATION_DIR/smoke-relationships.txt"'

smoke-workflow:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/trackingsmoke -run "^TestTaskWorkflowSmoke$$" | tee "$$VALIDATION_DIR/smoke-workflow.txt"'

smoke-daemon:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/daemonsmoke -run "^TestDaemonOwnershipSmoke$$" | tee "$$VALIDATION_DIR/smoke-daemon.txt"'

smoke-tracking-api:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/daemonsmoke -run "^TestDaemonTrackingSmoke$$" | tee "$$VALIDATION_DIR/smoke-tracking-api.txt"'

smoke-cli:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./cmd/shipit -run "^TestCoreCLISmoke$$" | tee "$$VALIDATION_DIR/smoke-cli.txt"'

smoke-evidence:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./cmd/shipit -run "^TestTaskEvidenceCLISmoke$$" | tee "$$VALIDATION_DIR/smoke-evidence.txt"'

smoke-workflow-cli:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./cmd/shipit -run "^TestTaskWorkflowCLISmoke$$" | tee "$$VALIDATION_DIR/smoke-workflow-cli.txt"'

smoke-service:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./cmd/shipit -run "^TestUserServiceCLISmoke$$" | tee "$$VALIDATION_DIR/smoke-service.txt"'

smoke-service-macos:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./cmd/shipit -run "^TestLaunchdCLISmoke$$" | tee "$$VALIDATION_DIR/smoke-service-macos.txt"'

security:
	mkdir -p "$$VALIDATION_DIR"
	@status=0; \
	bash -o pipefail -c 'bash scripts/source-inventory.sh | tee "$$VALIDATION_DIR/gosec-sources.txt"' || status=$$?; \
	gosec -fmt=json -out="$$VALIDATION_DIR/gosec.json" ./... || status=$$?; \
	exit "$$status"

lint:
	@files=$$(find . \( -name .git -o -path ./.shipit-dev -o -path ./artifacts \) -prune \
		-o -type f -name '*.go' -exec gofmt -l {} +) || exit; \
	if [ -n "$$files" ]; then \
		printf 'Unformatted Go files:\n%s\n' "$$files"; \
		exit 1; \
	fi
	go vet ./...

.NOTPARALLEL:
validate:
	$(MAKE) --no-print-directory -k lint build test test-race coverage smoke security

clean:
	rm -f bin/shipit

else

.PHONY: compose-config dev-image
compose = env -u COMPOSE_PROJECT_NAME docker compose --env-file /dev/null --file .devcontainer/compose.yaml

compose-config:
	bash .devcontainer/prepare.sh

dev-image: compose-config
	$(compose) build dev

dev: compose-config
	$(compose) up --build --detach --no-recreate dev

shell: dev
	$(compose) exec $$(if ! test -t 0 || ! test -t 1; then printf '%s' -T; fi) dev bash

$(checks): dev-image
	$(compose) run --rm --no-deps --pull never -T -e VALIDATION_DIR checks make --no-print-directory $@

endif
