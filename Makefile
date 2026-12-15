PREFIX ?= $(shell pwd)
MODULE := gitlab.com/crusoeenergy/island/managed-platform-services/crusoe-watch-agent-v2

BUILDDIR := ${PREFIX}/dist
GO_LDFLAGS := -ldflags "-s -w -X '${MODULE}/internal/version.Version=$${CI_COMMIT_REF_NAME:-dev}'"

GOLANGCI_VERSION = v1.63.4
GOTESTSUM_VERSION = v1.13.0
GOCOVER_VERSION = v1.4.0
VECTOR_VERSION := $(shell grep '^vector:' dependencies.yaml | awk '{print $$2}' | tr -d '"')
GO_COVER_PACKAGES = $(shell go list ${MODULE}/... | grep -v -e '/ci/' | tr '\n' ',')

.PHONY: build
build: build-cwa-manager build-report-runner build-cwa-updater

.PHONY: build-cwa-manager
build-cwa-manager:
	@go build -o ${BUILDDIR}/cwa-manager ${GO_LDFLAGS} ./cmd/cwa-manager

.PHONY: build-report-runner
build-report-runner:
	@go build -o ${BUILDDIR}/report-runner ${GO_LDFLAGS} ./cmd/report-runner

.PHONY: build-cwa-updater
build-cwa-updater:
	@go build -o ${BUILDDIR}/cwa-updater ${GO_LDFLAGS} ./cmd/cwa-updater

.PHONY: cross
cross:
	@GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o ${BUILDDIR}/cwa-manager ${GO_LDFLAGS} ./cmd/cwa-manager
	@GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o ${BUILDDIR}/report-runner ${GO_LDFLAGS} ./cmd/report-runner
	@GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o ${BUILDDIR}/cwa-updater ${GO_LDFLAGS} ./cmd/cwa-updater

.PHONY: test
test:
	@go test -v ./...

.PHONY: ci
ci: test-ci build-deps lint-ci

.PHONY: build-deps
build-deps:
	@go install github.com/golangci/golangci-lint/cmd/golangci-lint@${GOLANGCI_VERSION}

.PHONY: test-ci
test-ci:
	@go mod tidy
	@git diff --exit-code go.mod go.sum
	@go install gotest.tools/gotestsum@${GOTESTSUM_VERSION}
	@go install github.com/boumenot/gocover-cobertura@${GOCOVER_VERSION}
	@gotestsum --junitfile tests.xml -- -coverpkg="${GO_COVER_PACKAGES}" -coverprofile=coverage.out -covermode=atomic -race -v ./...
	@go tool cover -func=coverage.out
	@gocover-cobertura < coverage.out > coverage.xml

.PHONY: lint-ci
lint-ci:
	@golangci-lint version
	@golangci-lint run -v ./... --out-format code-climate > golangci-lint.json

.PHONY: lint
lint:
	@golangci-lint run ./...

.PHONY: shellcheck
shellcheck:
	@command -v shellcheck >/dev/null || { echo "install: brew install shellcheck"; exit 1; }
	@shellcheck vm/crusoe_watch_agent.sh

.PHONY: vector-validate
vector-validate:
	@command -v vector >/dev/null || { echo "install: brew install vectordotdev/brew/vector@${VECTOR_VERSION}  (or see https://vector.dev/docs/setup/installation/)"; exit 1; }
	@vector --version 2>&1 | grep -qF "${VECTOR_VERSION}" || { echo "wrong vector version: expected ${VECTOR_VERSION}, got $$(vector --version 2>&1 | head -1)"; exit 1; }
	@mkdir -p ${BUILDDIR}/vector-configs
	@AGENT_VERSION=dev \
	 CRUSOE_CLUSTER_ID=test-cluster \
	 CRUSOE_MONITORING_TOKEN=test-token \
	 CMKV2_CP_LOG_TOKEN=test-token \
	 CRUSOE_PROJECT_ID=test-project \
	 HOST_IP=127.0.0.1 \
	 KUBELET_TOKEN=test-token \
	 LOGS_INGRESS_ENDPOINT=https://example.com \
	 TELEMETRY_INGRESS_ENDPOINT=https://example.com \
	 VECTOR_VERSION=${VECTOR_VERSION} \
	 VM_ID=test-vm \
	 sh -c 'for gpu in none nvidia amd; do \
	    for cme_flag in "" "--cme"; do \
	        suffix=""; [ -n "$$cme_flag" ] && suffix="-cme"; \
	        name="vm-$${gpu}$${suffix}"; \
	        go run ./ci/vector-config-dump --gpu=$$gpu $$cme_flag > ${BUILDDIR}/vector-configs/$$name.yaml; \
	        echo "Validating $$name"; \
	        vector validate --no-environment ${BUILDDIR}/vector-configs/$$name.yaml || exit 1; \
	    done; \
	 done; \
	 go run ./ci/vector-config-dump --platform=k8s > ${BUILDDIR}/vector-configs/k8s.yaml; \
	 echo "Validating k8s"; \
	 vector validate --no-environment ${BUILDDIR}/vector-configs/k8s.yaml || exit 1; \
	 go run ./ci/vector-config-dump --platform=k8s --cmkv2cp > ${BUILDDIR}/vector-configs/k8s-cmkv2cp.yaml; \
	 echo "Validating k8s-cmkv2cp"; \
	 vector validate --no-environment ${BUILDDIR}/vector-configs/k8s-cmkv2cp.yaml || exit 1'

# Runs the CMKv2 CP `vector test` suite against the rendered CP config, with uid_map.csv pointed at
# the suite's fixture (the rendered config reads it from /etc/vector).
.PHONY: vector-test
vector-test: vector-validate
	@sed 's#/etc/vector/uid_map.csv#$(CURDIR)/internal/vector/testdata/cmkv2_uid_map.csv#' \
	    ${BUILDDIR}/vector-configs/k8s-cmkv2cp.yaml > ${BUILDDIR}/vector-configs/k8s-cmkv2cp-test.yaml
	@echo "Testing k8s-cmkv2cp"
	@AGENT_VERSION=dev CMKV2_CP_LOG_TOKEN=test-token vector test \
	    ${BUILDDIR}/vector-configs/k8s-cmkv2cp-test.yaml internal/vector/testdata/cmkv2_cp_vector_test.yaml

.PHONY: clean
clean:
	@rm -rf ${BUILDDIR}

.PHONY: run
run: build-cwa-manager
	@${BUILDDIR}/cwa-manager
