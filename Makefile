.DEFAULT_GOAL := build

VALIDATION_DIR ?= artifacts/validation/local
export VALIDATION_DIR

# Export the raw values without recursively expanding Make syntax in the inputs.
CLI_TEST_COUNT ?= 1
override CLI_TEST_RUN := $(value CLI_TEST_RUN)
override CLI_TEST_OVERLAY := $(value CLI_TEST_OVERLAY)
override CLI_TEST_COUNT := $(value CLI_TEST_COUNT)
export CLI_TEST_RUN CLI_TEST_OVERLAY CLI_TEST_COUNT

smokes := smoke-foundation smoke-store smoke-tracking smoke-history smoke-relationships smoke-workflow smoke-daemon smoke-tracking-api smoke-cli smoke-evidence smoke-workflow-cli smoke-service smoke-service-macos smoke-inbox smoke-inbox-cli smoke-execution-control smoke-reservations smoke-eligibility smoke-admission smoke-run-intent smoke-execution-recovery smoke-owned-resources smoke-harness-process smoke-codex-adapter smoke-claude-adapter smoke-native-session smoke-skills smoke-onboarding smoke-investigation smoke-shaping-handoff smoke-scm-observation smoke-scm-publication smoke-released-build smoke-qa-baseline smoke-qa-correctness smoke-qa-specialized smoke-deployment-probe smoke-deployment-observation smoke-tad smoke-tad-execution smoke-todoist smoke-todoist-reconciliation smoke-metrics smoke-daily-reports smoke-overview smoke-overview-interactions smoke-todoist-auth
isolated := test test-race coverage smoke smoke-service-macos smoke-shaping-handoff smoke-released-build smoke-overview-interactions smoke-todoist-auth validate test-cli test-cli-race release-journey
checks := build $(filter-out $(isolated),$(smokes)) security lint clean
.PHONY: dev shell $(checks) $(isolated)
.NOTPARALLEL:

ifeq ($(SHIPIT_DEVCONTAINER),1)

dev:
	go version

shell:
	bash

build:
	mkdir -p bin
	go build -trimpath -buildvcs=false -o bin/shipit ./cmd/shipit

.PHONY: release release-test
release:
	bash scripts/release.sh

release-test:
	bash scripts/release-test.sh

$(isolated):
	@printf 'Run make %s on the host to start fresh Docker PID namespaces for the CLI tests.\n' "$@" >&2
	@exit 2

.PHONY: test-packages test-race-packages coverage-packages coverage-combine

test-packages:
	bash scripts/test-packages.sh

test-race-packages:
	bash scripts/test-packages.sh -race

coverage-packages:
	bash scripts/coverage.sh packages

coverage-combine:
	bash scripts/coverage.sh combine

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

smoke-inbox:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/inboxsmoke | tee "$$VALIDATION_DIR/smoke-inbox.txt"'

smoke-inbox-cli:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./cmd/shipit -run "^TestInboxCLISmoke$$" | tee "$$VALIDATION_DIR/smoke-inbox-cli.txt"'

smoke-execution-control:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./cmd/shipit -run "^TestExecutionControlCLISmoke$$" | tee "$$VALIDATION_DIR/smoke-execution-control.txt"'

smoke-reservations:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/trackingsmoke -run "^TestExecutionReservationSmoke$$" | tee "$$VALIDATION_DIR/smoke-reservations.txt"'

smoke-eligibility:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/trackingsmoke -run "^TestExecutionEligibilitySmoke$$" | tee "$$VALIDATION_DIR/smoke-eligibility.txt"'

smoke-admission:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/trackingsmoke -run "^TestExecutionAdmissionSmoke$$" | tee "$$VALIDATION_DIR/smoke-admission.txt"'

smoke-run-intent:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/tracking -run "^TestExecutionRunIntentSmoke$$" | tee "$$VALIDATION_DIR/smoke-run-intent.txt"'

smoke-execution-recovery:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/daemonsmoke -run "^TestExecutionRecoverySmoke$$" | tee "$$VALIDATION_DIR/smoke-execution-recovery.txt"'

smoke-owned-resources:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/daemon -run "^TestOwnedResourcesSmoke$$" | tee "$$VALIDATION_DIR/smoke-owned-resources.txt"'

smoke-harness-process:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/daemon -run "^TestHarnessProcessSmoke$$" | tee "$$VALIDATION_DIR/smoke-harness-process.txt"'

smoke-codex-adapter:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/daemon -run "^TestCodexAdapterSmoke$$" | tee "$$VALIDATION_DIR/smoke-codex-adapter.txt"'

smoke-claude-adapter:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/daemon -run "^TestClaudeAdapterSmoke$$" | tee "$$VALIDATION_DIR/smoke-claude-adapter.txt"'

smoke-native-session:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/daemon -run "^TestNativeSessionSmoke$$" | tee "$$VALIDATION_DIR/smoke-native-session.txt"'

smoke-skills:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/skills -run "^TestInstallerSmoke$$" | tee "$$VALIDATION_DIR/smoke-skills.txt"'

smoke-onboarding:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./cmd/shipit -run "^TestRepositoryOnboardingCLISmoke$$" | tee "$$VALIDATION_DIR/smoke-onboarding.txt"'

smoke-investigation:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/daemon -run "^TestInvestigationHandoffSmoke$$" | tee "$$VALIDATION_DIR/smoke-investigation.txt"'

smoke-scm-observation:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/scmsmoke -run "^TestSCMObservationSmoke$$" | tee "$$VALIDATION_DIR/smoke-scm-observation.txt"'

smoke-scm-publication:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/scmsmoke -run "^TestSCMPublicationSmoke$$" | tee "$$VALIDATION_DIR/smoke-scm-publication.txt"'

smoke-qa-baseline:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/daemon -run "^TestQABaselineSmoke$$" | tee "$$VALIDATION_DIR/smoke-qa-baseline.txt"'

smoke-qa-correctness:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/daemon -run "^TestQACorrectnessSmoke$$" | tee "$$VALIDATION_DIR/smoke-qa-correctness.txt"'

smoke-qa-specialized:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/daemon -run "^TestQASpecializedSmoke$$" | tee "$$VALIDATION_DIR/smoke-qa-specialized.txt"'

smoke-deployment-probe:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/daemon -run "^TestProbeNativeCancellationAndExplicitRetry$$" | tee "$$VALIDATION_DIR/smoke-deployment-probe.txt"'

smoke-deployment-observation:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/daemon -run "^TestAcceptedProbeObservesTrackedMerge$$" | tee "$$VALIDATION_DIR/smoke-deployment-observation.txt"'

smoke-tad:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./cmd/shipit -run "^TestTADSchedulingCLISmoke$$" | tee "$$VALIDATION_DIR/smoke-tad.txt"'

smoke-tad-execution:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/daemon -run "^TestTAD(ExecutionSmoke|ClaudeExecutionAndPermissionDenial|ClaudeMixedDenialRetainsIndependentDefect)$$" | tee "$$VALIDATION_DIR/smoke-tad-execution.txt"'

smoke-todoist:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./internal/tracking/todoist -run "^TestTodoistAdapterSmoke$$" | tee "$$VALIDATION_DIR/smoke-todoist.txt"'

smoke-todoist-reconciliation:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./cmd/shipit -run "^TestTodoistReconciliationCLI(Smoke|Recovery)$$" | tee "$$VALIDATION_DIR/smoke-todoist-reconciliation.txt"'

smoke-metrics:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./cmd/shipit -run "^TestMetricsCLISmoke$$" | tee "$$VALIDATION_DIR/smoke-metrics.txt"'

smoke-daily-reports:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./cmd/shipit -run "^TestDailyReportsCLI(Smoke|Scheduled)$$" | tee "$$VALIDATION_DIR/smoke-daily-reports.txt"'

smoke-overview:
	mkdir -p "$$VALIDATION_DIR"
	bash -o pipefail -c 'go test -count=1 -v ./cmd/shipit -run "^TestOverviewCLISmoke$$" | tee "$$VALIDATION_DIR/smoke-overview.txt"'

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

clean:
	rm -f bin/shipit

else

.PHONY: compose-config dev-image test-cli-runner check-cli-test-count
compose = env -u COMPOSE_PROJECT_NAME docker compose --env-file /dev/null --file .devcontainer/compose.yaml
checks-run = $(compose) run --rm --no-deps --pull never -T -e VALIDATION_DIR checks
cli-tests = bash .devcontainer/cli-tests.sh $@ $(compose)

compose-config:
	bash .devcontainer/prepare.sh

dev-image: compose-config
	$(compose) build dev

# Release needs the common Git directory of a linked worktree, which only
# the dev service mounts. The container itself has no network.
.PHONY: release release-test
release release-test: dev-image
	$(compose) run --rm --no-deps --pull never -T dev make --no-print-directory $@

dev: compose-config
	$(compose) up --build --detach --no-recreate dev

shell: dev
	$(compose) exec $$(if ! test -t 0 || ! test -t 1; then printf '%s' -T; fi) dev bash

$(checks): dev-image
	$(checks-run) make --no-print-directory $@

test test-race: dev-image
	@status=0; \
	$(checks-run) make --no-print-directory $@-packages || status=$$?; \
	$(cli-tests) || status=$$?; \
	exit "$$status"

coverage: dev-image
	@status=0; \
	$(checks-run) make --no-print-directory coverage-packages || status=$$?; \
	$(cli-tests) || status=$$?; \
	if [ "$$status" -ne 0 ]; then exit "$$status"; fi; \
	$(checks-run) make --no-print-directory coverage-combine

test-cli-runner:
	bash .devcontainer/cli-runner-test.sh

check-cli-test-count:
	@bash .devcontainer/cli-tests.sh check-count

test-cli test-cli-race: check-cli-test-count dev-image
smoke-service-macos smoke-shaping-handoff smoke-released-build smoke-overview-interactions smoke-todoist-auth: dev-image
smoke-service-macos smoke-shaping-handoff smoke-released-build smoke-overview-interactions smoke-todoist-auth test-cli test-cli-race:
	$(cli-tests)

release-journey: dev-image
	$(cli-tests)

smoke:
	$(MAKE) --no-print-directory -k $(smokes)

validate:
	$(MAKE) --no-print-directory -k lint build test-cli-runner test test-race coverage $(smokes) security

endif
