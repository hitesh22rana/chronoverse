# A bash-as-sh recipe shell imports exported SHELLOPTS, BASHOPTS
# and BASH_FUNC_<name>%% functions; noexec would parse recipes
# without running them and report success, and an exported
# function would shadow a recipe command. The list below covers
# every shadowable command name the recipes invoke directly.
# Clear them before any recipe shell starts; the wasm recipes
# also strip the options for the script child, and the scripts
# unset inherited functions themselves. Lazy $(shell) version
# discovery inherits the caller environment, so it unsets the
# go and env functions itself; noexec there fails closed with
# an empty version instead of silently succeeding.
override SHELLOPTS :=
override BASHOPTS :=
override BASH_FUNC_env%% :=
override BASH_FUNC_node%% :=
override BASH_FUNC_mkdir%% :=
override BASH_FUNC_go%% :=
override BASH_FUNC_pwd%% :=
override BASH_FUNC_test%% :=
override BASH_FUNC_printf%% :=
override BASH_FUNC_echo%% :=
override BASH_FUNC_[%% :=
override BASH_FUNC_buf%% :=
override BASH_FUNC_rm%% :=
override BASH_FUNC_kubectl%% :=
override BASH_FUNC_python3%% :=
override BASH_FUNC_command%% :=
override BASH_FUNC_true%% :=

GO_BIN?=$(CURDIR)/.bin
ifndef PROTOC_GEN_GO_VERSION
PROTOC_GEN_GO_VERSION=$(shell unset -f go env 2>/dev/null; go list -m -f '{{.Version}}' google.golang.org/protobuf)
endif
PROTOC_GEN_GO_GRPC_VERSION?=v1.6.2
ifndef MOCKGEN_VERSION
MOCKGEN_VERSION=$(shell unset -f go env 2>/dev/null; go list -m -f '{{.Version}}' go.uber.org/mock)
endif
BUF_VERSION?=v1.76.0
GOLANGCI_LINT_VERSION?=v2.16.0
export PATH := $(GO_BIN):$(PATH)
PKG_PATH=github.com/hitesh22rana/chronoverse/internal/pkg/svc
APP_VERSION?=v0.0.1

.PHONY: generate
generate:
	@command -v buf > /dev/null 2>&1 || (echo "buf is not installed. Run 'make tools/generate' to install the pinned buf ${BUF_VERSION} into .bin/." && exit 1)
	@version=$$(buf --version) || exit 1; \
	want='${BUF_VERSION}'; want=$${want#v}; \
	if [ "$$version" != "$$want" ]; then \
		echo "buf version mismatch: found v$$version, want ${BUF_VERSION}. Run 'make tools/generate' to install the pinned buf into .bin/."; \
		exit 1; \
	fi
	@rm -rf pkg/proto && buf dep update && buf generate

.PHONY: dependencies
dependencies: generate
	@go mod tidy -v

.PHONY: lint
lint: dependencies
	@${GO_BIN}/golangci-lint run

.PHONY: lint/fix
lint/fix: dependencies
	@${GO_BIN}/golangci-lint run --fix

# Coverage is opt-in and rides along with the test runs that already gate the
# build: make test/short COVERPROFILE=<file> instruments the same `go test`
# invocation, no second run. COVERMODE defaults to atomic because -race needs
# atomic counters, and both targets must agree for their profiles to merge.
COVERMODE?=atomic
# Discover each application tree after dependencies regenerate pkg/proto. A
# package outside these trees is a stop, not a skip: otherwise a new tree lands
# untested and CI stays green.
GO_PACKAGES_REQUIRES=cmd internal pkg
# go list can succeed without matching packages; reject empty trees too, then
# reject any package ./... reports that no required tree covers, ignoring the
# Go files node_modules carries. One line lets $(eval) capture the whole snapshot.
GO_PACKAGES_DISCOVER=unset -f '[' go grep printf tr 2>/dev/null; packages=''; for tree in $(GO_PACKAGES_REQUIRES); do found=$$(go list ./$$tree/...) || exit 1; if [ -z "$$found" ]; then printf 'make: Go package discovery failed: ./%s/... resolved no packages\n' "$$tree" >&2; exit 1; fi; packages="$$packages $$found"; done; packages=$$(printf '%s' "$$packages" | tr '\n' ' '); all=$$(go list ./...) || exit 1; for stray in $$(printf '%s\n' "$$all" | grep -v /node_modules/); do case " $$packages " in *" $$stray "*) ;; *) printf 'make: Go package discovery missed %s: add its tree to GO_PACKAGES_REQUIRES in the Makefile\n' "$$stray" >&2; exit 1 ;; esac; done; printf '%s' "$$packages"
# Capture once per recipe for both package arguments and COVERPKG.
define discover-go-packages
$(eval GO_PACKAGES := $(shell $(GO_PACKAGES_DISCOVER)))
endef
GO_PACKAGES_REQUIRED=$(if $(strip $(GO_PACKAGES)),true,$(error Go package discovery failed))
empty:=
space:=$(empty) $(empty)
comma:=,
COVERPKG=$(subst $(space),$(comma),$(strip $(GO_PACKAGES)))
COVERFLAGS=$(if $(COVERPROFILE),-covermode=$(COVERMODE) -coverprofile=$(COVERPROFILE) -coverpkg=$(COVERPKG))

# Where the per-job profiles are staged before they are merged, outside
# target/coverage, which crap_report.py clears between runs.
COVERAGE_INPUTS=target/coverage-inputs
UNIT_COVERPROFILE=$(COVERAGE_INPUTS)/unit/coverage.out
INTEGRATION_COVERPROFILE=$(COVERAGE_INPUTS)/integration/coverage.out
INTEGRATION_PARALLELISM?=1
# Optional space-separated package subset for CI shards. Empty runs every
# discovered package; a shard entry outside the discovered set fails below
# instead of silently testing nothing.
INTEGRATION_PACKAGES?=
COMMAND_COVERAGE_DIR=$(abspath $(COVERAGE_INPUTS)/command-native)
DASHBOARD_LCOV=dashboard/coverage/lcov.info
STATIC_LCOV=static/coverage/lcov.info
TOOLING_LCOV=$(COVERAGE_INPUTS)/tooling/lcov.info

# Interpreter that has the pinned crapper installed (see docs/coverage.md).
PYTHON?=python3

# Merges the profiles the test jobs wrote and scores the handwritten sources.
# Native process profiles supplement the test-driver profiles; no suite is rerun here.
.PHONY: coverage/crap
coverage/crap:
	@set --; \
	if [ -d "$(COMMAND_COVERAGE_DIR)" ]; then \
		for profile in "$(COMMAND_COVERAGE_DIR)"/*/coverage.out; do \
			[ -f "$$profile" ] || continue; \
			set -- "$$@" --go-native "$$profile"; \
		done; \
	fi; \
	$(PYTHON) scripts/coverage/crap_report.py \
		--go-unit $(UNIT_COVERPROFILE) \
		--go-integration $(INTEGRATION_COVERPROFILE) \
		"$$@" \
		--dashboard-lcov $(DASHBOARD_LCOV) \
		$(if $(wildcard $(STATIC_LCOV)),--static-lcov $(STATIC_LCOV)) \
		$(if $(wildcard $(TOOLING_LCOV)),--tooling-lcov $(TOOLING_LCOV))

.PHONY: coverage/tooling
coverage/tooling:
	@$(PYTHON) -m coverage run -m unittest discover -s scripts/coverage -t scripts/coverage
	@$(PYTHON) -m coverage run --append -m unittest discover -s scripts/timezone -t scripts/timezone
	@$(PYTHON) -m coverage run --append -m unittest discover -s scripts/ci -t scripts/ci
	@$(PYTHON) -m coverage lcov
	@$(PYTHON) -m coverage json

# Builds the dashboard schedule preview WebAssembly bundle (wallcron,
# version from go.mod) into dashboard/public/wasm/. Generated and
# gitignored; the dashboard Docker image and CI run the same script,
# so local dashboard development is the only place this is manual.
# Unit tests mock the worker and do not need it.
.PHONY: dashboard/wasm
dashboard/wasm:
	@env -u SHELLOPTS -u BASHOPTS ./scripts/dashboard/build-wallcron-wasm.sh

# The build retains every content-addressed asset it publishes,
# so a reader holding an earlier manifest never finds its binary
# deleted; this separate cleanup reclaims assets the current
# manifest does not name once they are older than the retention
# window (7 days).
.PHONY: dashboard/wasm-clean
dashboard/wasm-clean:
	@env -u SHELLOPTS -u BASHOPTS ./scripts/dashboard/clean-wallcron-wasm.sh

# Tests the bundle build and cleanup scripts with a fake Go
# toolchain: hashing failures fail closed, published assets are
# retained, and cleanup respects the manifest and retention.
.PHONY: dashboard/wasm-scripts-test
dashboard/wasm-scripts-test:
	@env -u SHELLOPTS -u BASHOPTS sh ./scripts/dashboard/build-wallcron-wasm.test.sh

# Runs the built bundle in Node against fold, gap, skipped-day,
# no-occurrence and invalid cases. Needs dashboard/wasm first.
.PHONY: dashboard/wasm-smoke
dashboard/wasm-smoke:
	@node dashboard/scripts/wallcron-wasm-smoke.mjs

# Runs the js/wasm command tests under Node and writes their atomic
# coverage profile where coverage/crap already looks for native
# command profiles. Native package discovery cannot see the
# js/wasm-only command, so without this its functions would be
# unmeasured in the whole-scope gate; CI produces the same profile
# in the dashboard job and the coverage job scores it. The test runs
# with a stripped environment because the Go WebAssembly runtime
# rejects a large inherited environment outright.
.PHONY: dashboard/wasm-coverage
dashboard/wasm-coverage:
	@mkdir -p $(COMMAND_COVERAGE_DIR)/wallcron-wasm
	@env -i PATH="$$PATH" HOME="$$HOME" TMPDIR="$$TMPDIR" \
		GOCACHE="$$(go env GOCACHE)" GOMODCACHE="$$(go env GOMODCACHE)" \
		GOTMPDIR="$$(go env GOTMPDIR)" GOPROXY="$$(go env GOPROXY)" \
		GOSUMDB="$$(go env GOSUMDB)" HTTP_PROXY="$$HTTP_PROXY" \
		HTTPS_PROXY="$$HTTPS_PROXY" NO_PROXY="$$NO_PROXY" \
		GOOS=js GOARCH=wasm go test -covermode=$(COVERMODE) \
		-exec "$$(go env GOROOT)/lib/wasm/go_js_wasm_exec" \
		-coverprofile=$(COMMAND_COVERAGE_DIR)/wallcron-wasm/coverage.out \
		-coverpkg=./cmd/wallcron-wasm \
		./cmd/wallcron-wasm -count=1

# Runs every unit suite with the race detector. Docker-backed integration
# tests self-skip under -short and are covered by test/integration.
.PHONY: test/short
test/short: dependencies
	@$(call discover-go-packages)$(GO_PACKAGES_REQUIRED)
	@if [ -n "$(COVERPROFILE)" ]; then mkdir -p $(dir $(COVERPROFILE)); fi
	@go test -race -short $(strip $(COVERFLAGS)) $(GO_PACKAGES)

# Runs all Docker-backed suites (Testcontainers and direct-daemon tests) by
# selecting every TestIntegration* test. Requires a running Docker daemon.
# Give every package binary its own Ryuk session before Testcontainers initializes.
# Keep local concurrency conservative; CI opts into bounded parallelism.
# The explicit -timeout leaves headroom over Go's default 10m per-package
# limit: the joblogs suite boots five containers plus sequential Eventually
# windows.
.PHONY: test/integration
test/integration: export CHRONOVERSE_COMMAND_COVERAGE_DIR=$(if $(COVERPROFILE),$(COMMAND_COVERAGE_DIR))
test/integration: dependencies
	@$(call discover-go-packages)$(GO_PACKAGES_REQUIRED)
	@if [ -n "$(COVERPROFILE)" ]; then mkdir -p $(dir $(COVERPROFILE)); rm -rf "$(COMMAND_COVERAGE_DIR)"; fi
	@packages='$(strip $(INTEGRATION_PACKAGES))'; \
	if [ -n "$$packages" ]; then \
		for package in $$packages; do \
			found=; \
			for discovered in $(GO_PACKAGES); do \
				if [ "$$package" = "$$discovered" ]; then found=1; break; fi; \
			done; \
			if [ -z "$$found" ]; then \
				printf 'make: INTEGRATION_PACKAGES entry %s is not a discovered package\n' "$$package" >&2; exit 1; \
			fi; \
		done; \
	else \
		packages='$(GO_PACKAGES)'; \
	fi; \
	go test -p $(INTEGRATION_PARALLELISM) -race -v -count=1 -timeout=20m -exec '$(PYTHON) "$(abspath scripts/test/integration_exec.py)"' -run 'TestIntegration' $(strip $(COVERFLAGS)) $$packages

.PHONY: k8s/setup
k8s/setup:
	@./scripts/k8s/setup.sh

.PHONY: compose/validate
compose/validate:
	@./scripts/compose/validate.sh

.PHONY: k8s/render/local
k8s/render/local:
	@kubectl kustomize infra/k8s/overlays/local

.PHONY: k8s/render/production
k8s/render/production:
	@kubectl kustomize infra/k8s/overlays/production

.PHONY: k8s/dry-run/local
k8s/dry-run/local:
	@kubectl apply --dry-run=client --validate=false -k infra/k8s/overlays/local

.PHONY: k8s/dry-run/production
k8s/dry-run/production:
	@kubectl apply --dry-run=client --validate=false -k infra/k8s/overlays/production

# Tool subsets, so CI installs only what a job runs: Go job targets
# regenerate stubs via dependencies (the proto job runs generate
# directly), only the lint job needs golangci-lint, and no CI job runs
# mockgen. `make tools` remains the local all-tools install.
.PHONY: tools tools/generate tools/lint tools/mockgen
.PHONY: tools/versions/generate tools/versions/lint tools/versions/mockgen
tools: tools/generate tools/lint tools/mockgen

# Expected tool versions per subset, one "name version" line each, so
# setup can version-check restored binaries against the same pins it
# installs, without expanding derivations for subsets nobody asked for.
tools/versions/generate:
	@protoc='${PROTOC_GEN_GO_VERSION}'; \
	test -n '${BUF_VERSION}' -a -n "$$protoc" -a -n '${PROTOC_GEN_GO_GRPC_VERSION}' || { echo 'generate tool version derivation failed' >&2; exit 1; }; \
	printf '%s\n' 'buf ${BUF_VERSION}' "protoc-gen-go $$protoc" 'protoc-gen-go-grpc ${PROTOC_GEN_GO_GRPC_VERSION}'

tools/versions/lint:
	@test -n '${GOLANGCI_LINT_VERSION}' || { echo 'golangci-lint version pin is empty' >&2; exit 1; }
	@printf '%s\n' 'golangci-lint ${GOLANGCI_LINT_VERSION}'

tools/versions/mockgen:
	@mockgen='${MOCKGEN_VERSION}'; \
	test -n "$$mockgen" || { echo 'mockgen version derivation failed' >&2; exit 1; }; \
	printf '%s\n' "mockgen $$mockgen"

tools/generate:
	@mkdir -p ${GO_BIN}
	@GOBIN=${GO_BIN} go install github.com/bufbuild/buf/cmd/buf@${BUF_VERSION}
	@GOBIN=${GO_BIN} go install google.golang.org/protobuf/cmd/protoc-gen-go@${PROTOC_GEN_GO_VERSION}
	@GOBIN=${GO_BIN} go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@${PROTOC_GEN_GO_GRPC_VERSION}

tools/lint:
	@mkdir -p ${GO_BIN}
	@GOBIN=${GO_BIN} go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@${GOLANGCI_LINT_VERSION}

tools/mockgen:
	@mkdir -p ${GO_BIN}
	@GOBIN=${GO_BIN} go install go.uber.org/mock/mockgen@${MOCKGEN_VERSION}

.PHONY: mockgen
mockgen: tools/mockgen
	@go generate -v ./...

SERVICES := users-service workflows-service jobs-service notifications-service analytics-service scheduling-worker workflow-worker execution-worker runtime-agent joblogs-processor analytics-processor outbox-relay database-migration server
BUILD_TARGETS := $(addprefix build/,$(SERVICES))
RUN_TARGETS := $(addprefix run/,$(SERVICES))

.PHONY: $(BUILD_TARGETS) $(RUN_TARGETS) build/all

ISSUER = $*
build/database-migration: ISSUER = server

$(BUILD_TARGETS): build/%: dependencies
	@CGO_ENABLED=0 go build -ldflags "-X '${PKG_PATH}.version=${APP_VERSION}' -X '${PKG_PATH}.name=$*' -X '${PKG_PATH}.authPrivateKeyPath=certs/issuers/$(ISSUER)/auth.ed' -X '${PKG_PATH}.authPublicKeyPath=certs/issuers/$(ISSUER)/auth.ed.pub'" -o ./.bin/$* ./cmd/$*

build/all: $(BUILD_TARGETS)
	@echo "All services and workers built successfully."

$(RUN_TARGETS): run/%: build/%
	@./.bin/$*
