.PHONY: verify-prepush verify-frontend-deps verify-ansible-lint verify-marketing-browser verify-frontend-test verify-go-lint verify-go-build verify-sdks verify-frontend-build verify-yugabyte-contracts verify-yugabyte-contracts-deps verify-frontend-lint verify-generated-contracts test-frontend-components buildbuild-images build-bin-commodore build-bin-quartermaster build-bin-purser build-bin-decklog build-bin-foghorn build-bin-helmsman build-bin-periscope-ingest build-bin-periscope-query build-bin-periscope-metering build-bin-signalman build-bin-bridge build-bin-navigator build-bin-privateer build-bin-deckhand build-bin-steward build-bin-skipper build-bin-chandler build-bin-lookout build-bin-bosun build-bin-cli cli-embed-assets \
		build-image-commodore build-image-quartermaster build-image-purser build-image-decklog build-image-foghorn build-image-periscope-ingest build-image-periscope-query build-image-periscope-metering build-image-signalman build-image-bridge build-image-logbook test-logbook-image-health build-image-navigator build-image-deckhand build-image-steward build-image-skipper build-image-chandler build-image-lookout build-image-bosun \
		proto proto-check sqlc sqlc-check graphql graphql-events verify-graphql-events graphql-frontend graphql-tray graphql-all clean version install-tools verify test test-cli test-pkg test-topology test-crypto-evm test-dashboards test-alert-rules test-commodore test-quartermaster test-purser test-decklog test-foghorn test-helmsman test-periscope-ingest test-periscope-query test-media-topology-real-clickhouse test-signalman test-bridge test-navigator test-privateer test-deckhand test-steward test-skipper test-chandler test-lookout test-bosun coverage env frontend-env tidy update outdated fmt format \
		lint lint-go lint-frontend check-frontend-types lint-all lint-fix lint-report lint-analyze ci-local ci-local-go ci-local-frontend \
		validate-migrations verify-release-state test-release-state test-release-preflight release-preflight release-tag verify-schema verify-schema-migrations verify-schema-migrations-core verify-schema-postgres verify-navigator-db verify-lookout-db verify-bosun-db verify-skipper-db verify-periscope-metering-db verify-periscope-ingest-db verify-periscope-query-db verify-periscope-metering-chain verify-commodore-db verify-quartermaster-db verify-quartermaster-yugabyte-db verify-foghorn-db verify-foghorn-valkey verify-foghorn-test-selection verify-schema-yugabyte verify-schema-yugabyte-schema verify-schema-yugabyte-selection-contracts verify-schema-yugabyte-engine-contracts verify-schema-yugabyte-database-contracts verify-yugabyte-contract-lanes verify-yugabyte-service-suites verify-yugabyte-services verify-yugabyte-service verify-yugabyte-database verify-yugabyte-role-engine yugabyte-role-engine-contracts yugabyte-role-engine-collections yugabyte-role-engine-contracts-a yugabyte-role-engine-contracts-b verify-yugabyte-shared-fixture yugabyte-lane-1 yugabyte-lane-2 yugabyte-lane-3 yugabyte-lane-4 yugabyte-lane-5 yugabyte-lane-6 yugabyte-ci-matrix verify-yugabyte-commodore-contracts verify-yugabyte-purser-contracts verify-yugabyte-navigator-contracts verify-yugabyte-skipper-contracts verify-yugabyte-lookout-contracts verify-yugabyte-bosun-contracts verify-yugabyte-quartermaster-contracts verify-yugabyte-periscope-metering-contracts verify-yugabyte-foghorn-contracts verify-yugabyte-foghorn-contracts-a verify-yugabyte-foghorn-contracts-b verify-yugabyte-ha measure-yugabyte-connection-warmth verify-schema-clickhouse verify-feature-registry generate-pricing-catalog verify-pricing-catalog seed-demo seed-demo-postgres seed-demo-clickhouse reset-demo-databases-plan reset-demo-databases release-plan test-release-plan \
		verify-backup-restore-postgres verify-backup-restore-clickhouse verify-backup-restore-yugabyte \
		dead-code-install dead-code-go dead-code-ts dead-code-report dead-code \
		ansible-lint-image ansible-galaxy-install ansible-lint ansible-yamllint ansible-test ansible-check ansible-molecule ansible-molecule-run ansible-molecule-role ansible-molecule-all provision-hello

# Prefer annotated git tags like v1.2.3; fallback to describe or dev
VERSION ?= $(shell git describe --tags --match "v[0-9]*" --exact-match 2>/dev/null || git describe --tags --match "v[0-9]*" --dirty --always 2>/dev/null || echo "0.0.0-dev")
GIT_COMMIT ?= $(shell git rev-parse HEAD 2>/dev/null || echo "unknown")
BUILD_DATE ?= $(shell date -u '+%Y-%m-%dT%H:%M:%SZ')
GO_BUILD_TAGS ?= nomsgpack
GO_TAG_FLAGS = $(if $(strip $(GO_BUILD_TAGS)),-tags=$(GO_BUILD_TAGS),)
GO_LINT_TAG_FLAGS = $(if $(strip $(GO_BUILD_TAGS)),--build-tags=$(GO_BUILD_TAGS),)
# Every recipe and the scripts it calls run Go with these flags, so worktrees share one build cache.
export GOFLAGS := $(shell $(abspath $(dir $(lastword $(MAKEFILE_LIST))))/scripts/go-flags.sh)
SQLC_VERSION ?= v1.31.1
GOLANGCI_LINT_VERSION ?= v2.14.0

# component_ldflags(binary_name, source_dir) returns the -ldflags block that
# injects platform + per-component version fields into a go build. Components
# ship in lockstep with the platform, so ComponentVersion equals VERSION; the
# field is kept for runtime logs/metrics that read it.
define component_ldflags
-ldflags "-X github.com/Livepeer-FrameWorks/monorepo/pkg/version.Version=$(VERSION) \
          -X github.com/Livepeer-FrameWorks/monorepo/pkg/version.GitCommit=$(GIT_COMMIT) \
          -X github.com/Livepeer-FrameWorks/monorepo/pkg/version.BuildDate=$(BUILD_DATE) \
          -X github.com/Livepeer-FrameWorks/monorepo/pkg/version.ComponentName=$(1) \
          -X github.com/Livepeer-FrameWorks/monorepo/pkg/version.ComponentVersion=$(VERSION)"
endef

# component_build_args(binary_name, source_dir) returns the docker build-args
# that inject the same fields into image builds via the per-service Dockerfiles.
define component_build_args
--build-arg VERSION=$(VERSION) \
--build-arg GIT_COMMIT=$(GIT_COMMIT) \
--build-arg BUILD_DATE=$(BUILD_DATE) \
--build-arg COMPONENT_NAME=$(1) \
--build-arg COMPONENT_VERSION=$(VERSION)
endef

# All microservices (only services with actual binaries)
SERVICES = network-observer network-prober commodore quartermaster purser decklog foghorn helmsman periscope-ingest periscope-query periscope-metering signalman bridge navigator privateer deckhand steward skipper chandler lookout bosun

# All Go modules (including pkg for testing)
# The Go modules a CI checkout contains. Tracked files only: agent worktrees and
# other untracked checkouts nested in the repository are not this commit's code.
GO_SERVICES = $(shell git ls-files -- 'go.mod' '*/go.mod' | xargs -n1 dirname | sort -u | sed 's|^|./|')
GO_GET_ARGS ?= -u all
PNPM_UP_ARGS ?= -r

SERVICE_DIR_commodore = api_control
SERVICE_DIR_quartermaster = api_tenants
SERVICE_DIR_purser = api_billing
SERVICE_DIR_decklog = api_firehose
SERVICE_DIR_foghorn = api_balancing
SERVICE_DIR_helmsman = api_sidecar
SERVICE_DIR_periscope-ingest = api_analytics_ingest
SERVICE_DIR_periscope-query = api_analytics_query
SERVICE_DIR_periscope-metering = api_analytics_query
SERVICE_DIR_signalman = api_realtime
SERVICE_DIR_bridge = api_gateway
SERVICE_DIR_navigator = api_dns
SERVICE_DIR_privateer = api_mesh
SERVICE_DIR_deckhand = api_ticketing
SERVICE_DIR_steward = api_forms
SERVICE_DIR_skipper = api_consultant
SERVICE_DIR_chandler = api_assets
SERVICE_DIR_lookout = api_incidents
SERVICE_DIR_bosun = api_webhooks
SERVICE_DIR_network-observer = api_network_observer
SERVICE_DIR_network-prober = api_network_observer
SERVICE_DIR_cli = cli
SERVICE_DIR_pkg = pkg

# Unit tests use Go's test cache (scripts/go-test-module.sh); packages whose
# tests start subprocesses always rerun. GO_TEST_COUNT=N repeats every test N
# times; GO_TEST_CACHE=0 reruns everything once. CI (test-junit, coverage) and
# the DB contracts always run uncached.
define run-go-tests
	@echo "Running unit tests for $(1)..."
	@(cd $(2) && go mod tidy) && \
		GO_TAG_FLAGS='$(GO_TAG_FLAGS)' GO_TEST_FLAGS='$(GO_TEST_FLAGS)' GO_TEST_COUNT='$(GO_TEST_COUNT)' GO_TEST_CACHE='$(GO_TEST_CACHE)' \
		$(CURDIR)/scripts/go-test-module.sh $(2) $(GO_TEST_PACKAGES)
endef

GO_TEST_PACKAGES ?= ./...
GO_TEST_FLAGS ?=
GO_TEST_COUNT ?=
GO_TEST_CACHE ?= 1
GO_TEST_ENV = GO_TAG_FLAGS='$(GO_TAG_FLAGS)' GO_TEST_COUNT='$(GO_TEST_COUNT)' GO_TEST_CACHE='$(GO_TEST_CACHE)'

proto:
	cd pkg/proto && make proto

proto-check:
	cd pkg/proto && make proto-check

# Domain event schemas must stay compatible with the latest release tag:
# public events at FILE level, internal events and the envelope at WIRE level.
proto-breaking:
	@test -n "$(SCHEMA_VERIFY_FROM_TAG)" || { echo "ERROR: no release tag reachable from HEAD (fetch tags first)"; exit 1; }
	cd pkg/proto && make proto-breaking AGAINST_TAG='$(SCHEMA_VERIFY_FROM_TAG)'

sqlc:
	@$(MAKE) --no-print-directory sqlc-purser
	cd api_dns && go run github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION) generate
	cd api_consultant && go run github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION) generate
	cd api_analytics_query && go run github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION) generate
	@$(MAKE) --no-print-directory sqlc-commodore
	@$(MAKE) --no-print-directory sqlc-quartermaster
	@$(MAKE) --no-print-directory sqlc-foghorn
	@$(MAKE) --no-print-directory sqlc-lookout

.PHONY: sqlc-lookout
sqlc-lookout:
	cd api_incidents && go run github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION) generate

.PHONY: sqlc-foghorn
sqlc-foghorn:
	cd api_balancing && go run github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION) generate

.PHONY: sqlc-quartermaster
sqlc-quartermaster:
	cd api_tenants && go run github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION) generate

.PHONY: sqlc-purser
sqlc-purser:
	cd api_billing && go run github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION) generate

.PHONY: sqlc-commodore
sqlc-commodore:
	cd api_control && go run github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION) generate

sqlc-check: sqlc
	@git diff --exit-code -- api_billing/internal/database/purserdb
	@git diff --exit-code -- api_dns/internal/database/navigatordb
	@git diff --exit-code -- api_consultant/internal/database/skipperdb
	@git diff --exit-code -- api_analytics_query/internal/database/meteringdb
	@git diff --exit-code -- api_control/internal/database/commodoredb
	@git diff --exit-code -- api_tenants/internal/database/quartermasterdb
	@git diff --exit-code -- api_balancing/internal/database/foghorndb
	@git diff --exit-code -- api_incidents/internal/database/lookoutdb
	@test -z "$$(git status --porcelain --untracked-files=all -- api_billing/internal/database/purserdb api_dns/internal/database/navigatordb api_consultant/internal/database/skipperdb api_analytics_query/internal/database/meteringdb api_control/internal/database/commodoredb api_tenants/internal/database/quartermasterdb api_balancing/internal/database/foghorndb api_incidents/internal/database/lookoutdb)" || { \
		echo "ERROR: sqlc generated files are untracked or stale; run make sqlc"; \
		git status --short --untracked-files=all -- api_billing/internal/database/purserdb api_dns/internal/database/navigatordb api_consultant/internal/database/skipperdb api_analytics_query/internal/database/meteringdb api_control/internal/database/commodoredb api_tenants/internal/database/quartermasterdb api_balancing/internal/database/foghorndb api_incidents/internal/database/lookoutdb; \
		exit 1; \
	}

seed-demo: seed-demo-postgres seed-demo-clickhouse

seed-demo-postgres:
	@set -eu; \
	for db in quartermaster purser commodore foghorn periscope; do \
		echo "Seeding PostgreSQL database $$db..."; \
		docker compose exec -T postgres sh -c 'psql -v ON_ERROR_STOP=1 -U "$$1" -d "$$1"' sh "$$db" < "pkg/database/sql/seeds/demo/postgres/$$db.sql"; \
	done
	@# The S3 descriptor one-shot only fills cluster rows that exist; the seed creates the media cluster rows, so establish it again now.
	@docker compose up -d --no-deps storage-init >/dev/null

seed-demo-clickhouse:
	@echo "Seeding ClickHouse database periscope..."
	@docker compose exec -T clickhouse clickhouse-client --multiquery < pkg/database/sql/seeds/demo/clickhouse_demo_data.sql

reset-demo-databases-plan:
	@./scripts/reset-demo-databases.sh --plan

reset-demo-databases:
	@./scripts/reset-demo-databases.sh

# The public event types gqlgen binds are generated from the event registry first.
graphql: graphql-events
	cd api_gateway && make graphql

# Public event GraphQL types and their gqlgen models, from the event registry
# (scripts/eventsgql rewrites the delimited blocks in pkg/graphql/schema.graphql
# and api_gateway/gqlgen.yml).
graphql-events:
	@cd scripts/eventsgql && go run . -repo ../..

# Generator golden tests, then fail when either block differs from the registry.
verify-graphql-events:
	@cd scripts/eventsgql && go test ./... -count=1
	@cd scripts/eventsgql && go run . -check -repo ../..

graphql-frontend:
	cd website_application && pnpm run gql:codegen

graphql-tray:
	./scripts/generate-swift-gql.sh

# Everything generated from the schema, including the docs site's API
# reference, which verify-prepush checks.
graphql-all: graphql graphql-frontend graphql-tray graphql-sdk
	@$(MAKE) --no-print-directory generate-graphql-reference

.PHONY: verify-migration-release-state sdk-audit sdk-manifest generate-graphql-reference verify-graphql-reference verify-api-compat verify-schema-compat test-sdkcontract graphql-sdk graphql-sdk-ts test-sdk-ts \
	verify-sdk-generated sdk-release-gates sdk-version-sync generate-public-schema verify-public-schema verify-experimental-fields \
	generate-ops verify-ops

# Public SDK contract (pkg/graphql/public, docs/standards/graphql-deprecation.md).
# generate-public-schema writes pkg/graphql/public/schema.public.graphql, the
# schema without its @internal fields, which every SDK generator reads.
# generate-ops writes pkg/graphql/public/generated/: a default operation for
# every public root field and argument field no hand-written operation
# replaces (scripts/sdkcontract/defaultops.go has the rules).
# sdk-manifest rewrites the current line of majors/v<N>.json from all public
# operations; the compatibility checks read release schemas with git show, so
# they need the release tags fetched.
SDKCONTRACT = cd scripts/sdkcontract && go run .

generate-public-schema:
	@$(SDKCONTRACT) public-schema -repo ../..

verify-public-schema:
	@$(SDKCONTRACT) public-schema -repo ../.. -check

generate-ops: generate-public-schema
	@$(SDKCONTRACT) generate-ops -repo ../..

verify-ops:
	@$(SDKCONTRACT) generate-ops -repo ../.. -check

# Lists every @experimental field; fails once the pending release reaches a
# field's until release.
verify-experimental-fields:
	@$(SDKCONTRACT) experimental -repo ../..

sdk-audit:
	@$(SDKCONTRACT) audit -repo ../..

generate-graphql-reference:
	@$(SDKCONTRACT) reference -repo ../..

verify-graphql-reference:
	@$(SDKCONTRACT) reference -repo ../.. -check

sdk-manifest: generate-ops
	@$(SDKCONTRACT) manifest -repo ../..

verify-api-compat:
	@$(SDKCONTRACT) api-compat -repo ../..

verify-schema-compat:
	@$(SDKCONTRACT) schema-compat -repo ../..

test-sdkcontract:
	@cd scripts/sdkcontract && go mod tidy && go test ./... -count=1
	@$(SDKCONTRACT) audit -repo ../..

# SDK code generation. Each target regenerates one SDK from pkg/graphql/public
# and pkg/proto/events/public/v1; none touches api_gateway or the webapp.
SDK_BUF = go run github.com/bufbuild/buf/cmd/buf@v1.72.0

graphql-sdk: graphql-sdk-ts graphql-sdk-go graphql-sdk-py

SDK_GENERATED = pkg/graphql/public/catalog.json pkg/graphql/public/schema.public.graphql pkg/graphql/public/generated pkg/graphql/public/majors sdk_conformance/operations.json \
	npm_api/src/generated website_marketing/src/generated/networkExplorer.ts sdk_go/generated.go sdk_go/operation_calls_gen_test.go sdk_go/manifest_gen.go sdk_go/events_gen.go \
	sdk_python/src/livepeer_frameworks/_generated

# Regenerates every SDK and fails when the committed generated code differs.
verify-sdk-generated: graphql-sdk
	@git diff --exit-code -- $(SDK_GENERATED) || { echo "ERROR: SDK generated code is stale; run make graphql-sdk"; exit 1; }
	@test -z "$$(git status --porcelain --untracked-files=all -- $(SDK_GENERATED))" || { \
		echo "ERROR: SDK generation produced untracked files; run make graphql-sdk and commit them"; \
		git status --short --untracked-files=all -- $(SDK_GENERATED); \
		exit 1; \
	}

# The SDK version lives in npm_api/package.json, which changesets bump; this
# copies it into the Go and Python packages (pnpm version-packages runs it).
sdk-version-sync:
	@$(SDKCONTRACT) emit -lang go -repo ../..
	@$(SDKCONTRACT) emit -lang py -repo ../..

# Every gate an SDK release needs; scripts/publish-packages.sh runs it before
# any language publishes. test-sdkcontract includes sdk-audit. The -check
# targets run before verify-sdk-generated, which regenerates the public schema
# and default operations in place.
sdk-release-gates: test-sdkcontract verify-public-schema verify-ops verify-graphql-reference verify-experimental-fields \
	verify-api-compat verify-schema-compat verify-sdk-generated \
	test-sdk-ts test-sdk-go sdk-py-venv test-sdk-py typecheck-sdk-py

graphql-sdk-ts: sdk-manifest
	@$(SDKCONTRACT) emit -lang ts -repo ../..
	@rm -rf npm_api/src/generated/proto
	@$(SDK_BUF) generate pkg/proto --template npm_api/buf.gen.yaml --path pkg/proto/events/public/v1
	@cd npm_api && pnpm run codegen >/dev/null
	@# The export-list snapshot follows from the generated code; its git diff is the review.
	@cd npm_api && pnpm vitest run -u test/publicApi.test.ts >/dev/null

test-sdk-ts:
	@cd npm_api && pnpm run type-check && pnpm run lint && pnpm test

# Go SDK (sdk_go). sdk_go/tools/genclient runs genqlient and opens every
# generated union to members a newer server adds; it lives in a separate
# module so the generator's dependencies never enter the SDK's go.mod.
graphql-sdk-go: sdk-manifest
	@$(SDKCONTRACT) emit -lang go -repo ../..
	@cd sdk_go/tools && go run ./genclient ../genqlient.yaml

test-sdk-go:
	@cd sdk_go/tools && go test ./... -count=1
	@cd sdk_go && go mod tidy && go vet ./... && go test -race -count=1 ./...

# Python SDK (sdk_python)
# The dev venv at sdk_python/.venv holds the generators (ariadne-codegen,
# betterproto2-compiler) and the test tools. ariadne-codegen emits one client
# flavour per run and rejects subscriptions in a sync client, so the sync run
# reads a copy of the operations without subscriptions and the async run then
# writes the same models plus the subscription module into the same package.
# The async run reads a copy too, because pkg/graphql/public also holds the
# public schema, which is not an operation document. codegen/public_exports.py
# then writes the export list of livepeer_frameworks.graphql from the result.
SDK_PY_VENV = sdk_python/.venv
SDK_PY_GEN = sdk_python/src/livepeer_frameworks/_generated

sdk-py-venv: $(SDK_PY_VENV)/.installed

# The package version is read from the emitted manifest, so it exists first.
$(SDK_PY_GEN)/manifest.py:
	@$(SDKCONTRACT) emit -lang py -repo ../..

$(SDK_PY_VENV)/.installed: sdk_python/pyproject.toml $(SDK_PY_GEN)/manifest.py
	@python3 -m venv $(SDK_PY_VENV)
	@$(SDK_PY_VENV)/bin/pip install -q --upgrade pip
	@$(SDK_PY_VENV)/bin/pip install -q -e 'sdk_python[dev]'
	@touch $@

graphql-sdk-py: sdk-manifest sdk-py-venv
	@$(SDKCONTRACT) emit -lang py -repo ../..
	@rm -rf $(SDK_PY_GEN)/proto $(SDK_PY_GEN)/graphql sdk_python/build/sync-operations
	@PATH="$(CURDIR)/$(SDK_PY_VENV)/bin:$$PATH" $(SDK_BUF) generate pkg/proto --template sdk_python/buf.gen.yaml --path pkg/proto/events/public/v1
	@rm -rf sdk_python/build/async-operations
	@mkdir -p sdk_python/build/sync-operations/generated sdk_python/build/async-operations
	@cp -R pkg/graphql/public/fragments pkg/graphql/public/queries pkg/graphql/public/mutations sdk_python/build/sync-operations/
	@cp pkg/graphql/public/generated/fragments.graphql pkg/graphql/public/generated/queries.graphql \
		pkg/graphql/public/generated/mutations.graphql sdk_python/build/sync-operations/generated/
	@cp -R pkg/graphql/public/fragments pkg/graphql/public/queries pkg/graphql/public/mutations pkg/graphql/public/subscriptions \
		pkg/graphql/public/generated sdk_python/build/async-operations/
	@cd sdk_python && PYTHONPATH=codegen .venv/bin/ariadne-codegen client --config codegen/sync.toml >/dev/null
	@cd sdk_python && PYTHONPATH=codegen .venv/bin/ariadne-codegen client --config codegen/async.toml >/dev/null
	@cd sdk_python && .venv/bin/python codegen/public_exports.py
	@rm -rf sdk_python/build/sync-operations sdk_python/build/async-operations

test-sdk-py: sdk-py-venv
	@cd sdk_python && .venv/bin/pytest -q

typecheck-sdk-py: sdk-py-venv
	@cd sdk_python && .venv/bin/mypy && .venv/bin/mypy --strict examples

build:
	@echo "Building service binaries with version: $(VERSION)"
	@mkdir -p bin
	@failed=0; \
	for service in $(SERVICES); do \
		echo "Building $$service..."; \
		$(MAKE) build-bin-$$service || failed=1; \
	done; \
	echo "Building cli..."; \
	$(MAKE) build-bin-cli || failed=1; \
	if [ $$failed -eq 0 ]; then \
		echo "✓ Build passed"; \
	else \
		echo "✗ Build failed"; \
		exit 1; \
	fi

# release-plan: compute per-artefact source hashes + carry-forward decisions
# against a track-aware baseline release manifest. Output is JSON. The
# release workflow runs this before the build matrix to skip rebuilds of
# unchanged artefacts. Pass GITOPS=../gitops, TAG=v0.2.40, OUT=dist/release-plan.json
# to override defaults.
release-plan:
	@cd tools/release-plan && go run . \
		--monorepo $(CURDIR) \
		--gitops $(if $(GITOPS),$(abspath $(GITOPS)),$(CURDIR)/../gitops) \
		--tag $(if $(TAG),$(TAG),$(VERSION)) \
		$(if $(OUT),--out $(OUT))

# Unit tests for the release-plan tool (its own module; not in the service loop).
test-release-plan:
	$(call run-go-tests,release-plan,tools/release-plan)

.PHONY: test-go-livepeer-dispatch test-go-livepeer-pkg-impact
test-go-livepeer-dispatch:
	node --test scripts/ci/notify-go-livepeer-pkg-bump.test.mjs
	@$(MAKE) --no-print-directory test-go-livepeer-pkg-impact

test-go-livepeer-pkg-impact:
	@impact_output="$$(mktemp)"; \
	trap 'rm -f "$$impact_output"' EXIT; \
	GITHUB_OUTPUT="$$impact_output" scripts/ci/go-livepeer-pkg-impact.sh deadbeefdeadbeefdeadbeefdeadbeefdeadbeef HEAD >/dev/null; \
	grep -qx 'affected=true' "$$impact_output"; \
	grep -qx 'pkg/go.mod' "$$impact_output"; \
	grep -qx 'scripts/ci/go-livepeer-pkg-impact.sh' "$$impact_output"; \
	: >"$$impact_output"; \
	GITHUB_OUTPUT="$$impact_output" scripts/ci/go-livepeer-pkg-impact.sh HEAD HEAD >/dev/null; \
	grep -qx 'affected=false' "$$impact_output"; \
	if ! git diff --quiet HEAD^ HEAD -- scripts/ci/go-livepeer-pkg-impact.sh; then \
		: >"$$impact_output"; \
		GITHUB_OUTPUT="$$impact_output" scripts/ci/go-livepeer-pkg-impact.sh HEAD^ HEAD >/dev/null; \
		grep -qx 'affected=true' "$$impact_output"; \
		grep -qx 'scripts/ci/go-livepeer-pkg-impact.sh' "$$impact_output"; \
	fi

# verify-prepush runs every CI job (.github/workflows/ci.yml) except "Go test +
# coverage", which `make test` covers, on the commit HEAD. A CI job without a
# stage here is a job a push can fail that nothing local ran. Each stage runs in
# its own worktree of HEAD (scripts/verify-prepush.sh), so it refuses to run while
# tracked files differ from HEAD. A stage is <target>[+<setup>]: setup is the
# dependency install that CI job runs before its steps. Stages start longest
# first, VERIFY_PREPUSH_JOBS at a time: the Yugabyte stage takes longest (about
# 40 minutes), Migration release state about half an hour, and the other stages a few
# minutes each, so with three slots the run lasts about as long as the Yugabyte
# stage. Both Docker stages together peak at about 8.5 GB of containers, which
# fits a 16 GB Docker VM. VERIFY_PREPUSH_JOBS=1 runs the stages one at a time.
VERIFY_PREPUSH_JOBS := 3
VERIFY_PREPUSH_STAGES := verify-yugabyte-contracts+verify-yugabyte-contracts-deps verify-migration-release-state verify-go-build verify-go-lint \
	verify-sdks+verify-frontend-deps verify-generated-contracts+verify-frontend-deps verify-frontend-build+verify-frontend-deps \
	verify-frontend-lint+verify-frontend-deps verify-frontend-test+verify-frontend-deps verify-compose-profiles verify-feature-registry \
	verify-pricing-catalog verify-yugabyte-explain-audit verify-ansible-lint verify-marketing-browser+verify-frontend-deps
verify-prepush:
	@MAKE='$(MAKE)' $(CURDIR)/scripts/verify-prepush.sh $(VERIFY_PREPUSH_JOBS) $(VERIFY_PREPUSH_STAGES)

# The verify-prepush stages the change since the merge base with master can
# affect, by the path filters CI selects its jobs with, on the commit HEAD.
# VERIFY_AFFECTED_BASE=<ref> compares with another ref. verify-prepush runs all.
VERIFY_AFFECTED_BASE ?=
.PHONY: verify-affected
verify-affected:
	@stages=$$(python3 $(CURDIR)/scripts/affected-prepush-stages.py $(if $(VERIFY_AFFECTED_BASE),--base $(VERIFY_AFFECTED_BASE)) $(VERIFY_PREPUSH_STAGES)) || exit 1; \
	[ -n "$$stages" ] || exit 0; \
	MAKE='$(MAKE)' $(CURDIR)/scripts/verify-prepush.sh $(VERIFY_PREPUSH_JOBS) $$stages

# The frontend jobs start from the lockfile install CI's setup-node-pnpm action runs; a
# node_modules left from an older lockfile lints and builds against the wrong dependencies.
verify-frontend-deps:
	pnpm install --frozen-lockfile

# The CI "ansible-lint + yamllint" job, step for step.
verify-ansible-lint:
	$(MAKE) --no-print-directory ansible-lint
	$(MAKE) --no-print-directory ansible-yamllint

# The CI "Go lint" job, step for step.
verify-go-lint:
	$(MAKE) --no-print-directory test-lint-build-tags
	$(MAKE) --no-print-directory test-go-test-scripts
	$(MAKE) --no-print-directory verify-db-transactions
	$(MAKE) --no-print-directory verify-sql-row-comparisons
	$(MAKE) --no-print-directory fmt-check
	$(MAKE) --no-print-directory lint-go

# The CI "Go build" job, step for step.
verify-go-build:
	$(MAKE) --no-print-directory test-remote-dev-job
	$(MAKE) --no-print-directory proto-check
	$(MAKE) --no-print-directory proto-breaking
	$(MAKE) --no-print-directory sqlc-check
	$(MAKE) --no-print-directory build
	$(MAKE) --no-print-directory test-network-prober-install
	$(MAKE) --no-print-directory verify-edge-caddy-tls
	$(MAKE) --no-print-directory verify-ci-go-filter
	$(MAKE) --no-print-directory test-go-test-failures

# The CI "SDKs (TypeScript, Go, Python)" job, step for step.
verify-sdks:
	$(MAKE) --no-print-directory test-sdkcontract
	$(MAKE) --no-print-directory verify-public-schema
	$(MAKE) --no-print-directory verify-ops
	$(MAKE) --no-print-directory verify-experimental-fields
	$(MAKE) --no-print-directory verify-api-compat
	$(MAKE) --no-print-directory verify-schema-compat
	$(MAKE) --no-print-directory test-sdk-ts
	$(MAKE) --no-print-directory test-sdk-go
	$(MAKE) --no-print-directory sdk-py-venv test-sdk-py typecheck-sdk-py
	$(MAKE) --no-print-directory test-bridge GO_TEST_PACKAGES=./graph/ GO_TEST_FLAGS="-run TestPublicOperationsUnderComplexityLimit"
	$(MAKE) --no-print-directory test-foghorn GO_TEST_PACKAGES=./internal/triggers/ GO_TEST_FLAGS="-run TestSDKPlaybackTokensPassThePlaybackVerifier"

# The CI "Frontend build" job, step for step.
verify-frontend-build:
	pnpm build
	$(MAKE) --no-print-directory test-logbook-image-health VERSION=ci

# The CI "Marketing browser fixtures" job, step for step, without --with-deps:
# that flag installs Chromium's system libraries through apt as root. A Linux
# host without them fails here and names them. Install them once as root with
# Playwright's `install-deps chromium`.
verify-marketing-browser:
	pnpm --dir website_marketing exec playwright install chromium
	$(MAKE) --no-print-directory test-stack-playback-browser-context
	pnpm --filter 'frameworks-website^...' run build
	pnpm --filter frameworks-website test:browser

.PHONY: test-stack-playback-browser-context
test-stack-playback-browser-context:
	node scripts/stack/test_playback_browser_context.mjs
	node scripts/stack/test_web_addresses.mjs

# The CI "Yugabyte database contract" jobs (YUGABYTE_CI_JOBS) on one machine. Needs Docker.
# verify-schema-yugabyte already runs every service's contracts (verify-yugabyte-service-suites).
verify-yugabyte-contracts:
	$(MAKE) --no-print-directory verify-schema-yugabyte
	$(MAKE) --no-print-directory verify-yugabyte-ha

# The collections the yugabyte role contract runs, installed by the pinned ansible-core of the Ansible tool image
# (ansible-galaxy-install), whichever ansible-core the host has.
verify-yugabyte-contracts-deps:
	$(MAKE) --no-print-directory ansible-galaxy-install

# The CI "Frontend lint" job, step for step (.github/workflows/ci.yml). Rebase
# conflict resolutions and generated docs bypass the pre-commit Prettier hook.
verify-frontend-lint:
	pnpm lint
	scripts/check-graphql-sources.sh
	pnpm format:check
	pnpm --dir website_docs check:links
	$(MAKE) --no-print-directory check-frontend-types

# The CI Migration release state job runs one matrix job per target in MIGRATION_RELEASE_STATE_CI_JOBS. Together they
# run what verify-migration-release-state runs on one machine; TestMigrationReleaseStateCIMatrixRunsThePrepushStage
# checks that from the targets they reach. The migration contracts run as MIGRATION_CONTRACT_CI_SHARDS shards
# (verify-schema-migrations-core-shard-<i>-of-<n>), since one runner takes about an hour for all of them.
MIGRATION_CONTRACT_CI_SHARDS := verify-schema-migrations-core-shard-1-of-4 verify-schema-migrations-core-shard-2-of-4 verify-schema-migrations-core-shard-3-of-4 verify-schema-migrations-core-shard-4-of-4
MIGRATION_RELEASE_STATE_CI_JOBS := verify-migration-release-checks $(MIGRATION_CONTRACT_CI_SHARDS) verify-foghorn-valkey
migration-release-state-ci-matrix:
	@printf '%s\n' $(MIGRATION_RELEASE_STATE_CI_JOBS) | jq -Rnc '{target: [inputs]}'

verify-migration-release-checks:
	$(MAKE) --no-print-directory validate-migrations
	$(MAKE) --no-print-directory test-release-state
	$(MAKE) --no-print-directory test-release-preflight
	$(MAKE) --no-print-directory sqlc-check

# The CI "Migration release state" job (.github/workflows/ci.yml). Needs Docker for
# the PostgreSQL, ClickHouse, and Valkey contracts. The checks before the contracts
# run one at a time (sqlc-check regenerates code the contracts compile); the
# Valkey contracts and the migration contracts then share MIGRATION_CONTRACT_JOBS slots.
verify-migration-release-state:
	$(MAKE) --no-print-directory validate-migrations
	$(MAKE) --no-print-directory test-release-state
	$(MAKE) --no-print-directory test-release-preflight
	$(MAKE) --no-print-directory sqlc-check
	$(MAKE) --no-print-directory -k -j$(MIGRATION_CONTRACT_JOBS) verify-schema-migrations-core verify-foghorn-valkey

verify-generated-contracts:
	$(MAKE) --no-print-directory verify-vod-formats
	$(MAKE) --no-print-directory verify-playback-formats-docs
	$(MAKE) --no-print-directory verify-config-annotations
	$(MAKE) --no-print-directory verify-graphql-reference
	$(MAKE) --no-print-directory verify-release-channels
	$(MAKE) --no-print-directory verify-release-assets
	$(MAKE) --no-print-directory verify-release-ci-status
	$(MAKE) --no-print-directory test-alert-rules
	$(MAKE) --no-print-directory verify-graphql-events
	$(MAKE) --no-print-directory verify-swift-gql
	$(MAKE) --no-print-directory graphql-frontend
	$(MAKE) --no-print-directory verify-sdk-generated

.PHONY: vod-formats verify-vod-formats
vod-formats:
	cd pkg && go run ../scripts/vodformats/main.go

verify-vod-formats:
	cd pkg && go run ../scripts/vodformats/main.go -check

# The playback formats table of builders/playback.mdx, from the pkg/mist format registry export.
PLAYBACK_FORMATS_ARGS = -registry $(CURDIR)/pkg/mist/formats.json -doc $(CURDIR)/website_docs/src/content/docs/builders/playback.mdx
.PHONY: playback-formats-docs verify-playback-formats-docs
playback-formats-docs:
	cd scripts/playbackformats && go run . $(PLAYBACK_FORMATS_ARGS)

verify-playback-formats-docs:
	cd scripts/playbackformats && go run . $(PLAYBACK_FORMATS_ARGS) -check

# The component-test steps of the CI "Frontend test + coverage" job. $houdini is gitignored, so the components'
# transitive $houdini imports resolve only after gql:codegen.
COMPONENT_TEST_FLAGS ?=
test-frontend-components:
	pnpm --filter frameworks-frontend exec svelte-kit sync
	pnpm --filter frameworks-frontend gql:codegen
	pnpm --filter frameworks-frontend test:components $(COMPONENT_TEST_FLAGS)

.PHONY: build-sdk-ts test-streamcrafter-core test-streamcrafter-adapters test-player-core test-player-react
build-sdk-ts:
	pnpm --filter @livepeer-frameworks/api build

test-streamcrafter-core: build-sdk-ts
	pnpm --filter @livepeer-frameworks/streamcrafter-core test $(STUDIO_TEST_FLAGS)

test-streamcrafter-adapters: build-sdk-ts
	pnpm --filter @livepeer-frameworks/streamcrafter-react test
	pnpm --filter @livepeer-frameworks/streamcrafter-svelte test

test-player-core:
	pnpm --filter @livepeer-frameworks/player-core test $(PLAYER_TEST_FLAGS)

test-player-react:
	pnpm --filter @livepeer-frameworks/player-react test $(PLAYER_TEST_FLAGS)

# The CI "Frontend test + coverage" job, step for step: the workspace unit tests
# with coverage, then the component tests.
verify-frontend-test:
	pnpm --filter frameworks-frontend exec svelte-kit sync
	pnpm --filter frameworks-frontend gql:codegen
	pnpm test:coverage
	pnpm --filter frameworks-frontend test:components

# Verify (tidy, fmt, vet, test, build) all Go modules and build images when present
verify:
	@echo "Verifying all Go modules (fmt/vet/test/build + images)..."
	@failed=0; \
	for service_dir in $(GO_SERVICES); do \
		service_name=$$(basename $$service_dir); \
		echo "==> $$service_name"; \
		(cd $$service_dir && \
			go mod tidy && \
			go fmt ./... && \
			go vet $(GO_TAG_FLAGS) $$(go list $(GO_TAG_FLAGS) ./... | grep -v '/graph/generated') && \
			go test $(GO_TAG_FLAGS) ./... -race -count=1 && \
			go build $(GO_TAG_FLAGS) ./...) || failed=1; \
		if [ -f "$$service_dir/Dockerfile" ]; then \
			echo "Building Docker image for $$service_name..."; \
			docker build -t frameworks-$$service_name:test -f $$service_dir/Dockerfile . || failed=1; \
		fi; \
	done; \
	if [ $$failed -eq 0 ]; then \
		echo "✓ Verification passed"; \
	else \
		echo "✗ Verification failed"; \
		exit 1; \
	fi

build-images:
	@echo "Building Docker images for all services..."
	@for service in $(SERVICES); do \
		$(MAKE) build-image-$$service 2>/dev/null || echo "Skipping $$service (no Dockerfile)"; \
	done

build-image-chartroom:
	docker build -t frameworks-chartroom:$(VERSION) -f website_application/Dockerfile .

build-image-foredeck:
	docker build -t frameworks-foredeck:$(VERSION) -f website_marketing/Dockerfile .

build-image-commodore:
	docker build -t frameworks-commodore:$(VERSION) \
		$(call component_build_args,commodore,api_control) \
		-f api_control/Dockerfile .

build-image-quartermaster:
	docker build -t frameworks-quartermaster:$(VERSION) \
		$(call component_build_args,quartermaster,api_tenants) \
		-f api_tenants/Dockerfile .

build-image-purser:
	docker build -t frameworks-purser:$(VERSION) \
		$(call component_build_args,purser,api_billing) \
		-f api_billing/Dockerfile .

build-image-decklog:
	docker build -t frameworks-decklog:$(VERSION) \
		$(call component_build_args,decklog,api_firehose) \
		-f api_firehose/Dockerfile .

build-image-foghorn:
	docker build -t frameworks-foghorn:$(VERSION) \
		$(call component_build_args,foghorn,api_balancing) \
		-f api_balancing/Dockerfile .

build-image-periscope-ingest:
	docker build -t frameworks-periscope-ingest:$(VERSION) \
		$(call component_build_args,periscope-ingest,api_analytics_ingest) \
		-f api_analytics_ingest/Dockerfile .

build-image-periscope-query:
	docker build -t frameworks-periscope-query:$(VERSION) \
		$(call component_build_args,periscope-query,api_analytics_query) \
		--build-arg HEALTH_PORT=18004 \
		-f api_analytics_query/Dockerfile .

build-image-periscope-metering:
	docker build -t frameworks-periscope-metering:$(VERSION) \
		$(call component_build_args,periscope-metering,api_analytics_query) \
		--build-arg CMD_PACKAGE=./cmd/periscope-metering \
		--build-arg HEALTH_PORT=18021 \
		-f api_analytics_query/Dockerfile .

build-image-signalman:
	docker build -t frameworks-signalman:$(VERSION) \
		$(call component_build_args,signalman,api_realtime) \
		-f api_realtime/Dockerfile .

build-image-bridge:
	docker build -t frameworks-bridge:$(VERSION) \
		$(call component_build_args,bridge,api_gateway) \
		-f api_gateway/Dockerfile .

build-image-logbook:
	docker build -t frameworks-logbook:$(VERSION) \
		--build-arg BUILD_ENV=production \
		-f website_docs/Dockerfile .

test-logbook-image-health: build-image-logbook
	./scripts/test-logbook-image-health.sh frameworks-logbook:$(VERSION)

build-image-navigator:
	docker build -t frameworks-navigator:$(VERSION) \
		$(call component_build_args,navigator,api_dns) \
		-f api_dns/Dockerfile .

build-image-deckhand:
	docker build -t frameworks-deckhand:$(VERSION) \
		$(call component_build_args,deckhand,api_ticketing) \
		-f api_ticketing/Dockerfile .

build-image-steward:
	docker build -t frameworks-steward:$(VERSION) \
		$(call component_build_args,steward,api_forms) \
		-f api_forms/Dockerfile .

build-image-skipper:
	docker build -t frameworks-skipper:$(VERSION) \
		$(call component_build_args,skipper,api_consultant) \
		-f api_consultant/Dockerfile .

build-image-chandler:
	docker build -t frameworks-chandler:$(VERSION) \
		$(call component_build_args,chandler,api_assets) \
		-f api_assets/Dockerfile .

build-image-lookout:
	docker build -t frameworks-lookout:$(VERSION) \
		$(call component_build_args,lookout,api_incidents) \
		-f api_incidents/Dockerfile .

build-image-bosun:
	docker build -t frameworks-bosun:$(VERSION) \
		$(call component_build_args,bosun,api_webhooks) \
		-f api_webhooks/Dockerfile .

build-bin-commodore:
	cd api_control && go build $(GO_TAG_FLAGS) $(call component_ldflags,commodore,api_control) -o ../bin/commodore ./cmd/commodore

build-bin-quartermaster:
	cd api_tenants && go build $(GO_TAG_FLAGS) $(call component_ldflags,quartermaster,api_tenants) -o ../bin/quartermaster ./cmd/quartermaster

build-bin-purser:
	cd api_billing && go build $(GO_TAG_FLAGS) $(call component_ldflags,purser,api_billing) -o ../bin/purser ./cmd/purser

build-bin-decklog:
	cd api_firehose && go build $(GO_TAG_FLAGS) $(call component_ldflags,decklog,api_firehose) -o ../bin/decklog ./cmd/decklog

build-bin-foghorn:
	cd api_balancing && go build $(GO_TAG_FLAGS) $(call component_ldflags,foghorn,api_balancing) -o ../bin/foghorn ./cmd/foghorn

build-bin-helmsman:
	cd api_sidecar && go build $(GO_TAG_FLAGS) $(call component_ldflags,helmsman,api_sidecar) -o ../bin/helmsman ./cmd/helmsman

build-bin-periscope-ingest:
	cd api_analytics_ingest && go build $(GO_TAG_FLAGS) $(call component_ldflags,periscope-ingest,api_analytics_ingest) -o ../bin/periscope-ingest ./cmd/periscope

build-bin-periscope-query:
	cd api_analytics_query && go build $(GO_TAG_FLAGS) $(call component_ldflags,periscope-query,api_analytics_query) -o ../bin/periscope-query ./cmd/periscope

build-bin-periscope-metering:
	cd api_analytics_query && go build $(GO_TAG_FLAGS) $(call component_ldflags,periscope-metering,api_analytics_query) -o ../bin/periscope-metering ./cmd/periscope-metering

build-bin-signalman:
	cd api_realtime && go build $(GO_TAG_FLAGS) $(call component_ldflags,signalman,api_realtime) -o ../bin/signalman ./cmd/signalman

build-bin-bridge:
	cd api_gateway && go build $(GO_TAG_FLAGS) $(call component_ldflags,bridge,api_gateway) -o ../bin/bridge ./cmd/bridge

build-bin-navigator:
	cd api_dns && go build $(GO_TAG_FLAGS) $(call component_ldflags,navigator,api_dns) -o ../bin/navigator ./cmd/navigator

build-bin-privateer:
	cd api_mesh && go build $(GO_TAG_FLAGS) $(call component_ldflags,privateer,api_mesh) -o ../bin/privateer ./cmd/privateer

build-bin-deckhand:
	cd api_ticketing && go build $(GO_TAG_FLAGS) $(call component_ldflags,deckhand,api_ticketing) -o ../bin/deckhand ./cmd/deckhand

build-bin-steward:
	cd api_forms && go build $(GO_TAG_FLAGS) $(call component_ldflags,steward,api_forms) -o ../bin/steward ./cmd/steward

build-bin-skipper:
	cd api_consultant && go build $(GO_TAG_FLAGS) $(call component_ldflags,skipper,api_consultant) -o ../bin/skipper ./cmd/skipper

build-bin-chandler:
	cd api_assets && go build $(GO_TAG_FLAGS) $(call component_ldflags,chandler,api_assets) -o ../bin/chandler ./cmd/chandler

build-bin-lookout:
	cd api_incidents && go build $(GO_TAG_FLAGS) $(call component_ldflags,lookout,api_incidents) -o ../bin/lookout ./cmd/lookout

build-bin-bosun:
	cd api_webhooks && go build $(GO_TAG_FLAGS) $(call component_ldflags,bosun,api_webhooks) -o ../bin/bosun ./cmd/bosun

# The CLI embeds ansible/ and config/skipper (cli/internal/runtimeassets) so a
# released binary runs from any directory; the cli module cannot embed paths
# above cli/, so they are staged into the module first.
cli-embed-assets:
	@./scripts/cli-embed-assets.sh

build-bin-cli: cli-embed-assets
	cd cli && go build $(GO_TAG_FLAGS) $(call component_ldflags,cli,cli) -o ../bin/cli .

# This driver exists only in the stack test binary; it cannot ship in Purser.
.PHONY: build-stack-billing-runner build-stack-walletsign verify-stack-fixtures test-stack-lib test-stack-processing-scenarios test-stack-billing-provider
build-stack-walletsign:
	cd scripts/stack/walletsign && go build -buildvcs=false -o ../../../bin/stack-walletsign .

build-stack-billing-runner:
	cd api_billing && go test -tags stack_verify -c -o ../bin/stack-billing-runner ./internal/handlers

.PHONY: test-stack-bootstrap-results
test-stack-bootstrap-results:
	bash scripts/stack/test_bootstrap_results.sh

STACK_BILLING_PROVIDER_TESTS ?=
test-stack-billing-provider:
	python3 scripts/stack/test_billing_provider.py $(STACK_BILLING_PROVIDER_TESTS)

verify-stack-fixtures: test-stack-bootstrap-results
	python3 scripts/stack/test_hosted_alias_ingress.py
	$(MAKE) --no-print-directory test-stack-billing-provider
	python3 scripts/stack/test_s3_fault_proxy.py
	python3 scripts/stack/test_s3_prefix_empty.py
	python3 scripts/stack/test_stored_index_duration.py
	python3 scripts/stack/test_replica_pin.py
	python3 scripts/stack/test_node_audience.py
	python3 scripts/stack/test_edge_group_lifecycle.py
	python3 scripts/stack/test_deployment_evidence.py
	python3 scripts/stack/test_stage_mist_tree.py
	$(MAKE) --no-print-directory test-stack-media-cpus
	$(MAKE) --no-print-directory test-stack-processing-scenarios
	$(MAKE) --no-print-directory test-stack-media-qualification
	python3 scripts/stack/test_rotate_live_mkv.py
	python3 scripts/stack/test_native_source.py
	python3 scripts/stack/test_rtmp_pause_publisher.py
	python3 scripts/stack/test_pull_source_server.py
	python3 scripts/stack/test_update_viewer.py
	bash scripts/stack/test_node_lifecycle.sh
	bash scripts/stack/test_billing_helpers.sh
	bash scripts/stack/test_storage_pressure_fixture.sh
	$(MAKE) --no-print-directory test-stack-lib
	bash scripts/stack/test_managed_access_cleanup.sh
	bash scripts/stack/test_logcheck.sh
	bash scripts/stack/test_sweep.sh
	bash scripts/stack/test_slot_ownership.sh
	bash scripts/stack/test_scenario_knobs.sh
	bash scripts/stack/test_list.sh
	python3 scripts/stack/test_affected.py
	$(MAKE) --no-print-directory test-stack-run-settings
	bash scripts/stack/test_schedule.sh
	bash scripts/stack/test_extra_edge_cleanup.sh
	bash scripts/stack/test_staging_adapter.sh
	python3 scripts/stack/test_staging_guard.py
	bash scripts/stack/test_staging_faults.sh
	bash scripts/stack/test_edge_release_staging.sh
	$(MAKE) --no-print-directory test-staging-rollout
	bash scripts/stack/test_sdk_prereqs.sh
	bash scripts/stack/test_mcp_smoke.sh
	bash scripts/stack/test_test_tenant.sh
	$(MAKE) --no-print-directory test-stack-media-runtime

test-stack-lib:
	bash scripts/stack/test_lib.sh

# The self-tests that read settings of a run, under those of a staging run.
.PHONY: test-stack-run-settings
test-stack-run-settings:
	STACK_TARGET=staging STACK_DISRUPTIVE=0 STACK_HAS_MAILBOX=0 bash scripts/stack/test_list.sh
	STACK_TARGET=staging STACK_DISRUPTIVE=0 STACK_HAS_MAILBOX=0 bash scripts/stack/test_lib.sh

test-stack-processing-scenarios:
	python3 scripts/stack/test_processing_scenario_guards.py
	python3 scripts/stack/test_pinned_clip_fixture.py
	python3 scripts/stack/test_processing_oom_pressure.py

.PHONY: test-stack-media-qualification
test-stack-media-qualification:
	python3 scripts/stack/test_media_qualification_guards.py

.PHONY: test-stack-media-cpus
test-stack-media-cpus:
	python3 scripts/stack/test_media_cpu.py

.PHONY: test-stack-media-runtime
test-stack-media-runtime:
	bash scripts/stack/test_media_runtime.sh

.PHONY: verify-livepeer-orchestrator-memory
verify-livepeer-orchestrator-memory:
	python3 scripts/stack/probe_livepeer_memory.py

clean:
	rm -rf bin/
	cd pkg/proto && make clean

version:
	@echo "Version: $(VERSION)"
	@echo "Git Commit: $(GIT_COMMIT)"
	@echo "Build Date: $(BUILD_DATE)"

install-tools:
	cd pkg/proto && make install-tools
	cd api_gateway && make install-tools
	go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

test: cli-embed-assets
	@echo "Running unit tests for all Go modules..."
	@failed=0; \
	for service_dir in $(GO_SERVICES); do \
		service_name=$$(basename $$service_dir); \
		echo "==> $$service_name"; \
		(cd $$service_dir && go mod tidy) && \
			$(GO_TEST_ENV) $(CURDIR)/scripts/go-test-module.sh $$service_dir || failed=1; \
	done; \
	if [ $$failed -eq 0 ]; then \
		echo "✓ Unit tests passed"; \
	else \
		echo "✗ Unit tests failed"; \
		exit 1; \
	fi

# The agent check before landing: unit tests of every package the change since
# the merge base with master (plus uncommitted and untracked files) can affect,
# across all modules. TEST_AFFECTED_BASE=<ref> diffs against another ref.
# make test runs every package.
TEST_AFFECTED_BASE ?=
.PHONY: test-affected
test-affected: cli-embed-assets
	@$(GO_TEST_ENV) $(CURDIR)/scripts/test-affected.sh $(TEST_AFFECTED_BASE)

test-cli: cli-embed-assets
	$(call run-go-tests,cli,$(SERVICE_DIR_cli))

test-pkg:
	$(call run-go-tests,pkg,$(SERVICE_DIR_pkg))

# The internal CA and leaves the compose environments run on (scripts/internalpki).
.PHONY: test-internalpki
test-internalpki:
	$(call run-go-tests,internalpki,scripts/internalpki)

.PHONY: verify-mist-protocols
.PHONY: verify-mist-source-credential
.PHONY: verify-mist-viewer-credentials
.PHONY: verify-mist-current-source
verify-mist-current-source:
	@bash $(CURDIR)/scripts/verify-mist-current-source.sh

.PHONY: verify-mist-audience
verify-mist-audience:
	@$(MAKE) --no-print-directory test-helmsman GO_TAG_FLAGS=-tags=media_verify GO_TEST_PACKAGES=./internal/handlers GO_TEST_FLAGS='-run TestAudienceViewers_RealMist -v -timeout 180s'

verify-mist-viewer-credentials:
	@$(MAKE) --no-print-directory test-pkg GO_TAG_FLAGS=-tags=media_verify GO_TEST_PACKAGES=./mist GO_TEST_FLAGS='-run TestViewerCredentials_RealMist -v -timeout 150s'

# An accepted source pull is authorized by a per-attempt credential carried on
# the DTSC source URL. The origin only sees it if Mist forwards that query
# argument into the play command, so the image under test has to prove it.
verify-mist-source-credential:
	@$(MAKE) --no-print-directory test-pkg GO_TAG_FLAGS=-tags=media_verify GO_TEST_PACKAGES=./mist GO_TEST_FLAGS='-run TestSourcePullCredential_RealMist -v -timeout 180s'

verify-mist-protocols:
	@$(MAKE) --no-print-directory test-pkg GO_TAG_FLAGS=-tags=media_verify GO_TEST_PACKAGES=./mist GO_TEST_FLAGS='-run TestIngestProtocolReport_RealMist -v -timeout 120s'

# Real RTMP/SRT publishers against the image under test: Mist must append its own
# connector name as the 4th PUSH_REWRITE line (placement ingest admission input).
verify-mist-push-connector:
	@$(MAKE) --no-print-directory test-pkg GO_TAG_FLAGS=-tags=media_verify GO_TEST_PACKAGES=./mist GO_TEST_FLAGS='-run TestPushRewriteConnector_RealMist -v -timeout 180s'

.PHONY: build-mist-publisher-contract verify-mist-publisher-handoff
build-mist-publisher-contract:
	@test -n "$(MIST_CONTRACT_BASE_IMAGE)" -a -n "$(MIST_CONTRACT_IMAGE)" || { echo 'Set MIST_CONTRACT_BASE_IMAGE to the exact staged edge image and MIST_CONTRACT_IMAGE to an owned test tag'; exit 1; }
	@docker build --build-arg MIST_CONTRACT_BASE_IMAGE="$(MIST_CONTRACT_BASE_IMAGE)" -f pkg/mist/testdata/Dockerfile.publisher-contract -t "$(MIST_CONTRACT_IMAGE)" pkg/mist/testdata

verify-mist-publisher-handoff:
	@$(MAKE) --no-print-directory test-pkg GO_TAG_FLAGS=-tags=media_verify GO_TEST_PACKAGES=./mist GO_TEST_FLAGS='-run TestPublisherRuntimeIsolation_RealMist -v -count=1 -timeout 240s'

.PHONY: verify-mist-recording-rollover
verify-mist-recording-rollover:
	@$(MAKE) --no-print-directory test-pkg GO_TAG_FLAGS=-tags=media_verify GO_TEST_PACKAGES=./mist GO_TEST_FLAGS='-run TestRecordingSourceRolloverPrunedPlaylist_RealMist -v -timeout 180s'

verify-mist-finite-source:
	@$(MAKE) --no-print-directory test-pkg GO_TAG_FLAGS=-tags=media_verify GO_TEST_PACKAGES=./mist GO_TEST_FLAGS='-run TestFiniteLiveSource_RealMist -v -timeout 180s'

.PHONY: verify-mist-vod-idle
verify-mist-vod-idle:
	@$(MAKE) --no-print-directory test-pkg GO_TAG_FLAGS=-tags=media_verify GO_TEST_PACKAGES=./mist GO_TEST_FLAGS='-run TestVODFirstSegmentAcrossIdle_RealMist -v -timeout 180s'

.PHONY: verify-mist-finite-source verify-mist-hls-realtime verify-mist-processing-recording
verify-mist-processing-recording:
	@$(MAKE) --no-print-directory test-pkg GO_TAG_FLAGS=-tags=media_verify GO_TEST_PACKAGES=./mist GO_TEST_FLAGS='-run TestProcessingRecording_RealMist -v -timeout 240s'

.PHONY: verify-mist-rendition-geometry
verify-mist-rendition-geometry:
	@$(MAKE) --no-print-directory test-pkg GO_TAG_FLAGS=-tags=media_verify GO_TEST_PACKAGES=./mist GO_TEST_FLAGS='-run TestProcessingRenditionGeometry_RealMist -v -timeout 900s'

verify-mist-hls-realtime:
	@$(MAKE) --no-print-directory test-pkg GO_TAG_FLAGS=-tags=media_verify GO_TEST_PACKAGES=./mist GO_TEST_FLAGS='-run TestHLSChapterRealtime_RealMist -v -timeout 150s'

# The release-pinned Caddy serving the Caddyfile Helmsman renders: a TLS client
# without SNI (the Cloudflare origin monitor) gets the edge domain's certificate
# and reaches Helmsman's /health, a request MistServer cannot answer gets the
# maintenance page, and a publish after a pooled read reaches MistServer over a
# fresh connection. Needs Docker.
.PHONY: verify-edge-caddy-tls
verify-edge-caddy-tls:
	@$(MAKE) --no-print-directory test-helmsman GO_TAG_FLAGS=-tags=caddy_verify GO_TEST_PACKAGES=./internal/config GO_TEST_FLAGS='-run TestEdgeCaddyfile_.*_RealCaddy -v -timeout 300s'

# Two real cells on the dev compose stack (profiles edge and two-cell): publish into
# cell A, resolve viewers through cell B, assert media at B, then private-only
# refusal, capacity fallback, publisher reconnect and a control-plane outage. Needs
# Docker, a fresh dev volume (foghorn_b is created on first boot), frameworks-edge:dev
# staged by edge-dev-dist with a Mist that emits the PUSH_REWRITE connector line, and
# MEDIA_TOOLS_IMAGE set to an image with ffmpeg, python3 and pkill. Minutes, not a CI gate.
verify-two-cell-media:
	@bash $(CURDIR)/scripts/verify-two-cell-media.sh

# Media lifecycle with real media on the two-cell stack: live viewers on both
# cells, clip from live, DVR ledger + chapters, VOD upload -> processing ->
# playback, analytics rows + GraphQL summary. Runs on the stack
# verify-two-cell-media leaves behind; MEDIA_LIFECYCLE_BOOTSTRAP=1 runs that
# proof first. The Mist staged into frameworks-edge:dev must include the
# processing binaries (MistProcAV, MistProcThumbs); a build without them is refused.
verify-media-lifecycle:
	@bash $(CURDIR)/scripts/verify-media-lifecycle.sh

# Production-shaped stack (docker-compose.stack.yml over the two-cell stack): two
# Foghorn replicas per cell, offchain Livepeer per cell behind the production
# media_ingest proxy, webhook receiver, Mailpit. verify-stack brings a slot up,
# runs scripts/stack/scenarios, checks every container log for defect
# signatures and tears it down. STACK_SLOT=N runs independent slots side by side;
# MIST_SOURCE_DIR=<checkout> builds Mist from a local fork. It runs the scenarios
# the change since master can affect, or every default one when there is no
# change; STACK_SCENARIOS=default runs every default one, and manual | all |
# 01,04,... select others. STACK_KEEP=1 keeps the slot;
# STACK_WORKERS=N (1-4, default 3) runs the "concurrency: parallel" scenarios
# side by side before the exclusive ones run alone.
# Run it on a remote-dev slot (docs/development/remote-development.md); it is
# not a CI job.
# STACK_TARGET=staging runs the default scenarios staging allows against the
# deployed cluster instead, configured from the gitops manifest (cluster stack-target).
.PHONY: verify-stack verify-stack-rerun stack-up stack-down
# The self-tests check the scripts, not the run, so none of the run's settings
# reaches them.
verify-stack:
	@env $$(env | sed -n 's/^\(STACK_[A-Z0-9_]*\)=.*/-u \1/p') $(MAKE) --no-print-directory verify-stack-fixtures
	@bash $(CURDIR)/scripts/stack/verify.sh

# Reruns only the scenarios the slot's last run failed, on that kept slot
# (STACK_KEEP=1 or on-failure), then its log check and sweep.
verify-stack-rerun:
	@STACK_REUSE=1 STACK_SCENARIOS=failed bash $(CURDIR)/scripts/stack/verify.sh

stack-up:
	@bash $(CURDIR)/scripts/stack/up.sh

stack-down:
	@bash $(CURDIR)/scripts/stack/down.sh

.PHONY: test-staging-rollout
test-staging-rollout:
	bash scripts/staging-rollout.test.sh

# Roll a released tag onto staging and verify it: release check, apply, edges,
# doctor, STACK_TARGET=staging verify-stack, CI verdict.
# make staging-rollout TAG=v1.2.3-rc1 [ARGS="--dry-run | --resume | --from STAGE"]
.PHONY: staging-rollout
staging-rollout:
	@test -n "$(TAG)" || { echo "usage: make staging-rollout TAG=<tag> [ARGS=...]" >&2; exit 64; }
	@bash $(CURDIR)/scripts/staging-rollout.sh $(TAG) $(ARGS)

.PHONY: test-remote-dev-job test-stack-slot-ownership test-remote-dev-storage test-remote-dev-attach
test-remote-dev-attach:
	@bash $(CURDIR)/scripts/test-remote-dev-attach.sh

test-remote-dev-job: test-stack-slot-ownership test-remote-dev-storage test-remote-dev-attach
	@bash $(CURDIR)/scripts/test-remote-dev-job.sh
	@bash $(CURDIR)/scripts/test-remote-dev-tree.sh
	@bash $(CURDIR)/scripts/test-remote-dev-sync.sh
	@bash $(CURDIR)/scripts/test-ansible-galaxy-cached.sh

test-remote-dev-storage:
	@python3 $(CURDIR)/scripts/test-remote-dev-storage.py

test-stack-slot-ownership:
	@bash $(CURDIR)/scripts/stack/test_slot_ownership.sh

test-topology:
	@echo "Running infrastructure topology contract tests..."
	@(cd $(SERVICE_DIR_pkg) && go test $(GO_TAG_FLAGS) ./topology -race -count=1)

test-accesspolicy:
	@echo "Running access-policy contract tests..."
	@(cd $(SERVICE_DIR_pkg) && go test $(GO_TAG_FLAGS) ./accesspolicy -race -count=1)

test-dashboards:
	@echo "Running dashboard divergence checks..."
	@cd cli && go test $(GO_TAG_FLAGS) ./pkg/dashcheck -count=1

# vmalert-tool unit tests (pkg/grafana/rules/tests) against the alert rules,
# with the pinned vmutils release.
test-alert-rules:
	@./scripts/test-alert-rules.sh

test-commodore:
	$(call run-go-tests,commodore,$(SERVICE_DIR_commodore))

test-quartermaster:
	$(call run-go-tests,quartermaster,$(SERVICE_DIR_quartermaster))

test-purser:
	$(call run-go-tests,purser,$(SERVICE_DIR_purser))

test-crypto-evm:
	@command -v anvil >/dev/null 2>&1 || { echo "ERROR: test-crypto-evm requires Foundry anvil"; exit 1; }
	@echo "Running deterministic local-EVM x402 and sweep fault tests..."
	@cd api_billing && go test -tags 'nomsgpack crypto_evm' -run 'TestEmbeddedFacilitatorAgainstLocalEVMFaults|TestNativeSweepAgainstLocalEVMNonceAndFinality' -count=1 -timeout 120s ./internal/handlers/ ./internal/grpc/

test-decklog:
	$(call run-go-tests,decklog,$(SERVICE_DIR_decklog))

test-foghorn:
	$(call run-go-tests,foghorn,$(SERVICE_DIR_foghorn))

.PHONY: verify-dvr-policy verify-dvr-policy-postgres verify-dvr-policy-yugabyte
verify-dvr-policy:
	$(MAKE) --no-print-directory test-pkg GO_TEST_PACKAGES=./dvrpolicy
	$(MAKE) --no-print-directory test-foghorn GO_TEST_PACKAGES='./internal/control ./internal/mediaauthority ./internal/triggers ./internal/federation'
	$(MAKE) --no-print-directory test-commodore GO_TEST_PACKAGES=./internal/grpc
	$(MAKE) --no-print-directory test-bridge GO_TEST_PACKAGES=./internal/resolvers GO_TEST_FLAGS='-run TestStreamRetentionOverridesNormalizesRelayID'
	$(MAKE) --no-print-directory test-helmsman GO_TEST_PACKAGES=./internal/control GO_TEST_FLAGS='-run TestDVRSegmentTiming'
	$(MAKE) --no-print-directory test-helmsman GO_TEST_PACKAGES=./internal/handlers GO_TEST_FLAGS='-run TestChapterLedgerGapIsNotReportedAsLostSource'
	$(MAKE) --no-print-directory verify-dvr-policy-postgres
	$(MAKE) --no-print-directory verify-dvr-policy-yugabyte

verify-dvr-policy-postgres:
	@$(CONTRACT_GO_TEST) api_control postgres/dvr-policy -p 1 -tags schema_verify -run 'TestPublisherLease_RealPG|TestMediaAuthorityDVRChapterPolicyRefresh_RealPG|TestGeneratedQueryCatalogPrepares_RealPG' -v -count=1 -timeout 300s ./internal/grpc/ ./internal/database/commodoredb/

verify-dvr-policy-yugabyte:
	@$(YUGABYTE_FIXTURE) $(CONTRACT_GO_TEST) api_control yugabyte/dvr-policy -p 1 -tags schema_verify -run 'TestPublisherLease_RealYugabyte|TestMediaAuthorityDVRChapterPolicyRefresh_RealYugabyte|TestGeneratedQueryCatalogPrepares_RealYugabyte' -v -count=1 -timeout 300s ./internal/grpc/ ./internal/database/commodoredb/

.PHONY: verify-recording-policy-yugabyte
# The recording playback policy races on YugabyteDB, on their own engine.
verify-recording-policy-yugabyte:
	@$(YUGABYTE_FIXTURE) $(CONTRACT_GO_TEST) api_control yugabyte/recording-policy -p 1 -tags schema_verify -run '^TestRecordingPolicyConcurrentChanges_RealYugabyte$$' -v -count=1 -timeout 900s ./internal/grpc/

test-helmsman:
	$(call run-go-tests,helmsman,$(SERVICE_DIR_helmsman))

test-periscope-ingest:
	$(call run-go-tests,periscope-ingest,$(SERVICE_DIR_periscope-ingest))

test-periscope-query:
	$(call run-go-tests,periscope-query,$(SERVICE_DIR_periscope-query))

test-media-topology-real-clickhouse:
	@docker info >/dev/null 2>&1 || { echo "ERROR: test-media-topology-real-clickhouse requires a running Docker daemon"; exit 1; }
	@$(CONTRACT_GO_TEST) api_analytics_ingest clickhouse/media-topology-ingest -tags schema_verify -run 'TestSourceFactProjectionAndLedgerReplay_RealClickHouse' -count=1 -timeout 600s ./internal/handlers/
	@$(CONTRACT_GO_TEST) api_analytics_query clickhouse/media-topology-query -tags schema_verify -run 'TestClusterWorkloadSeparatesStorageFlowStockAndScope_RealClickHouse|TestFederationSummaryPreservesOperatorHistoryWithoutDualRollupDuplicates_RealClickHouse' -count=1 -timeout 600s ./internal/grpc/

test-signalman:
	$(call run-go-tests,signalman,$(SERVICE_DIR_signalman))

test-bridge:
	$(call run-go-tests,bridge,$(SERVICE_DIR_bridge))

test-navigator:
	$(call run-go-tests,navigator,$(SERVICE_DIR_navigator))

test-privateer:
	$(call run-go-tests,privateer,$(SERVICE_DIR_privateer))

test-deckhand:
	$(call run-go-tests,deckhand,$(SERVICE_DIR_deckhand))

test-steward:
	$(call run-go-tests,steward,$(SERVICE_DIR_steward))

test-skipper:
	$(call run-go-tests,skipper,$(SERVICE_DIR_skipper))

test-chandler:
	$(call run-go-tests,chandler,$(SERVICE_DIR_chandler))

test-lookout:
	$(call run-go-tests,lookout,$(SERVICE_DIR_lookout))

test-bosun:
	$(call run-go-tests,bosun,$(SERVICE_DIR_bosun))

# CI's Go test job: one race-enabled pass over every module writes the JUnit XML for Codecov Test Analytics and the
# combined coverage profile (coverage/coverage.out, generated code left out) together, so each test runs once.
GO_JUNIT_REPORT_VERSION := v2.1.0
test-junit: cli-embed-assets
	@echo "Running unit tests with race detection, JUnit output and coverage for all Go modules..."
	@mkdir -p $(CURDIR)/test-results
	@rm -f $(CURDIR)/test-results/go-junit.xml
	@rm -rf $(CURDIR)/coverage && mkdir -p $(CURDIR)/coverage
	@echo "mode: atomic" > $(CURDIR)/coverage/coverage.out
	go install github.com/jstemmer/go-junit-report/v2@$(GO_JUNIT_REPORT_VERSION)
	@failed=0; \
	failed_modules=""; \
	for service_dir in $(GO_SERVICES); do \
		service_name=$$(basename $$service_dir); \
		profile=$(CURDIR)/coverage/$$service_name.profile; \
		echo "==> $$service_name"; \
		(cd $$service_dir && \
			go test $(GO_TAG_FLAGS) ./... -race -count=1 -v -covermode=atomic -coverpkg=./... -coverprofile="$$profile") > $(CURDIR)/test-results/$$service_name.out 2>&1; \
		test_exit=$$?; \
		go-junit-report < $(CURDIR)/test-results/$$service_name.out >> $(CURDIR)/test-results/go-junit.xml 2>/dev/null; \
		if [ -s "$$profile" ]; then \
			tail -n +2 "$$profile" >> $(CURDIR)/coverage/coverage.out; \
			echo "   coverage: $$(cd $$service_dir && go tool cover -func="$$profile" | awk '/total:/ {print $$3}')"; \
		fi; \
		rm -f "$$profile"; \
		if [ $$test_exit -ne 0 ]; then \
			echo "  FAILED: $$service_name"; \
			$(CURDIR)/scripts/go-test-failures.sh $(CURDIR)/test-results/$$service_name.out; \
			failed=1; \
			failed_modules="$$failed_modules $$service_name"; \
		else \
			rm -f $(CURDIR)/test-results/$$service_name.out; \
		fi; \
	done; \
	grep -v -e '\.pb\.go:' -e 'graph/generated/' -e 'graph/model/models_gen\.go:' $(CURDIR)/coverage/coverage.out > $(CURDIR)/coverage/coverage.filtered.out; \
	mv $(CURDIR)/coverage/coverage.filtered.out $(CURDIR)/coverage/coverage.out; \
	echo "Combined coverage saved to $(CURDIR)/coverage/coverage.out"; \
	if [ $$failed -eq 0 ]; then \
		echo "✓ Unit tests passed"; \
	else \
		echo "✗ Unit tests failed:$$failed_modules"; \
		exit 1; \
	fi
	@echo "JUnit report saved to $(CURDIR)/test-results/go-junit.xml"

coverage:
	@echo "Generating combined coverage for all Go modules..."
	@rm -rf $(CURDIR)/coverage && mkdir -p $(CURDIR)/coverage
	@echo "mode: atomic" > $(CURDIR)/coverage/coverage.out
	@for service_dir in $(GO_SERVICES); do \
		service_name=$$(basename $$service_dir); \
		echo "==> $$service_name"; \
		( cd $$service_dir && \
			go mod tidy >/dev/null 2>&1 && \
			tmpfile=$$(mktemp); \
			if go test $(GO_TAG_FLAGS) ./... -coverpkg=./... -coverprofile="$$tmpfile" -covermode=atomic -count=1 >/dev/null 2>&1; then \
				if [ -s "$$tmpfile" ]; then \
					tail -n +2 "$$tmpfile" >> "$(CURDIR)/coverage/coverage.out"; \
					cov=$$(go tool cover -func="$$tmpfile" | awk '/total:/ {print $$3}'); \
					echo "   coverage: $$cov"; \
				else \
					echo "   no coverage data"; \
				fi; \
			else \
				echo "   tests failed, skipping"; \
			fi; \
		rm -f "$$tmpfile" ); \
	done;
	@if [ -f "$(CURDIR)/coverage/coverage.out" ]; then \
		grep -v '\.pb\.go:' "$(CURDIR)/coverage/coverage.out" | \
			grep -v '_grpc\.pb\.go:' | \
			grep -v 'graph/generated/' | \
			grep -v 'graph/model/models_gen\.go:' > "$(CURDIR)/coverage/coverage.filtered.out" && \
			mv "$(CURDIR)/coverage/coverage.filtered.out" "$(CURDIR)/coverage/coverage.out"; \
		echo "Filtered generated code from coverage report"; \
	fi
	@echo "Combined coverage saved to $(CURDIR)/coverage/coverage.out"

env:
	@echo "Generating .env and .env.frontend from config/env/*.env..."
	@cd scripts/env && go run . --output ../../.env
	@cd scripts/env && go run . --frontend-only --output ../../.env.frontend

frontend-env:
	@echo "Generating .env.frontend from config/env/base.env..."
	@cd scripts/env && go run . --frontend-only --output ../../.env.frontend

# Stages edge/dist for the dev compose edge image: Helmsman from source, pinned MistServer and
# Caddy release tarballs. EDGE_DEV_MIST_TAR=<install-tree tar.gz> stages a local Mist build.
# Build the image afterwards with `docker compose build edge`.
.PHONY: edge-dev-dist verify-compose-profiles
edge-dev-dist:
	@bash $(CURDIR)/scripts/edge-dev-dist.sh

# docker compose config for every COMPOSE_PROFILES preset the generated .env lists.
verify-compose-profiles:
	@bash $(CURDIR)/scripts/verify-compose-profiles.sh

# SOPS encryption for secrets.env (requires: brew install sops age)
encrypt:
	@sops -e -i config/env/secrets.env
	@echo "Encrypted config/env/secrets.env"

decrypt:
	@sops -d -i config/env/secrets.env
	@echo "Decrypted config/env/secrets.env"

tidy:
	@echo "Running go mod tidy for all Go modules..."
	@for service_dir in $(GO_SERVICES); do \
		service_name=$$(basename $$service_dir); \
		echo "==> $$service_name"; \
		(cd $$service_dir && go mod tidy); \
	done
	@echo "✓ All modules tidied"

update:
	@echo "Updating Go dependencies for all Go modules (go get $(GO_GET_ARGS))..."
	@failed=0; \
	for service_dir in $(GO_SERVICES); do \
		service_name=$$(basename $$service_dir); \
		echo "==> $$service_name"; \
		(cd $$service_dir && go get $(GO_GET_ARGS)) || failed=1; \
	done; \
	if [ $$failed -eq 0 ]; then \
		echo "✓ Go dependencies updated"; \
	else \
		echo "✗ Go dependency update failed"; \
		exit 1; \
	fi
	@$(MAKE) tidy
	@echo "Updating JS dependencies (pnpm up $(PNPM_UP_ARGS))..."
	pnpm up $(PNPM_UP_ARGS)
	@echo "✓ Update complete"

outdated:
	@echo "Checking outdated Go dependencies..."
	@for service_dir in $(GO_SERVICES); do \
		service_name=$$(basename $$service_dir); \
		stale=$$(cd $$service_dir && go list -m -u all 2>/dev/null | grep '\[' | wc -l | tr -d ' '); \
		if [ "$$stale" -gt 0 ]; then \
			echo "==> $$service_name ($$stale outdated)"; \
			cd $$service_dir && go list -m -u all 2>/dev/null | grep '\['; \
		fi; \
	done
	@echo ""
	@echo "Checking outdated JS dependencies..."
	@pnpm outdated -r 2>/dev/null || true

fmt:
	@echo "Running go fmt for all Go modules..."
	@for service_dir in $(GO_SERVICES); do \
		service_name=$$(basename $$service_dir); \
		echo "==> $$service_name"; \
		(cd $$service_dir && go fmt ./...); \
	done
	@echo "✓ All modules formatted"

.PHONY: fmt-check
fmt-check:
	@bash scripts/check-go-format.sh

# Matches CI lint jobs (Go formatting, lint-go and lint-frontend).
lint: test-lint-build-tags
	@failed=0; \
	$(MAKE) fmt-check || failed=1; \
	$(MAKE) lint-go || failed=1; \
	$(MAKE) verify-db-transactions || failed=1; \
	$(MAKE) verify-sql-row-comparisons || failed=1; \
	$(MAKE) lint-frontend || failed=1; \
	if [ $$failed -eq 1 ]; then exit 1; fi

.PHONY: test-lint-build-tags
test-lint-build-tags:
	@bash scripts/test-lint-build-tags.sh

# Tests of the scripts behind the Go build flags, make test, test-affected, verify-affected and the migration
# contracts, and the checks that verify-schema-migrations stays a subset of
# verify-prepush and that no migration contract reruns another contract's test.
.PHONY: test-go-test-scripts
test-go-test-scripts:
	@bash scripts/test-go-flags.sh
	@bash scripts/test-go-test-module.sh
	@python3 -B scripts/test-verify-prepush.py
	@bash scripts/test-affected-go-packages.sh
	@python3 scripts/test-affected-prepush-stages.py
	@bash scripts/test-check-make-target-covered.sh
	@python3 scripts/check-contract-test-overlap.py verify-schema-migrations-core
	@bash scripts/test-run-postgres-contract-fixture.sh

# Every explicit transaction replays through database.WithRetryablePostgresTx or documents why it cannot.
.PHONY: verify-db-transactions
verify-db-transactions:
	@$(CURDIR)/scripts/verify-db-transactions.sh

# No row-value ordering comparison in PostgreSQL/Yugabyte SQL: on a colocated
# Yugabyte database one that is an index scan's lower bound returns no rows.
.PHONY: verify-sql-row-comparisons
verify-sql-row-comparisons:
	@bash scripts/test-check-sql-row-comparisons.sh
	@python3 scripts/check-sql-row-comparisons.py

# Baseline mode: reports only violations newer than .golangci-baseline (matches CI go-lint).
lint-go:
	@echo "Running golangci-lint with baseline (CI mode)..."
	@BASELINE=$$(cat .golangci-baseline 2>/dev/null || echo ""); \
	if [ -z "$$BASELINE" ]; then \
		echo "Warning: No .golangci-baseline file found, running without baseline"; \
		BASELINE_ARG=""; \
	else \
		echo "Using baseline: $$BASELINE"; \
		BASELINE_ARG="--new-from-rev=$$BASELINE"; \
	fi; \
	failed=0; \
	for service_dir in $(GO_SERVICES); do \
		service_name=$$(basename $$service_dir); \
		echo "==> Linting $$service_name"; \
		(cd $$service_dir && GIT_WORK_TREE="$(CURDIR)" golangci-lint run $(GO_LINT_TAG_FLAGS) --timeout=5m $$BASELINE_ARG ./...) || failed=1; \
	done; \
	if [ $$failed -eq 1 ]; then exit 1; fi

# Matches CI frontend-lint.
lint-frontend:
	@echo "Running frontend lint checks (pnpm lint + pnpm format:check + type checks)..."
	pnpm lint
	pnpm run format:check
	pnpm --dir website_docs check:links
	$(MAKE) --no-print-directory check-frontend-types

# Type-checks the webapp (svelte-check) and the player and StreamCrafter
# packages. Workspace packages publish their types from dist, so the packages
# they import are built first, and the webapp's Houdini stores are generated
# before svelte-check reads them.
check-frontend-types:
	pnpm --filter "frameworks-frontend^..." --filter "@livepeer-frameworks/player-*^..." --filter "@livepeer-frameworks/streamcrafter-*^..." build
	pnpm --filter frameworks-frontend gql:codegen
	pnpm --filter frameworks-frontend check
	pnpm --dir npm_player type-check
	pnpm --dir npm_studio type-check

# No baseline: reports every violation, including pre-existing ones. For cleanup work.
lint-all:
	@echo "Running golangci-lint for all Go modules (all violations)..."
	@for service_dir in $(GO_SERVICES); do \
		service_name=$$(basename $$service_dir); \
		echo "==> $$service_name"; \
		(cd $$service_dir && golangci-lint run $(GO_LINT_TAG_FLAGS) --timeout=5m ./...); \
	done

lint-fix:
	@echo "Running golangci-lint with auto-fix for all Go modules..."
	@for service_dir in $(GO_SERVICES); do \
		service_name=$$(basename $$service_dir); \
		echo "==> $$service_name"; \
		(cd $$service_dir && golangci-lint run $(GO_LINT_TAG_FLAGS) --fix --timeout=5m ./...); \
	done

.PHONY: format-frontend-files
format-frontend-files:
	@test -n "$(FORMAT_FILES)" || { echo "Set FORMAT_FILES to the frontend files to format"; exit 1; }
	pnpm exec prettier --write $(FORMAT_FILES)

format:
	@$(MAKE) fmt
	pnpm format

lint-report:
	@GO_SERVICES='$(GO_SERVICES)' GO_BUILD_TAGS='$(GO_BUILD_TAGS)' REPORT_DIR='$(REPORTS_DIR)' ./scripts/lint-report.sh

lint-analyze:
	@./scripts/lint-analyze.sh

verify-release-state:
	@if [ -n "$(RELEASE_DIFF_BASE)" ]; then \
		scripts/check-migration-version.sh --diff-base "$(RELEASE_DIFF_BASE)"; \
	else \
		scripts/check-migration-version.sh --worktree; \
	fi

test-release-state:
	@scripts/check-migration-version.test.sh

test-release-preflight:
	@set -e; version=$$(awk '/^releases:/ { in_releases = 1; next } in_releases && /^[^[:space:]#]/ { exit } in_releases && /^[[:space:]]*-[[:space:]]+version:/ { version = $$3 } END { print version }' cli/internal/releases/catalog.yaml); \
		floor=$$(awk -v want="$$version" '/^[[:space:]]*-[[:space:]]+version:/ { current = $$3; next } current == want && $$1 == "min_cli_version:" { print $$2; exit }' cli/internal/releases/catalog.yaml); \
		rc=1; case "$$floor" in "$$version"-rc*) rc=$${floor##*-rc};; esac; \
		for target in "$$version" "$$version-rc$$rc" "$$version-rc$$((rc + 1))"; do \
			scripts/release-preflight.sh "$$target"; \
		done; \
		if [ "$$rc" -gt 1 ] && scripts/release-preflight.sh "$$version-rc$$((rc - 1))" >/dev/null 2>&1; then \
			echo "release preflight accepted $$version-rc$$((rc - 1)), below the CLI floor $$floor" >&2; \
			exit 1; \
		fi; \
		for target in v0.0.0 v0.0.0-rc1 "$$version-RC1" "$$version-rc.1" "$$version-rc01"; do \
			if scripts/release-preflight.sh "$$target" >/dev/null 2>&1; then \
				echo "release preflight accepted unsupported target $$target" >&2; \
				exit 1; \
			fi; \
		done

release-preflight:
	@scripts/release-preflight.sh "$(RELEASE_VERSION)"

release-tag: release-preflight
	@if git show-ref --verify --quiet "refs/tags/$(RELEASE_VERSION)"; then \
		echo "release-tag: tag $(RELEASE_VERSION) already exists" >&2; \
		exit 1; \
	fi
	@git tag -a "$(RELEASE_VERSION)" -m "$(RELEASE_VERSION)"
	@echo "Created local tag $(RELEASE_VERSION). Push it explicitly after review."

validate-migrations: verify-release-state
	@echo "Validating embedded SQL migrations..."
	@cd cli && go run . cluster migrate validate

# Real-engine schema + behavior verification harness (Docker). Runs the ENTIRE schema_verify-tagged
# suite: the baseline==baseline+migrations drift guards (Postgres + ClickHouse) AND the real-engine
# behavior tests that run production SQL against a live engine — the freeze-attempt state machine,
# creation-command CAS/lease, playback-index upgrade, artifact-events dedup, etc. These are the durable
# gate for concurrency/constraint properties sqlmock can't prove. Needs a running Docker daemon; gated
# behind the schema_verify build tag so a plain `make test` never needs Docker.
SCHEMA_VERIFY_FROM_TAG ?= $(shell git tag --merged HEAD --sort=-v:refname | awk '/^v[0-9]+\.[0-9]+\.[0-9]+$$/ { print; exit }')
SCHEMA_VERIFY_COMMON_TESTS := TestComposeUsesSchemaHarnessImages|TestSchemaContractEnginePin|TestSchemaVerifyFromTagIsRequiredInCI
SCHEMA_VERIFY_POSTGRES_TESTS := TestPurserViewsUseExplicitProjectionLists|TestPostgresServiceDatabaseInitialization|TestPostgresServiceDatabaseProbeQueries|TestPostgresIntrospectionCoversDeployRelevantObjects|TestPostgresServiceCapabilitiesExecute|TestPostgresBaselineEqualsReplay|TestPostgresTaggedBaselineUpgradeEqualsCurrent|TestPostgresDemoSeedAppliesToCurrentBaseline|TestArtifactPlaybackIndexUpgradeFromReleasedLower|TestCreationCommandCASMutualExclusion|TestPostgresServiceBaselinesApplyTwice|TestPostgresServiceDatabaseCompletesInterruptedBaseline|TestPostgresServiceDatabaseRefusesDivergentSchema|TestPostgresServiceDatabaseDropsReferenceOnFailedApply|TestBaselineRecordsCreatedRelease_RealPG
SCHEMA_VERIFY_CLICKHOUSE_TESTS := TestClickHouseServiceCapabilitiesExecute|TestClickHouseBaselineAppliesAsShippedBootstrapUsers|TestClickHouseDeliveryRollupContractSeedsAndRetainsDiscoveryThroughScheduledRefreshes|TestClickHouseBaselineEqualsReplay|TestNormalizeCHCreateIgnoresTheOrderOfSettings|TestClickHouseTaggedBaselineUpgradeEqualsCurrent|TestClickHouseDemoSeedAndMeteringQueries|TestArtifactEventsDedupedPreservesLegacyRows
MIGRATION_PRECHECK_REALPG_TESTS := TestMigrationPrecheckRefusesDuplicateFingerprints_RealPG
MIGRATION_PRECHECK_REALYB_TESTS := TestMigrationPrecheckRefusesDuplicateFingerprints_RealYugabyte
SCHEMA_VERIFY_POSTGRES_TESTS := $(SCHEMA_VERIFY_POSTGRES_TESTS)|$(MIGRATION_PRECHECK_REALPG_TESTS)
CLI_CMD_REALPG_TESTS := TestRegistryRetirementPreviewBeforeAndAfterOwnershipExpandRealPG|TestPostExpandReportAgainstQuartermasterRealPG|TestMediaAuthorityDoctorLegacySchemaTenantsRealPG|TestMediaAuthorityLiveStreamsSectionListsOnlyLiveStreamsRealPG|TestAccountRecoveryDoctorRealPG|TestOwnershipDiagnoseRealPG
YUGABYTE_SCHEMA_DATABASES := bosun commodore foghorn lookout navigator periscope purser quartermaster skipper
SCHEMA_VERIFY_YUGABYTE_STATIC_TESTS := $(SCHEMA_VERIFY_COMMON_TESTS)|TestYugabyteDatabaseSelection|TestYugabyteDropRetriesRestartRead
SCHEMA_VERIFY_YUGABYTE_COMPAT_TESTS := TestYugabyteTaggedMigrationPaths|TestYugabyteCurrentBaselinesAndCapabilities
SCHEMA_VERIFY_YUGABYTE_COMPLETION_TESTS := TestYugabyteServiceBaselineReapplyAndCompletion|TestBaselineRecordsCreatedRelease_RealYugabyte
SCHEMA_VERIFY_YUGABYTE_PREFLIGHT_TESTS := TestYugabyteRelayoutPreflightRehearsesDatabase
SCHEMA_VERIFY_YUGABYTE_DATABASE_TESTS := $(SCHEMA_VERIFY_YUGABYTE_COMPAT_TESTS)|$(SCHEMA_VERIFY_YUGABYTE_COMPLETION_TESTS)|$(SCHEMA_VERIFY_YUGABYTE_PREFLIGHT_TESTS)
SCHEMA_VERIFY_YUGABYTE_ENGINE_TESTS := TestYugabyteCompactionDropsDeletedRows|TestYugabyteColocatedDDLAbortsAreRetryable|TestYugabyteDistributedOptOutSplits|TestYugabyteRelayoutMovesDatabaseIntoDeclaredLayout|TestYugabyteRelayoutCutoverRunsTheWindowFromPrepare|TestYugabyteRelayoutRefusesASchemaChangedAfterPrepare|TestYugabyteRelayoutRollbackRestoresOriginalDatabase|TestYugabyteRelayoutLeaseExcludesSecondOwner|TestYugabyteRelayoutTakeoverEndsTheStaleOwnersRemoteWork|TestYugabyteRelayoutWorkerAdmissionFailsClosed|TestYugabyteRelayoutRestoresADefaultACL|TestYugabyteRelayoutVerifyRejectsAChangedShadow|TestYugabyteRelayoutRollbackResumesAfterAnInterruptedRollback
SCHEMA_VERIFY_YUGABYTE_ENGINE_TESTS := $(SCHEMA_VERIFY_YUGABYTE_ENGINE_TESTS)|$(MIGRATION_PRECHECK_REALYB_TESTS)
SCHEMA_VERIFY_YUGABYTE_TESTS := TestYugabyteDatabaseSelection|TestYugabyteDropRetriesRestartRead|$(SCHEMA_VERIFY_YUGABYTE_DATABASE_TESTS)|$(SCHEMA_VERIFY_YUGABYTE_ENGINE_TESTS)
SCHEMA_VERIFY_TESTS := $(SCHEMA_VERIFY_COMMON_TESTS)|$(SCHEMA_VERIFY_POSTGRES_TESTS)|$(SCHEMA_VERIFY_CLICKHOUSE_TESTS)|$(SCHEMA_VERIFY_YUGABYTE_TESTS)
YUGABYTE_RELAYOUT_REHEARSAL_TESTS := TestYugabyteRelayoutRehearsalThreeNodes
YUGABYTE_LAYOUT_BENCHMARK_TESTS := TestYugabyteColocatedWriteRateBenchmark
# `cluster backup create` / `cluster restore` round trips on real engines: dump, restore into a shadow, compare with
# the manifest, swap, roll back and finish (cli/pkg/provisioner/database_backup_realdb_test.go). They run from the
# verify-backup-restore-* targets, never from the SCHEMA_VERIFY_TESTS runs.
CLI_BACKUP_RESTORE_REALPG_TESTS := TestDatabaseBackupRestoreRoundTrip_RealPG
CLI_BACKUP_RESTORE_REALCH_TESTS := TestClickHouseBackupRestoreRoundTrip_RealClickHouse
CLI_BACKUP_RESTORE_REALYB_TESTS := TestDatabaseBackupRestoreRoundTrip_RealYugabyte
# Every schema_verify test in cli/pkg/provisioner, each named exactly once across the selectors that run it.
CLI_PROVISIONER_REAL_ENGINE_TESTS := $(SCHEMA_VERIFY_TESTS)|$(YUGABYTE_RELAYOUT_REHEARSAL_TESTS)|$(YUGABYTE_LAYOUT_BENCHMARK_TESTS)|$(CLI_BACKUP_RESTORE_REALPG_TESTS)|$(CLI_BACKUP_RESTORE_REALCH_TESTS)|$(CLI_BACKUP_RESTORE_REALYB_TESTS)
# CI sets CONTRACT_COVERAGE_DIR so these same test executions emit engine-specific profiles.
# Leaving it unset preserves the ordinary local targets without coverage artifacts.
CONTRACT_GO_TEST := $(CURDIR)/scripts/run-go-contract-test.sh
FOGHORN_CONTROL_REALPG_TESTS_BASE := TestSyncCompletePlacementRespectsDeletionWatermark_RealPG|TestClaimFreezeAttempt_RealPG|TestClaimFreezeAttempt_LedgerAtomicity_RealPG|TestFreezeConstraints_RealPG|TestChapterFinalizeNodeBinding_RealPG|TestThumbnailPublication_RealPG|TestPublishThumbnailAttemptTakesAssetLockBeforeAssignmentRow_RealPG|TestThumbnailCleanupNeverWaitsForLiveWork_RealPG|TestThumbnailRecoveryRedrivesOnlyCrashedPublishes_RealPG|TestInventoryReportsDoNotHideStalledRecoveryFlows_RealPG|TestDeleteThumbnailControlRowsFollowsAssignmentThenPointerOrder_RealPG|TestDVRChapterMutationLockIsNamespacedAndTransactionScoped_RealPG|TestThumbnailCompletion_RealPG|TestThumbnailClaimOutcome_RealPG|TestThumbnailCompletionHeadsOnlyStagedObjects_RealPG|TestThumbnailCompletionRetriesAStalledStagingHead_RealPG|TestThumbnailProducerIncludesChapterFinalizeNode_RealPG|TestThumbnailProjectionFence_RealPG|TestThumbnailProjectionRecoveryPoison_RealPG|TestThumbnailProjectionReassert_RealPG|TestThumbnailReassertClaim_LeaseAndLimit_RealPG|TestThumbnailServingClusterTriggersReprojection_RealPG|TestStreamCleanupSaga_TombstoneFences_RealPG|TestThumbnailRecoveryLease_RealPG|TestThumbnailPromoteVsDeleteLeak_RealPG|TestThumbnailPublishLease_RealPG|TestThumbnailPublishTokenFence_RealPG|TestThumbnailRecoveryRedrivesTokenizedPublishing_RealPG|TestThumbnailPublishingRequiresToken_RealPG|TestEnforceImmutableLocalBackend_RealPG|TestEnforceImmutableLocalBackend_ExactMatchNotNormalized_RealPG|TestEnforceImmutableLocalBackend_ConcurrentFirstBootRace_RealPG|TestEstablishOrEnforceLocalBackend_FirstBootAuthority_RealPG|TestIngestSessionIdentity_RealPG|TestIngestSessionCapacityAuthority_RealPG|TestIngestSessionCapacityRejectionRetiresPIDReuseIncumbent_RealPG|TestIngestSessionConcurrentCreate_RealPG|TestDVRCloseBeforeStartFence_RealPG|TestIngestSessionSchemaInvariants_RealPG|TestDVRRecheckGenerationScoped_RealPG|TestListUnstartedDVRIntents_RealPG|TestIngestSessionReuseAndStopClaim_RealPG|TestIngestSessionConcurrentDifferentSessions_RealPG|TestAdvisoryLockKeysAreValidPGText_RealPG|TestStopDVRForEndedSourceGenerationFence_RealPG|TestIngestSessionAlreadyEndedIdempotency_RealPG|TestIngestSessionConcurrentCrossNodeAdmission_RealPG|TestEndIngestSessionsForStreamEnd_ReapsLostCloseFencedByEventTime_RealPG|TestReregisterKeepsReportedLiveSession_RealPG|TestReregisterEndsUnreportedSession_RealPG|TestTakeoverSupersedesAbsentNodeSession_RealPG|TestTakeoverRefusedWhenPresenceUnknown_RealPG|TestSupersededNodeToldToStopOnReturn_RealPG|TestLostNodeSessionsEndAfterWindow_RealPG|TestLostNodePassYieldsToConcurrentRegistration_RealPG|TestLostNodeEvidenceOfLifeRestartsClock_RealPG|TestReturnAfterNodeLostDrainsExactGeneration_RealPG|TestListedPublisherOfEndedSessionIsStopped_RealPG|TestLateTriggersFromEndedGenerationAreNoOps_RealPG|TestNeverProjectedSessionReaperQueuesInactiveProjectionRealPG|TestIngestCloseTombstone_RealPG|TestIngestCloseTombstoneRetiresPIDReuseIncumbent_RealPG|TestSourceProjectionRepairAllocatorKeyScoped_RealPG|TestFenceOfflineBackstop_RealPG|TestProjectSourceIfCurrent_RealPG|TestOfflineEffectDoesNotLockAdmissionAcrossIO_RealPG|TestOfflineEffectSupersededByReconnect_RealPG|TestOfflineEffectExhaustsRetryBudget_RealPG|TestProjectSourceFailureAbortsPendingSession_RealPG|TestPushRewriteRetry_IdempotentResumedProjection_RealPG|TestResumedProjectionRepairsWhenRegistryHoldsNewerRevision_RealPG|TestResumedProjectionRepairAllowsPurgedTerminalEffect_RealPG|TestAdmissionEffectApplyAndSupersede_RealPG|TestAdmissionEffectPoisonSettlesLegOnly_RealPG|TestActivePushTargetsRearmAcrossNodeReconnect_RealPG|TestAdmissionAckCompletesWhileWorkerPaused_RealPG|TestAdmissionClaimAffinityRoutesToAuthority_RealPG|TestStopSessionsGenerationIsTenantNodeAndStreamScoped_RealPG
COMMODORE_INGEST_CLAIM_REALPG_TESTS := TestValidateStreamKey_SameClusterCannotStealLiveClaim_RealPG|TestValidateStreamKey_OwnerRefreshIsNotAReservation_RealPG|TestValidateStreamKey_LapsedClaimIsReservable_RealPG|TestSyncActiveIngestPlacement_ReleaseRequiresOwnership_RealPG|TestSyncActiveIngestPlacement_RenewalRequiresOwnership_RealPG|TestSyncActiveIngestPlacement_RenewalEstablishesUnheldClaim_RealPG|TestClearStreamActiveCluster_CannotClearPushClaim_RealPG|TestClearStreamActiveCluster_ReleasesManagedClaimAfterSoftDelete_RealPG|TestValidateStreamKey_OtherClusterClaimOwnerIsNotDisclosed_RealPG
DOMAIN_EVENT_OUTBOX_REALPG_TESTS := TestDomainEventOutbox_RealPG
ERASURE_REGISTRY_REALPG_TESTS := TestAppliedSchemasHaveErasureRules_RealPG|TestCountFindsOnlyTheRowsOfTheAccount_RealPG|TestEraseDeletesWhatIsFoundThroughAnotherTable_RealPG|TestEraseFindsTheAuthorityOfADeletedRecording_RealPG|TestEraseKeepsAClusterAnotherAccountUses_RealPG|TestEraseKeepsAnInvoiceLineAnotherAccountIsPaidFor_RealPG|TestEraseLeavesNothingAndTouchesNoOtherAccount_RealPG|TestEraseLeavesRowsThatAlsoBelongToAnotherAccount_RealPG|TestAppendOnlyRowsGoOnlyInsideTheirErasure_RealPG|TestEraseLeavesKeptDocumentsTheirRecipient_RealPG|TestEraseFollowsAChainOfTables_RealPG|TestEraseContinuesAtTheTableWhereItStopped_RealPG|TestEraseReadsManyKeysAtOnce_RealPG|TestChecksOfErasureTablesReadTheSameAfterARestore_RealPG
ERASURE_REGISTRY_REALCH_TESTS := TestAppliedAnalyticsSchemaHasErasureRules_RealClickHouse|TestEraseAnalyticsOfOneAccount_RealClickHouse|TestEraseWaitsForTheAnalyticsMutation_RealClickHouse|TestEraseBlanksAnalyticsThatNameAnotherAccount_RealClickHouse|TestEraseCopiesAnalyticsOnce_RealClickHouse
PKG_DATABASE_REALPG_TESTS := TestSessionLeader_RealPG|TestConnectionHoldsNameTheRoutineAndCaller_RealPG|TestPoolRetiresConnectionsAtTheirOwnLifetime_RealPG|TestPoolDiscardsConnectionsClosedByAnExpiredQuery_RealPG|TestVerifyPostgresCapabilitiesExecutesProbes_RealPG
PKG_DATABASE_REALYB_TESTS := TestSessionLeader_RealYugabyte
BOSUN_REALPG_TESTS := TestBosunMirroredDuplicatesCollapse_RealPG|TestBosunTenantIsolation_RealPG|TestBosunLeaseReclaimNoDoubleDelivery_RealPG|TestBosunBackoffAndAutoDisable_RealPG|TestBosunReplayKeepsID_RealPG|TestBosunPruning_RealPG|TestBosunEndpointLimitAndSecrets_RealPG|TestBosunOffsetsCommitAfterTransaction_RealPG|TestBosunDeliveryAgainstTLSReceiver_RealPG|TestBosunPolicyRefusalCountsTowardAutoDisable_RealPG|TestBosunInternalFailureSettles_RealPG|TestBosunPruneKeepsReplayedDelivery_RealPG|TestBosunClaimSkipsLockedEndpoint_RealPG|TestBosunWorkerClaimRunsOneRetryLayer_RealPG
BOSUN_REALYB_TESTS := TestBosunLeaseReclaimNoDoubleDelivery_RealYugabyte|TestBosunBackoffAndAutoDisable_RealYugabyte|TestBosunInternalFailureSettles_RealYugabyte|TestBosunReplayKeepsID_RealYugabyte|TestBosunPruning_RealYugabyte|TestBosunNotificationLeaseRenewal_RealYugabyte
LOOKOUT_DELIVERY_REALPG_TESTS := TestLookoutDeliveryOutboxTokenFencing_RealPG|TestLookoutDeliveryTerminalFailure_RealPG|TestLookoutDeliveryRetention_RealPG|TestLookoutOperatorActivityOutbox_RealPG|TestLookoutDeliveryClaimRunsOneRetryLayer_RealPG|TestLookoutDeliveryLeaseRenewal_RealPG|TestLookoutPreRenewalClaimsHonoured_RealPG
LOOKOUT_DELIVERY_REALYB_TESTS := TestLookoutDeliveryOutboxTokenFencing_RealYugabyte|TestLookoutDeliveryTerminalFailure_RealYugabyte|TestLookoutDeliveryRetention_RealYugabyte|TestLookoutOperatorActivityOutbox_RealYugabyte|TestLookoutDeliveryLeaseRenewal_RealYugabyte|TestLookoutPreRenewalClaimsHonoured_RealYugabyte
PERISCOPE_RUNTIME_TOTALS_REALCH_TESTS := TestDiagnoseStreamRuntimeTotals_RealClickHouse|TestListTenantIngestSessions_RealClickHouse|TestGetPlatformSignals_RealClickHouse|TestSharedAddressFacts_RealClickHouse|TestListAuthorizationDenials_RealClickHouse|TestListAccountActivity_RealClickHouse
PERISCOPE_DOMAIN_EVENTS_REALCH_TESTS := TestDomainEventProjection_RealClickHouse|TestAPIUsageRootFieldSignatures_RealClickHouse|TestArtifactReplayStaysOutOfTheStreamSeries_RealClickHouse|TestArtifactViewsStayOutOfStreamDailyAnalytics_RealClickHouse
COMMODORE_QUERY_CATALOG_REALPG_TESTS :=TestGeneratedQueryCatalogPrepares_RealPG|TestResolveMediaDownloadTarget_RealPG|TestDVRRegistrationSnapshotsReadyWebhookAuthority_RealPG|TestResolveVODByHashIdentifiesChapterParent_RealPG|TestChapterPlaybackAuthorityDataMigration_RealPG|TestChapterPlaybackAuthorityBackfillDoesNotOverwriteConcurrentPolicyCascade_RealPG|TestUpsertChapterPlaybackIDRejectsCrossTenantCollision_RealPG|TestArtifactCreationCommandAckLease_RealPG|TestManualQueryAdapters_RealPG|TestStorageArtifactStatusFollowsInProgressLifecycleOverSync_RealPG|TestAccountSessionRepository_RealPG|TestAccountRecoveryWalletRepository_RealPG|TestFieldEncryptionSuppressesEveryMediaAuthorityTrigger_RealPG|TestPushTargetOwnershipQueriesEnforceOwnerOrTenantManager_RealPG|TestAdminAPITokenListing_RealPG|TestArtifactOriginBackfillMigration_RealPG|TestServiceEventOutboxPrunesDelivered_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS_BASE)|TestDelayedSyncCannotMovePlacementClockBackward_RealPG|TestCapacityPendingRestreamRearmUsesBoundedStableRunCycle_RealPG|TestOfflineAckWaitHasIndependentBackoffAndDeadLetters_RealPG|TestAdmissionMistIDBindRequiresCurrentActivationAttempt_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestRetiredClaimPersistsGenerationFencedDrain_RealPG|TestPublisherDrainSurvivesReconnectAndLateAcknowledgement_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestConcurrentChapterPlaybackAllocationsAllSucceed_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestPullIngestSessions_RealPG|TestPullAndPushShareTenantStreamCap_RealPG|TestPullBufferPIDReuse_RealPG|TestStreamIngestStates_RealPG|TestIngestSessionPersistsPublisherAddress_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestDVRRecordingSource_RealPG|TestDVRStartTimeAnchorsChapters_RealPG|TestDVRStopReportBoundsRecordingEnd_RealPG|TestRestoreLookupReportsRecordingState_RealPG|TestDVRChapterGridAnchorsAtFirstMedia_RealPG|TestRecordingReadyRequiresChapters_RealPG|TestTerminalChapterBackfill_RealPG|TestTerminalChaptersEndAtRecordedMedia_RealPG|TestDVRParentStorageSettles_RealPG|TestMarkDVRSegmentsUploadedMarksEachNamedSegmentWithItsSize_RealPG|TestChapterIDStableAcrossStop_RealPG|TestChapterFinalizeSetsRecordingTracks_RealPG|TestChapterFinalizedAgainSupersedesInFlightFreeze_RealPG|TestProcessConfigCacheUpdatePersistsForOwningJobOnly_RealPG|TestDVRSegmentDropChangesOnlyLiveRows_RealPG|TestDeletedRecordingSegmentRetryKeepsItTerminal_RealPG|TestPreviousChapterVersionIsNoOriginOrIndexSource_RealPG|TestFinalizedChapterAwaitsItsMediaBeforeAnIndexSync_RealPG|TestSupersededChapterCopiesNameOnlyAPreviousVersion_RealPG
FOGHORN_DOMAIN_EVENTS_REALPG_TESTS := TestStreamLifecycleDomainEvents_RealPG|TestArtifactTransitionDomainEvents_RealPG|TestRecordingLifecycleDomainEvents_RealPG|TestRecordingChapterFailedDomainEvent_RealPG|TestFoghornDomainEventRelay_RealPG|TestArtifactDeletedRecordedOncePerDeletion_RealPG|TestArtifactAggregateVersions_RealPG|TestArtifactAggregateVersionReplicaRace_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|$(FOGHORN_DOMAIN_EVENTS_REALPG_TESTS)
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestClaimIngestPlacement_EndedOwnerIsReleasedAndReclaimed_RealPG|TestClaimIngestPlacement_LiveOwnerStaysDuplicate_RealPG|TestClaimIngestPlacement_UnprovenOwnerStaysDuplicate_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestClaimIngestPlacement_LapsedPendingOwnerIsSupersededAndReclaimed_RealPG|TestClaimIngestPlacement_PendingOwnerInsideWindowStaysDuplicate_RealPG|TestMintIngestSession_LapsedPendingIncumbent_RealPG|TestActiveIngestSessionClaimsSkipLapsedPending_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestEndIngestSessionsForStreamEnd_KeepsReconnectAdmittedBeforeLingeringEnd_RealPG|TestEndIngestSessionsForStreamEnd_KeepsGenerationWithoutPlayableEventTime_RealPG|TestReturningNodeRegistersWhileItsLostSessionsEnd_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestAdoptResumedDVR_RealPG|TestDetachEndedWriterFromLiveSession_RealPG|TestDVRFinalizedDurationIsTheRecordedSpan_RealPG|TestDVRStoppedDeletedRetiresReportingNodePlacement_RealPG|TestDVRStoppedWithoutWriterSettlesRecording_RealPG|TestDVRStopReportFromUnacknowledgedHandoffWriterSettles_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestProjectSourceIfCurrentEndsConfirmationWhoseCommitAckWasLost_RealPG
FOGHORN_CHAPTER_RETENTION_REALPG_TESTS := TestLastChapterCarriesItsRecordingsRetentionWhateverTheStopOrder_RealPG|TestChapterOfARecordingKeptForeverHasNoRetention_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|$(FOGHORN_CHAPTER_RETENTION_REALPG_TESTS)
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestThumbnailRecoveryDiscardsFailedAttemptsKeepingHeldKeys_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestThumbnailJobLeavesPublishedAssetUntouched_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestStoreArrivedDVRSegments_RealPG|TestArrivedDVRSegmentsGetAChapter_RealPG|TestDVRChaptersAwaitingSplice_RealPG|TestPeriodicChapterRebuildListsWhatTheRequeueTakes_RealPG|TestSegmentRepairPlan_RealPG|TestSegmentRepairSettleNamesItsRestore_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestFailedRecordingCompletesWhenItsSegmentsUpload_RealPG|TestRepairFailedDVRIsOneGuardedTransition_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestPartialRecordingCompletesWhenItsLostSegmentIsStored_RealPG|TestRepairPartialDVRIsOneGuardedTransition_RealPG|TestRepairFailedDVRToCompletedEmitsRepairedOnce_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestSettledRecordingWithStoredMediaIsRepairedWithoutAnUploadReport_RealPG|TestFailedRecordingWhoseSegmentsWereReclaimedIsRepaired_RealPG|TestRecordingWhoseSegmentsWereReclaimedBeforeStopIsStored_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestRecordingLeftFinalizingIsFinalizedOnceStale_RealPG|TestLedgerErrorLeavesRecordingFinalizingForRetry_RealPG|TestSourceMissingChapterFinalizesOnceItsSegmentsAreStored_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestFailedRefinalizeOfPlayableChapterIsNotReportedLost_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestMultipartFreezeState_RealPG|TestMediaIndexReplacement_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestAbandonIngestAdmission_EndsSessionConfirmedAfterHelmsmanGaveUp_RealPG|TestAbandonIngestAdmission_RefusesLaterMintOfTheExecution_RealPG|TestAbandonIngestAdmission_EndsPendingAdmissionBeforeConfirmation_RealPG|TestRepairResumedSourceProjectionReplaysSerializationFailure_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestThumbnailGCSelectionBoundsHistoryBeforePointerLookups_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestDtshTriggerEligibility_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestThumbnailReprojectionSkipsDisplacedAttempt_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestNodeInventoryBatchKeepsTransitionsAndAtomicity_RealPG|TestPresenceRefreshHonorsDeletionWatermark_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestRecordingSourcePullCredential_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestTakeoverQueuesConfirmedIncumbentStreamEnd_RealPG|TestPlatformEndedStreamEndOutlivesActiveSuccessor_RealPG|TestPublisherAdmissionTakeoverQueuesIncumbentStreamEnd_RealPG|TestPublisherSettleQueuesAbandonedConfirmedStreamEnd_RealPG
FOGHORN_CONTROL_REALYB_TESTS := TestPublisherRecoveryQueueAgeUsesEligibility_RealYugabyte|TestPublisherAdmissionOperations_RealYugabyte|TestPublisherRecoveryDispatch_RealYugabyte|TestThumbnailGCSelectionBoundsHistoryBeforePointerLookups_RealYugabyte
FOGHORN_CONTROL_REALYB_TESTS := $(FOGHORN_CONTROL_REALYB_TESTS)|TestPublisherClaimDrain_RealYugabyte
# Node report floods (inventory, DVR segment drops) against production pool sizes; they run for minutes and measure
# foreground latency, so they have their own serial invocation and timeout.
FOGHORN_INVENTORY_REALYB_TESTS := TestArtifactReportsLeaveForegroundPoolHeadroom_RealYugabyte|TestArtifactReportsAtFleetScaleStayBounded_RealYugabyte|TestReportParentLockFencesNodeCopyDeletion_RealYugabyte|TestArtifactReportsSurviveAFailoverUnderLatency_RealYugabyte|TestDVRSegmentDropFloodLeavesPublishersHeadroom_RealYugabyte
FOGHORN_INVENTORY_REALYB_TESTS := $(FOGHORN_INVENTORY_REALYB_TESTS)|TestReturningNodeRestoresItsCopiesFromARemoteLeader_RealYugabyte|TestStaleCopiesDoNotStopPresenceRefreshFromARemoteLeader_RealYugabyte|TestManyNodesReturnTogetherFromARemoteLeader_RealYugabyte
FOGHORN_INVENTORY_REALYB_TESTS := $(FOGHORN_INVENTORY_REALYB_TESTS)|TestInventoryWriteSurvivesALostCommit_RealYugabyte
FOGHORN_INVENTORY_REALYB_TESTS := $(FOGHORN_INVENTORY_REALYB_TESTS)|TestPublisherBurstAgainstForegroundPool_RealYugabyte
FOGHORN_INVENTORY_REALYB_TESTS := $(FOGHORN_INVENTORY_REALYB_TESTS)|TestThumbnailLoadLeavesAdmissionHeadroom_RealYugabyte
FOGHORN_INVENTORY_REALYB_TESTS := $(FOGHORN_INVENTORY_REALYB_TESTS)|TestRowLockWaitIsBoundedByStatementTimeout_RealYugabyte
FOGHORN_INVENTORY_REALYB_TESTS := $(FOGHORN_INVENTORY_REALYB_TESTS)|TestDVRSegmentReconnectBurstFromARemoteLeader_RealYugabyte
# Batched presence refresh at fleet scale: about 7 minutes together, so they run in their own invocation and budget
# instead of pushing the node-inventory floods past theirs.
FOGHORN_PRESENCE_REALYB_TESTS := TestHundredsOfNodesStayLiveFromARemoteLeader_RealYugabyte|TestPresenceBatchNeverWaitsForOneNode_RealYugabyte
FOGHORN_CONTROL_REALYB_TESTS := $(FOGHORN_CONTROL_REALYB_TESTS)|TestPullIngestSessions_RealYugabyte|TestPullAndPushShareTenantStreamCap_RealYugabyte
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestR9EmptyTenantCannotMutateOrLockJob_RealPG|TestR9FortyMinuteMemoryWaitStaysQueued_RealPG|TestR9SoftEstimateMayShrinkWithoutLosingOOMFloor_RealPG

FOGHORN_JOBS_REALPG_TESTS := TestStaleFreezeCleanup_RealPG|TestPurgeOwnershipFilter_RealPG|TestFederatedPointerPurgeDefersActiveRestoreUntilCleanupSettlement_RealPG|TestFederatedPointerRecoveryDoesNotSerializeBehindSlowDestination_RealPG|TestDailyFederatedPointerPurgeDoesNotSerializeBehindSlowDestination_RealPG|TestStreamCleanupDrainer_ConvergesFromDurableRow_RealPG|TestStreamCleanupDrainer_DrainsPastFullBatch_RealPG|TestStreamCleanupDrainer_LocallyBackedAliasSweepsLocally_RealPG|TestThumbnailLifecycleIntegration_RealPG|TestStreamCleanupDrainer_RepointGuardFailsClosed_RealPG|TestStreamCleanupDrainer_DelayedResweep_RealPG|TestStreamCleanupDrainer_FinalizeAtomicOnControlCleanupFailure_RealPG|TestPeriodicCleanupKeepsWhatAnErasureWaitsFor_RealPG|TestReturningNodeDeletesErasedCopies_RealPG
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestProcessingProgressWatchdogFailsHeartbeatingStall_RealPG|TestReconcileNodeJobInventoryRedispatchesUnreportedWork_RealPG|TestReconcileNodeJobInventoryRequeuesRunningJob_RealPG|TestRequeueSilentNodeJobsRequeuesWorkLostBeforeRegistration_RealPG|TestIngestSessionReaperJobKeepsAbsentNodeSession_RealPG|TestIngestSessionReaperJobEndsLostNodeSession_RealPG|TestIngestSessionReaperJobLostNodeNeedsLease_RealPG
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestFailedChapterAttemptWaitsRetryBackoff_RealPG|TestCapacityRefusedChapterFinalizeSpendsNoAttempt_RealPG
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestChapterReclaimLeavesSegmentHealedDuringPhaseB_RealPG
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestChapterReclaimListsOldestMediaFirst_RealPG|TestCatalogProjectionRetriesRegistrationLagPromptly_RealPG|TestCatalogProjectionOfADeletionDoesNotWaitForEarlierFailures_RealPG|TestTriggeredProjectionRetriesWhenPeerReplicaHoldsLock_RealPG
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestChapterReclaimListsOnlyTheChapterArtifactsSegments_RealPG|TestChapterFinalizedWithoutLedgerMediaRecordsGaps_RealPG|TestChapterFinalizedAgainOnceALeftOutSegmentIsStored_RealPG|TestChapterWithStaleReclaimFenceFinalizedAgain_RealPG|TestChapterRebuildNeverLosesPublishedMedia_RealPG|TestSegmentRepairSettleKeepsWhatTheMediaLacks_RealPG|TestSegmentRepairSettleKeepsACoveredRowThatArrivesLater_RealPG|TestPlainRestoreLeavesNoSegmentHeld_RealPG|TestPlainRestoreSettleRecordsWhatItsMediaHolds_RealPG|TestPlainRestoreSettleRecordsTheFilesSpan_RealPG
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestDeletedDVRDeferredOnEdgeIsRedriven_RealPG|TestRegisteredNodeIsSentTheDeletesItOwes_RealPG
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestReconnectingNodeIsSentRelayDeletesSinceItsCursor_RealPG|TestFanOutPassAdvancesCaughtUpNodeCursors_RealPG|TestRegisteringNodeIsNotSentOtherTenantsDeletes_RealPG
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestDVRStopObligationWithoutNodeAckSettlesFromLedger_RealPG|TestDVRStopDrainReachesEveryObligationPastOldOnes_RealPG|TestDVRStopResendBacksOffForTerminalRecording_RealPG
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestStagingCleanupConcurrentReplicas_RealPG
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestReclaimedLedgerRowsDescribeDeletedCopies_RealPG|TestReclaimedSegmentRepairRebuildsTheChapterFromStorage_RealPG|TestReclaimedSegmentRepairKeepsAHeldDeletedSegment_RealPG|TestReclaimedSegmentRepairFinishesALongRecording_RealPG|TestUnprovenancedChapterFinalizedAgainOnlyWithItsWholeSource_RealPG
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestOldestUnsavedArtifactAge_RealPG|TestMediaIndexRebuild_RealPG|TestStoredIndexRepair_RealPG
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestRetentionPurgesOnlyUnreferencedHistory_RealPG|TestListAgedFailedArtifactsPagesByAge_RealPG|TestRetentionKeepsPermanentMedia_RealPG|TestListExpiredArtifactsPagesByHorizon_RealPG|TestExpiryFollowsTheCustomersChoice_RealPG|TestExpiredRecordingIsDeletedFromItsNodes_RealPG|TestPurgeKeepsMediaExpiredAgainstTheChoice_RealPG|TestFailedMediaFollowsTheCustomersChoice_RealPG|TestDeletedChaptersFollowTheirRecording_RealPG|TestDeletionRecordsItsCause_RealPG|TestNodeReportKeepsTheDeletionTime_RealPG|TestRetentionAuditFindsDifferences_RealPG|TestThumbnailBackfillQueuesPublishedAssetsWithoutThumbnails_RealPG
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestPurgeAdoptsCellStoreForUnattributedLocalArtifacts_RealPG|TestPurgePagesPastRowsItCannotPurge_RealPG|TestPurgeAdoptsUnstoredArtifactsOfServedClusters_RealPG
FOGHORN_JOBS_REALYB_TESTS := TestStagingCleanupConcurrentReplicas_RealYugabyte
FOGHORN_FEDERATION_REALPG_TESTS := TestMembershipTombstoneCleanup_PostgresProofToRedisPurge_RealPG|TestRetireArtifactPointerOnOriginDeletion_RealPG|TestReplacedArtifactVersionDropsThePreviousVersionOnThisCellsNodes_RealPG|TestPrepareArtifactRedirectNamesTheStoredVersion_RealPG|TestReplacedVersionRedirectOverTheFederationListener_RealPG
FOGHORN_MEDIA_AUTHORITY_REALPG_TESTS := TestLiveAuthorityPublishingRevocationRemovesCredential_RealPG|TestArtifactTombstoneRetiresAPointerThatMissedTheRetire_RealPG|TestRestoredArtifactSupersedesItsDeletion_RealPG|TestMediaAuthorityApplyRejectionsCommitAudit_RealPG|TestMediaAuthorityReadPairMatchesSeparateReads_RealPG|TestMediaAuthorityCollectionAndFetch_RealPG|TestMediaAuthorityRestoreFence_RealPG|TestMediaAuthorityTenantRevivalWithholdsObjects_RealPG|TestMediaAuthorityRecovery_RealPG|TestPairCache_TombstoneOnOtherReplicaVisibleWithin1s_RealPG|TestMediaAuthorityTenantKeepsReplacedPlacementForLaggingObjects_RealPG|TestErasedTenantKeepsNoAuthority_RealPG
FOGHORN_TENANT_ERASURE_REALPG_TESTS := TestMigrationDatesTheConnectionRecord_RealPG|TestErasureSkipsNodesThatNeverConnected_RealPG|TestErasureNamesOnlyNodesThatLeftAfterTheArtifact_RealPG|TestErasureDatesAChapterByItsRecording_RealPG|TestErasureKeepsTheRecordThatANodeConnected_RealPG|TestErasureNamesLateUploadsLast_RealPG|TestEveryTenantTableRefusesAnErasedTenant_RealPG|TestErasedTenantCannotBeRecreated_RealPG|TestErasureWaitsForCatalogAndNodesNotForRetention_RealPG|TestErasureRefusesAnOpenAccount_RealPG|TestErasureSweepsWhatNoRowNames_RealPG|TestErasureDeletesPointersAndChapters_RealPG|TestErasureLeavesNoRowOfTheRegistry_RealPG|TestErasureWritesOffOnlyNodesThatLeft_RealPG|TestErasureKeepsNodesWhenTheirStateIsUnknown_RealPG|TestErasureDeletesOldVersionsOrNamesTheBucket_RealPG|TestErasureFindsThumbnailVersionsOfPurgedAssets_RealPG|TestErasureDeletesWhatRetentionHolds_RealPG
FOGHORN_MEDIA_AUTHORITY_REALYB_TESTS := TestMediaAuthorityRecovery_RealYugabyte|TestMediaAuthorityReadPairMatchesSeparateReads_RealYugabyte
FOGHORN_QUERY_CATALOG_REALPG_TESTS := TestFoghornGeneratedQueryCatalogPrepares_RealPG|TestConfigSeedApplyAckOutboxSameVersionReplacement_RealPG|TestSourceProjectionRevisionMigrationSeedsDurableHighWater_RealPG|TestSourceProjectionAllocatorKeyScoped_RealPG|TestKeyScopedOrderingAllocators_RealPG|TestLegacyOrderingSequencesRemainBelowCounters_RealPG|TestFederatedArtifactLifecycleDataMigration_RealPG|TestFederatedPointerPurgeEligibilityDataMigrationPreservesAge_RealPG|TestFederatedPointerPurgeEligibilityUsesSessionTimezone_RealPG|TestPurgeableArtifactsIncludeOwnedChaptersAndExcludeFederatedPointers_RealPG|TestFederatedPointerPurgeRetainsSignedTombstoneFence_RealPG|TestTombstoneDuringFederatedPointerPurgePreservesRecoveryClock_RealPG|TestFederatedPointerEligibilityIgnoresOrdinaryMetadataWriters_RealPG|TestFederatedPointerFenceSerializesWithAuthorityProjection_RealPG|TestFailedFederatedPointerCleanupRemainsFencedAndReclaimable_RealPG|TestActiveAuthorityRestoresOnlyInterruptedStalePointerFence_RealPG|TestFederatedPointersAreCacheOnlyForCapacityAndStalePurge_RealPG|TestFederatedPointersCannotEnterOwnerDeletionPaths_RealPG|TestMintArtifactShellRemainsRemoteParentPointer_RealPG|TestArtifactNodePlacementSerializesAbsentRows_RealPG|TestArtifactDeletionRejectsReplayOlderThanPlacement_RealPG|TestMediaAuthorityLookupIndexes_RealPG|TestPushTargetStatusRejectsOlderEvent_RealPG|TestPushTargetStatusUnknownEventTimeUsesArrivalOrder_RealPG|TestDVRParentStorageBackfillMigration_RealPG
FOGHORN_QUERY_CATALOG_REALYB_TESTS_A := TestFoghornGeneratedQueryCatalogPrepares_RealYugabyte|TestConfigSeedApplyAckOutboxSameVersionReplacement_RealYugabyte|TestSourceProjectionRevisionMigrationSeedsDurableHighWater_RealYugabyte|TestSourceProjectionRepairAllocator_RealYugabyte|TestSourceProjectionAllocatorKeyScoped_RealYugabyte
FOGHORN_QUERY_CATALOG_REALYB_TESTS_B := TestKeyScopedOrderingAllocators_RealYugabyte|TestLegacyOrderingSequencesRemainBelowCounters_RealYugabyte|TestArtifactNodePlacementSerializesAbsentRows_RealYugabyte|TestArtifactDeletionRejectsReplayOlderThanPlacement_RealYugabyte
FOGHORN_QUERY_CATALOG_REALPG_TESTS := $(FOGHORN_QUERY_CATALOG_REALPG_TESTS)|TestPlacementAuthorityPairTenantAndVersionFences_RealPG|TestControlReplicaCapabilityLedger_RealPG|TestPlacementMembershipSnapshotStore_RealPG|TestDVRDiagnosis_RealPG|TestRecordingSource_RealPG|TestFreshRelayOriginNodeExcludesRequester_RealPG|TestAdoptRemoteArtifactTakesOriginsCurrentFormat_RealPG
FOGHORN_QUERY_CATALOG_REALYB_TESTS_B := $(FOGHORN_QUERY_CATALOG_REALYB_TESTS_B)|TestPlacementAuthorityPairTenantAndVersionFences_RealYugabyte|TestControlReplicaCapabilityLedger_RealYugabyte|TestMediaAuthorityLookupIndexes_RealYugabyte
FOGHORN_QUERY_CATALOG_REALPG_TESTS := $(FOGHORN_QUERY_CATALOG_REALPG_TESTS)|TestPublisherRecoverySelectionSkipsActiveSessions_RealPG|TestPublisherLookupPlansBounded_RealPG
FOGHORN_KEYSET_PAGE_TESTS := TestUnattributedStoragePairsWalkEveryPair|TestSavedDVRChapterPagesWalkBothWays|TestHeldMediaAuthorityPagesWalkEveryAuthority
FOGHORN_QUERY_CATALOG_REALPG_TESTS := $(FOGHORN_QUERY_CATALOG_REALPG_TESTS)|$(subst |,_RealPG|,$(FOGHORN_KEYSET_PAGE_TESTS))_RealPG
FOGHORN_QUERY_CATALOG_REALYB_TESTS_B := $(FOGHORN_QUERY_CATALOG_REALYB_TESTS_B)|TestPublisherRecoverySelectionSkipsActiveSessions_RealYugabyte|TestPublisherLookupPlansBounded_RealYugabyte|TestMediaIndexPlansBounded_RealYugabyte
FOGHORN_QUERY_CATALOG_REALYB_TESTS_B := $(FOGHORN_QUERY_CATALOG_REALYB_TESTS_B)|$(subst |,_RealYugabyte|,$(FOGHORN_KEYSET_PAGE_TESTS))_RealYugabyte
FOGHORN_QUERY_CATALOG_REALYB_TESTS := $(FOGHORN_QUERY_CATALOG_REALYB_TESTS_A)|$(FOGHORN_QUERY_CATALOG_REALYB_TESTS_B)
COMMODORE_QUERY_CATALOG_REALYB_TESTS := TestGeneratedQueryCatalogPrepares_RealYugabyte|TestArtifactCreationCommandAckLease_RealYugabyte|TestServiceEventOutboxPrunesDelivered_RealYugabyte
COMMODORE_QUERY_CATALOG_REALPG_TESTS := $(COMMODORE_QUERY_CATALOG_REALPG_TESTS)|TestAuthSessionsSchema_RealPG|TestAuthSessionCapCandidateReadsStayBounded_RealPG
COMMODORE_QUERY_CATALOG_REALYB_TESTS := $(COMMODORE_QUERY_CATALOG_REALYB_TESTS)|TestAuthSessionsSchema_RealYugabyte
COMMODORE_QUERY_CATALOG_REALPG_TESTS := $(COMMODORE_QUERY_CATALOG_REALPG_TESTS)|TestStreamFinalizationCascadeBounded_RealPG
COMMODORE_QUERY_CATALOG_REALPG_TESTS := $(COMMODORE_QUERY_CATALOG_REALPG_TESTS)|TestAccountEmailClaimReadsOnlyTheMailItTakes_RealPG
COMMODORE_QUERY_CATALOG_REALPG_TESTS := $(COMMODORE_QUERY_CATALOG_REALPG_TESTS)|TestMediaChoicesStayTenantScoped_RealPG
COMMODORE_QUERY_CATALOG_REALPG_TESTS := $(COMMODORE_QUERY_CATALOG_REALPG_TESTS)|TestPublicArtifactTotalsCountEachPlayableArtifactOnceInItsHoldingCluster_RealPG
COMMODORE_QUERY_CATALOG_REALPG_TESTS := $(COMMODORE_QUERY_CATALOG_REALPG_TESTS)|TestResolveIdentifierCatalogUsesRecordingPolicy_RealPG
COMMODORE_QUERY_CATALOG_REALPG_TESTS := $(COMMODORE_QUERY_CATALOG_REALPG_TESTS)|TestTenantStreamSupportPageStaysOnOneTenant_RealPG
COMMODORE_QUERY_CATALOG_REALPG_TESTS := $(COMMODORE_QUERY_CATALOG_REALPG_TESTS)|TestTenantInventoryStaysOnOneTenant_RealPG
COMMODORE_QUERY_CATALOG_REALYB_TESTS := $(COMMODORE_QUERY_CATALOG_REALYB_TESTS)|TestStreamFinalizationCascadeBounded_RealYugabyte
COMMODORE_KEYSET_PAGE_TESTS := TestSessionRetentionSweepsWalkEveryKey|TestAPITokenPagesWalkBothWays|TestStreamPagesWalkBothWays|TestPlacementActivationBacklogWalksEveryChange
COMMODORE_QUERY_CATALOG_REALPG_TESTS := $(COMMODORE_QUERY_CATALOG_REALPG_TESTS)|$(subst |,_RealPG|,$(COMMODORE_KEYSET_PAGE_TESTS))_RealPG
COMMODORE_QUERY_CATALOG_REALYB_TESTS := $(COMMODORE_QUERY_CATALOG_REALYB_TESTS)|$(subst |,_RealYugabyte|,$(COMMODORE_KEYSET_PAGE_TESTS))_RealYugabyte
COMMODORE_PLACEMENT_REALYB_TESTS_A := TestMediaPlacementRepository_RealYugabyte|TestMediaPlacementManagement_RealYugabyte|TestMediaPlacementPreview_RealYugabyte
COMMODORE_PLACEMENT_REALYB_TESTS_B := TestMediaPlacementObjectPolicy_RealYugabyte|TestMediaPlacementObjectPolicyRetainedDefault_RealYugabyte|TestMediaPlacementDeliveryClaims_RealYugabyte|TestMediaPlacementDeadlineDelivery_RealYugabyte
COMMODORE_MEDIA_AUTHORITY_REALPG_TESTS := TestMediaAuthorityDVRChapterPolicyRefresh_RealPG|TestMediaAuthorityObligationQueue_RealPG|TestMediaAuthorityPublishesOnlyOnChange_RealPG|TestMediaAuthorityFollowsUse_RealPG|TestMediaAuthorityInUseDecision_RealPG|TestMediaAuthorityReconcileReissuesOncePerCompilerChange_RealPG|TestMediaAuthorityDeliveryQueue_RealPG|TestMediaAuthorityConvergenceInvariants_RealPG|TestMediaAuthorityRetention_RealPG
COMMODORE_MEDIA_AUTHORITY_REALPG_TESTS := $(COMMODORE_MEDIA_AUTHORITY_REALPG_TESTS)|TestMediaAuthorityFirstPublicationRechecksParent_RealPG|TestMediaAuthorityCompileFailurePreservesAccess_RealPG|TestMediaAuthorityDeadlineClaimLoad_RealPG|TestMediaAuthorityLostDeliveryClaim_RealPG
COMMODORE_MEDIA_AUTHORITY_REALPG_TESTS := $(COMMODORE_MEDIA_AUTHORITY_REALPG_TESTS)|TestMediaAuthorityObjectCompileAllowanceOnlyTenantPublishDoesNotSupersede_RealPG
COMMODORE_MEDIA_AUTHORITY_REALPG_TESTS := $(COMMODORE_MEDIA_AUTHORITY_REALPG_TESTS)|TestMediaAuthorityIngestRestartSameClusterNoRepublish_RealPG|TestMediaAuthorityIngestMoveClusterRepublishesOnce_RealPG|TestMediaAuthorityOutageOwnerIsStickyOriginAfterDisconnect_RealPG
COMMODORE_MEDIA_AUTHORITY_REALPG_TESTS := $(COMMODORE_MEDIA_AUTHORITY_REALPG_TESTS)|TestMediaAuthorityDeadlineWalk_RealPG
COMMODORE_MEDIA_AUTHORITY_REALPG_TESTS := $(COMMODORE_MEDIA_AUTHORITY_REALPG_TESTS)|TestMediaAuthorityReconcileSingleReplicaPerTick_RealPG|TestMediaAuthorityTenantFanoutChunks_RealPG|TestMediaAuthorityQueueSweepDrainsInBoundedBatches_RealPG|TestMediaAuthorityParkedRearmBudget_RealPG|TestMediaAuthorityPlaybackPolicyChange_OnlyStreamAndChildrenRepublish_RealPG|TestMediaAuthorityCellReachableMakesDeliveriesDue_RealPG
COMMODORE_MEDIA_AUTHORITY_REALYB_TESTS_C := TestMediaAuthorityDVRChapterPolicyRefresh_RealYugabyte|TestMediaAuthorityObligationQueue_RealYugabyte|TestMediaAuthorityPublishesOnlyOnChange_RealYugabyte|TestMediaAuthorityFollowsUse_RealYugabyte|TestMediaAuthorityDeliveryQueue_RealYugabyte|TestMediaAuthorityRetention_RealYugabyte|TestMediaAuthorityQueueIndexesUseRangeSharding_RealYugabyte|TestMediaAuthorityReconcileSingleReplicaPerTick_RealYugabyte|TestMediaAuthorityQueueSweepDrainsInBoundedBatches_RealYugabyte|TestMediaAuthorityParkedRearmBudget_RealYugabyte|TestMediaAuthorityCellReachableMakesDeliveriesDue_RealYugabyte
COMMODORE_MEDIA_AUTHORITY_REALYB_TESTS_D := TestMediaAuthorityObjectCompileAllowanceOnlyTenantPublishDoesNotSupersede_RealYugabyte|TestMediaAuthorityIngestRestartSameClusterNoRepublish_RealYugabyte|TestMediaAuthorityIngestMoveClusterRepublishesOnce_RealYugabyte|TestMediaAuthorityOutageOwnerIsStickyOriginAfterDisconnect_RealYugabyte|TestMediaAuthorityLostDeliveryClaim_RealYugabyte|TestMediaAuthorityInUseDecision_RealYugabyte|TestMediaAuthorityReconcileReissuesOncePerCompilerChange_RealYugabyte|TestMediaAuthorityConvergenceInvariants_RealYugabyte|TestMediaAuthorityFirstPublicationRechecksParent_RealYugabyte|TestMediaAuthorityCompileFailurePreservesAccess_RealYugabyte|TestMediaAuthorityDeadlineClaimLoad_RealYugabyte|TestMediaAuthorityDeadlineWalk_RealYugabyte
COMMODORE_MEDIA_AUTHORITY_REALYB_TESTS := $(COMMODORE_MEDIA_AUTHORITY_REALYB_TESTS_C)|$(COMMODORE_MEDIA_AUTHORITY_REALYB_TESTS_D)
YUGABYTE_HA_TESTS := TestYugabyteSmartDriverThreeNodeHA
YUGABYTE_ROLE_ENGINE_TESTS_A := TestYugabyteRoleUpgradeAppliesPendingMigrations|TestYugabyteRoleMigrationRerunConvergesAfterPartialFailure|TestYugabyteRoleMigrationReplaysOnlyTheStatementThatFailedRetryably|TestYugabyteRoleMigrationRefusesAbortedConcurrentIndex
YUGABYTE_ROLE_ENGINE_TESTS_B := TestYugabyteRoleBoundsRuntimeSessions|TestYugabyteRoleOwnershipSurvivesConcurrentCatalogChange|TestYugabyteRoleAppliesEveryServiceBaseline|TestYugabyteRoleBaselineApplyReplaysAfterARetryableFailure|TestYugabyteRoleFreshInstallAppliesEveryMigration
YUGABYTE_ROLE_ENGINE_TESTS := $(YUGABYTE_ROLE_ENGINE_TESTS_A)|$(YUGABYTE_ROLE_ENGINE_TESTS_B)
NAVIGATOR_QUERY_CATALOG_REALPG_TESTS := TestGeneratedQueryCatalogPrepares_RealPG|TestTenantEdgeApplyAckDeliveryFence_RealPG|TestTenantEdgeApplyAckTeardownSerialization_RealPG|TestTenantEdgeApplyAckClusterRevocationSerialization_RealPG|TestTenantAliasReactivationTeardownSerialization_RealPG|TestTenantBundleAuthoritySerialization_RealPG|TestTenantEdgeApplyAliasFKMigrationCleansOrphans_RealPG|TestNavigatorAutomaticMigrationPhasesConverge_RealPG|TestTenantTLSBundleRevisionExpandReadsLegacyRows_RealPG
NAVIGATOR_QUERY_CATALOG_REALYB_TESTS := TestGeneratedQueryCatalogPrepares_RealYugabyte|TestTenantEdgeApplyAckDeliveryFence_RealYugabyte|TestTenantEdgeApplyAckTeardownSerialization_RealYugabyte|TestTenantEdgeApplyAckClusterRevocationSerialization_RealYugabyte|TestTenantAliasReactivationTeardownSerialization_RealYugabyte|TestTenantBundleAuthoritySerialization_RealYugabyte|TestTenantEdgeApplyAliasFKMigrationCleansOrphans_RealYugabyte|TestNavigatorAutomaticMigrationPhasesConverge_RealYugabyte|TestTenantTLSBundleRevisionExpandReadsLegacyRows_RealYugabyte
NAVIGATOR_STORE_REALPG_TESTS := TestNavigatorStoreQueryPack_RealPG|TestNavigatorCertificateOrderRetries_RealPG|TestNavigatorHeldCertificates_RealPG|TestNavigatorCustomDomainSingleLifecycle_RealPG|TestNavigatorDomainEventOutbox_RealPG
NAVIGATOR_WORKER_REALPG_TESTS := TestTenantAliasTeardownCompletesWithDNSRecordsDisabled_RealPG
PURSER_FREE_FALLBACK_GRPC_MOLLIE_TESTS := TestFreeFallbackKeepsMissedMonthsSeparate_RealPG|TestMollieCancellationKeepsReplacementSubscription_RealPG|TestMollieFallbackFindsFundingThroughActualSubscriptionCreation_RealPG|TestProviderFailureUnderGrantKeepsFallbackObligation_RealPG
PURSER_FREE_FALLBACK_GRPC_FENCE_TESTS := TestFreeFallbackProviderFailureKeepsDurableFence_RealPG|TestFreeFallbackRetainsPendingAndPaidTerm_RealPG
PURSER_FREE_FALLBACK_GRPC_MOVE_TESTS := TestFreeFallbackOldRetriesCannotStarveUntouchedWork_RealPG|TestPaymentFailureMovesToFreeWithFinalInvoice_RealPG|TestOperatorGrantHoldsTheMoveToFree_RealPG|TestFreeFallbackFailuresDoNotStarveLaterTenants_RealPG|TestFreeFallbackStopsUnpaidProviderSubscription_RealPG
PURSER_FREE_FALLBACK_GRPC_REALPG_TESTS := $(PURSER_FREE_FALLBACK_GRPC_MOLLIE_TESTS)|$(PURSER_FREE_FALLBACK_GRPC_FENCE_TESTS)|$(PURSER_FREE_FALLBACK_GRPC_MOVE_TESTS)
PURSER_FREE_FALLBACK_HANDLERS_REALPG_TESTS := TestFreeFallbackRecoveryKeepsUnbilledUsageThroughRenewalReplay_RealPG|TestStripeSubscriptionEndPlansTheMoveToFree_RealPG|TestPaymentFailureGraceIsNotExtendedAndRecoveryCancelsIt_RealPG|TestFailedMollieInstallmentStartsGraceOnlyWhenMollieStopped_RealPG|TestGraceNeverStartsOnFreeOrPrepaidTenants_RealPG|TestMollieCancellationMovesToFreeAtPeriodEnd_RealPG|TestReplacedMollieFailureCannotStartFreeFallback_RealPG
PURSER_GRPC_REALPG_TESTS := TestCheckoutWritesRetainIntendedTaxBeforeProviderIO_RealPG|TestTierUpgradeStartsFreshMonth_RealPG|TestTierUpgradeClockAfterGrantBoundary_RealPG|TestTierUpgradeProviders_RealPG|TestBillingTransitionsSerializeAndPreserveCredit_RealPG|TestBillingEventOutboxLifecycle_RealPG|TestTierCatalogReads_RealPG|TestSubscriptionLifecycleRepository_RealPG|TestAccountOnboardingConvergence_RealPG|TestPrepaidBalanceRepository_RealPG|TestGRPCQueryPack_RealPG|TestTenantAdmissionStatus_RealPG|TestAdminAssignTier_RealPG|TestOperatorBillingGrant_RealPG|TestCheckoutRetryKeepsPayableReservation_RealPG|TestClosedAccountRefusesMonthlyClusterPurchase_RealPG|TestOperatorTrialLifecycle_RealPG|TestOperatorGrantTierAtomic_RealPG|TestOperatorGrantExpiryReplicas_RealPG|TestOperatorGrantExpiryFailuresDoNotStarveLaterTenants_RealPG|TestOperatorGrantMidPeriodPricing_RealPG|TestOperatorGrantProtectsTierChanges_RealPG|TestOperatorAssignmentGrantSnapshot_RealPG|TestOperatorTierChangeCacheFailure_RealPG|TestOperatorGrantEndCancellationRace_RealPG|TestPrepaidToPostpaidSwitchInvoicesOnlyUsageFromTheSwitch_RealPG|TestAdminListPrepaidDoubleChargesFindsPastFinalizations_RealPG|TestPrepaidStatementIsABillingDocumentNotAnInvoice_RealPG|TestPostpaidToPrepaidSwitchInvoicesThePostpaidPhase_RealPG|TestPrepaidPostpaidPrepaidRoundTripBillsEachPhaseOnce_RealPG|TestEraseProviderCustomers_RealPG|TestTenantErasureWaitsForMoneyOwedToAClusterOperator_RealPG|TestEraseProviderCustomersKeepsACustomerRecordedForAnotherAccount_RealPG|TestBillingAddressesNameWhatAnotherAccountUses_RealPG
PURSER_GRPC_REALPG_TESTS := $(PURSER_GRPC_REALPG_TESTS)|TestBillingDiagnosisTenantIsolationAndSecretOmission_RealPG
PURSER_GRPC_REALPG_TESTS := $(PURSER_GRPC_REALPG_TESTS)|TestChangeBillingTierRefusesAnOlderRequestAfterANewerChoice_RealPG|TestCancelClusterSubscriptionExpiresPendingCheckout_RealPG
# The top-level tests of each yugabyte/purser-* run. verify-foghorn-test-selection checks every
# package's lists together, so a test belongs in exactly one. The three Free fallback gRPC runs
# share one list and each select their own subtests.
PURSER_OPERATOR_GRANTS_REALYB_TESTS := TestTierUpgradeClockAfterGrantBoundary_RealYugabyte|TestOperatorGrantTierAtomic_RealYugabyte|TestOperatorGrantExpiryReplicas_RealYugabyte|TestOperatorGrantExpiryFailuresDoNotStarveLaterTenants_RealYugabyte
PURSER_WEBHOOK_RETRY_REALYB_TESTS := TestProviderWebhookRetryIsAuditedTenantScopedAndFenced_RealYugabyte
PURSER_LIVEPEER_FUNDING_REALYB_TESTS := TestLivepeerFundingSignerLostLock_RealYugabyte
PURSER_RESERVATION_REALYB_TESTS := TestProviderReservation_RealYugabyte
PURSER_TOPUP_FENCE_HANDLERS_REALYB_TESTS := TestOldPurserStatementsAreRefusedByTopupFence_RealYugabyte
PURSER_WEBHOOK_RECOVERY_REALYB_TESTS := TestProviderWebhookRecovery_RealYugabyte
PURSER_QUERY_CATALOG_REALYB_TESTS := TestGeneratedQueryCatalogPrepares_RealYugabyte|TestVerificationReminderPageWalksTheSignUpWindow_RealYugabyte|TestMarketplaceClusterPricingPagesWalkBothWays_RealYugabyte|TestSettlementValuationQueueHasBoundedWork_RealYugabyte|TestBillingEventOutboxPrunesDelivered_RealYugabyte|TestProviderWebhookPreRenewalClaimsHonoured_RealYugabyte
PURSER_SETTLEMENT_IDENTITY_REALYB_TESTS := TestProviderSettlementIdentityBackfill_RealYugabyte
# The internal/grpc test of the postgres/purser-eur-ledger run, which covers three packages.
PURSER_EUR_LEDGER_GRPC_REALPG_TESTS := TestPresentmentCurrencyDerivationAndLock_RealPG
PURSER_PRESENTMENT_GRPC_REALPG_TESTS := TestProviderWebhookRetryIsAuditedTenantScopedAndFenced_RealPG|TestCardTopupsCreditTheEURLockedAtCheckoutCreation_RealPG|TestUSDCDepositQuoteLocksEURAndAssetUnitsOnOneReferenceDate_RealPG|TestListBillingDocumentsUnionStatesChargedAndEURAmounts_RealPG|TestInvoiceDocumentStatesLinesCreditAndBothParties_RealPG|TestFinalizedDocumentKeepsThePartiesItWasIssuedTo_RealPG|TestOnSessionInvoicePaymentRecordsTheInvoiceLockedEUR_RealPG
PURSER_GRPC_REALPG_TESTS := $(PURSER_GRPC_REALPG_TESTS)|TestPurserMalformedIDsStayOutOfPostgres_RealPG|TestPurserMalformedIDsAnswerLikeUnknownOnes_RealPG
COMMODORE_MALFORMED_IDS_REALPG_TESTS := TestCommodoreMalformedIDsStayOutOfPostgres_RealPG|TestCommodoreMalformedIDsAnswerLikeUnknownOnes_RealPG
QUARTERMASTER_MALFORMED_IDS_REALPG_TESTS := TestQuartermasterMalformedIDsStayOutOfPostgres_RealPG|TestQuartermasterMalformedIDsAnswerLikeUnknownOnes_RealPG
SKIPPER_MALFORMED_IDS_REALPG_TESTS := TestSkipperMalformedIDsStayOutOfPostgres_RealPG|TestSkipperMalformedIDsAnswerLikeUnknownOnes_RealPG
PURSER_TIER_FEATURES_REALPG_TESTS := TestTierFeatureFlagRemovalConverges_RealPG
PURSER_RELEASE_PREFLIGHT_REALPG_TESTS := TestReleasePreflightOldSchemaAndWorkerCandidates_RealPG
# The handlers downgrade contracts; business logic, so PostgreSQL only.
PURSER_TIER_DOWNGRADE_PROVIDER_TESTS := TestTierDowngradeReachesStripeBeforeRenewal_RealPG|TestTierDowngradeReachesMollieBeforeRenewal_RealPG|TestTierDowngradeRepointConvergesOnLatestTier_RealPG|TestTierDowngradeProviderFailureHoldsAndRetries_RealPG|TestUnconfirmedDowngradeIsDiscoveredAndHeld_RealPG|TestTenantClosureWritesOffCollectionCarry_RealPG|TestFencedStripeEventReportsTheLocalTier_RealPG|TestCancelledStageKeepsAReplacedPrice_RealPG|TestCancelledDowngradeRestoresTheOriginalPrice_RealPG|TestCancelledMollieDowngradeRestoresTheOriginalAmount_RealPG|TestTierSyncRefusesANonMonthlyItem_RealPG|TestProviderDisagreementWithoutARestoreAlerts_RealPG
PURSER_TIER_DOWNGRADE_APPLY_TESTS := TestTierMovedDuringTheProviderCallIsNotConfirmed_RealPG|TestStripeDeletedEventDuringTheStopKeepsTheSchedule_RealPG|TestSuspendedMollieSubscriptionTakesTheNewAmount_RealPG|TestUpgradeWaitsForAnUnfinishedProviderStep_RealPG|TestAppliedFreeDowngradeWritesOffTheCarry_RealPG|TestAppliedPaidDowngradeKeepsTheCarry_RealPG|TestRepeatDowngradeRestoresTheCurrentPrice_RealPG|TestRepeatMollieDowngradeRestoresTheCurrentAmount_RealPG|TestHeldConfirmedDowngradesAreCounted_RealPG|TestHeldConfirmedDowngradesAreListed_RealPG|TestHeldDowngradeRecoveryFinalizesTheHeldInvoice_RealPG|TestHeldDowngradeRecoveryReportsAPricingRefusal_RealPG|TestHeldDowngradeRecoveryKeepsAnUnresolvedManualReviewHold_RealPG|TestHeldDowngradeRecoveryUsesTheDailyJobGates_RealPG
PURSER_TIER_DOWNGRADE_HANDLERS_REALPG_TESTS := $(PURSER_TIER_DOWNGRADE_PROVIDER_TESTS)|$(PURSER_TIER_DOWNGRADE_APPLY_TESTS)
PURSER_TIER_DOWNGRADE_GRPC_REALPG_TESTS := TestChangeBillingTierQueuesProviderStep_RealPG|TestFreeDowngradeKeepsPaidTermThenMoves_RealPG|TestFreeDowngradeRepointKeepsSubscriptionLive_RealPG|TestFreeDowngradeProviderFailureRetries_RealPG|TestFreeDowngradeLeavesAPaymentFailureFallback_RealPG|TestFreeStopAfterAConfirmedPriceChange_RealPG|TestRepointKeepsAPaymentFailureFallback_RealPG|TestConfirmedDowngradePastItsEffectiveTimeRefusesChanges_RealPG|TestMoveToFreeWritesOffCollectionCarry_RealPG|TestTierDowngradeRecoveryRecordsAndReleasesTheHold_RealPG
QUARTERMASTER_CAPABILITIES_REALPG_TESTS := TestNodeDepartureTime_RealPG|TestTenantErasureBlockers_RealPG|TestTenantClusterCapabilities_RealPG|TestNodeEviction_RealPG|TestTenantInfrastructureContainment_RealPG|TestTenantSuspension_RealPG|TestMachineIdentity_RealPG
QUARTERMASTER_HEALTH_WRITES_REALPG_TESTS := TestUnchangedHealthReportsLeaveRowsAndPeerCensusAlone_RealPG|TestUnchangedNodeLivenessLeavesNodeRowsAlone_RealPG|TestWatchMembership_DrainWakesAndExcludesNode_RealPG|TestWatchMembership_ReassignRemovesCluster_RealPG|TestFleetHealthReportFinishesAgainstDistantDatabase_RealPG|TestHealthReportNamingANodeTwiceKeepsTheLaterEntry_RealPG
QUARTERMASTER_HEALTH_WRITES_REALYB_TESTS := TestUnchangedHealthReportsLeaveRowsAndPeerCensusAlone_RealYugabyte|TestUnchangedNodeLivenessLeavesNodeRowsAlone_RealYugabyte|TestWatchMembership_DrainWakesAndExcludesNode_RealYugabyte|TestWatchMembership_ReassignRemovesCluster_RealYugabyte|TestNodeEviction_RealYugabyte|TestTenantSuspension_RealYugabyte|TestMachineIdentity_RealYugabyte
QUARTERMASTER_DOMAIN_EVENTS_REALPG_TESTS := TestStalledHealthWatchesLeaveRequestsTheirConnections_RealPG|TestQuartermasterDomainEventOutbox_RealPG|TestClusterAccessEventsCommitWithAccess_RealPG|TestConcurrentFirstGrantsRecordOneAssignment_RealPG|TestNodeFingerprintOperatorQueries_RealPG|TestNavigatorAliasOutboxPrunesDeliveredRows_RealPG|TestEnrollmentPause_RealPG
COMMODORE_ACCOUNT_LIFECYCLE_REALPG_TESTS := TestOperatorAccountLifecycle_RealPG|TestAccountLimits_RealPG|TestGetMistAdminPrincipal_RealPG|TestAccountIngestRevocationWorkerRequiresConfirmedStop_RealPG|TestDeleteStreamWaitsForDurableIngestRevocation_RealPG|TestDeleteStreamRevocationFailureRollsBackDeletion_RealPG|TestStreamKeysListCurrentPrimaryAfterRotation_RealPG|TestWithheldAssetKeysCoverDerivedAssets_RealPG|TestSignupNetworkListMatching_RealPG|TestUnsuspendKeepsContainment_RealPG|TestSharedAccountFacts_RealPG|TestSignupPauseLifecycle_RealPG|TestTenantWatchLifecycle_RealPG|TestOperatorReadTokenLifecycle_RealPG|TestAccountErasureRequest_RealPG|TestEraseTenantMediaReportsEveryCell_RealPG|TestClosingKeepsAnOperatorsWalletBlockAsAbuse_RealPG|TestBlockingAWalletAgainMakesTheClosureBlockAbuse_RealPG|TestBlocklistEntriesWithoutACause_RealPG
COMMODORE_TENANT_SUSPENSION_REALPG_TESTS := TestTenantSuspensionRefusesAccess_RealPG|TestTenantSuspensionLifecycle_RealPG|TestTenantSuspensionRevokesConcurrentSignIn_RealPG|TestTenantSuspensionAuthority_RealPG|TestTenantSuspensionPublisherLease_RealPG|TestTenantSuspensionRefusesArtifactAuthority_RealPG|TestTenantSuspensionNeverCompiledTenant_RealPG|TestTenantSuspensionStop_RealPG|TestTenantSuspensionReachesDelegatedCallsAtOnce_RealPG|TestTenantSuspensionDelivery_RealPG
COMMODORE_TENANT_ERASURE_REALPG_TESTS := TestTenantErasureRecheckErasesLateEvents_RealPG|TestTenantErasureRechecksYieldAndReportSilence_RealPG|TestTenantErasureBlockers_RealPG|TestTenantErasureRequestRefusals_RealPG|TestTenantErasureRunsInOrderAndCompletes_RealPG|TestTenantErasureWaitsForWhatCannotBeErased_RealPG|TestTenantErasureRecordsFailuresAndBacksOff_RealPG|TestTenantErasureClaimsAreFenced_RealPG|TestTenantErasureRecountReopensAService_RealPG|TestTenantErasureReportsAStalledRequest_RealPG|TestTenantErasureIsBlockedByAbuseDecisions_RealPG|TestTenantErasureShowsWhatMediaRemain_RealPG|TestTenantErasureKeepsTheCellsItStartedWith_RealPG|TestTenantErasureCompletesWhenEveryStoreIsConfirmed_RealPG|TestTenantErasureContinuesWithoutAServiceOnceConfirmed_RealPG|TestTenantErasureRunsAgain_RealPG|TestTenantErasureDeletesKeptRowsWhenTheirDatePasses_RealPG|TestTenantErasureResumesAndBacksOff_RealPG|TestErasureAuthorityConfirmsOnlyTheOpenRequest_RealPG|TestTenantErasureKeepsAnAddressThatAnotherServiceKnowsFromAnotherAccount_RealPG|TestTenantErasureStopsForAnAbuseDecisionAfterTheRequest_RealPG|TestTenantErasureSettlementDoesNotCoverALaterDecision_RealPG|TestTenantErasureErasesOutsideSystemsByTheAccountsOwnAddresses_RealPG|TestTenantErasureKeepsTheIDsUntilTheOutsideSystemsAnswered_RealPG|TestTenantErasureDoesNotHammerASystemThatListsDeletedEntries_RealPG|TestTenantErasureCallsNoOutsideSystemWhileSomethingBlocks_RealPG|TestTenantErasureKeepsTheWalletBlockOfAClosedAccountWithoutItsIdentity_RealPG|TestTenantErasureSettlesAbuseDecisionsOneByOne_RealPG|TestTenantErasureNeedsTheCardsOfTheAccount_RealPG
COMMODORE_ACCOUNT_LIFECYCLE_REALPG_TESTS := $(COMMODORE_ACCOUNT_LIFECYCLE_REALPG_TESTS)|$(COMMODORE_TENANT_SUSPENSION_REALPG_TESTS)|$(COMMODORE_TENANT_ERASURE_REALPG_TESTS)
COMMODORE_DOMAIN_EVENTS_REALPG_TESTS := TestCommodoreDomainEventOutbox_RealPG
PURSER_PRESENTMENT_GRPC_REALPG_TESTS := $(PURSER_PRESENTMENT_GRPC_REALPG_TESTS)|TestPayableInvoicesDeductOnlyOwnedConfirmedCurrencyPayments_RealPG
PURSER_PRESENTMENT_GRPC_REALPG_TESTS := $(PURSER_PRESENTMENT_GRPC_REALPG_TESTS)|TestPublicBillingBoundariesRetainTaxReview_RealPG
PURSER_PRESENTMENT_GRPC_REALPG_TESTS := $(PURSER_PRESENTMENT_GRPC_REALPG_TESTS)|TestBillingTaxReviewBannerScopesCurrentProvider_RealPG
PURSER_DOMAIN_EVENTS_REALPG_TESTS := TestPurserDomainEventOutbox_RealPG|TestMollieBillingEventsCommitWithTheirState_RealPG
FOGHORN_GRPC_REALPG_TESTS := TestRequestedUploadEventsCarryTheCaller_RealPG|TestStopReachesOnlyRecentlyEndedPublishers_RealPG|TestRetentionCorrectionUnderAnOperatorHold_RealPG|TestVodImportRecordsSourceAndQueuesProcessing_RealPG|TestTerminalArtifactSettlesSyncStatus_RealPG|TestListDVRChapterOverlaps_ServedVersionsAndTheirHoles_RealPG|TestListDVRChapterOverlaps_UnrecordedRestore_RealPG|TestChapterDownloadSpanIsTheOwnersChapterLedger_RealPG
FOGHORN_TRIGGERS_REALPG_TESTS := TestStorageEvictionOfDeletedArtifactReachesDecklogWithOwnerTenant_RealPG|TestVanishOnlyEndForwardsSessionEndFact_RealPG|TestStreamEndedAcrossHelmsmanRestartForwardsSessionEnd_RealPG
FOGHORN_TRIGGERS_REALPG_TESTS := $(FOGHORN_TRIGGERS_REALPG_TESTS)|TestStreamBufferPullMintsSessionEvents_RealPG
FOGHORN_TRIGGERS_REALPG_TESTS := $(FOGHORN_TRIGGERS_REALPG_TESTS)|TestPublisherAdmissionWAN_RealPG|TestEveryRestreamReasonIsStored_RealPG|TestUnconfirmedAbsenceKeepsPublisherSession_RealPG
PURSER_HANDLERS_DOMAIN_EVENTS_REALPG_TESTS := TestStripeSubscriptionPaymentFailedRecordedOncePerCharge_RealPG
PURSER_HANDLERS_REALPG_TESTS := TestProcessUsageSummaryAbsentDimensions_RealPG|TestV3UsageRowsRemainImmutableOnConflictingReplay_RealPG|TestV2UsageEnvelopePersistsIdempotentlyOnV3Schema_RealPG|TestV2ProviderReplayAdoptsBackfilledEmptyDimensions_RealPG|TestMeteringSourceRegionRemainsAuthoritative_RealPG|TestPrepaidUsageSettlementMatchesAppliedBalanceTransactions_RealPG|TestProviderWebhookInboxRepository_RealPG|TestCryptoTaxDocuments_RealPG|TestCryptoTaxDocumentAnomalyReopensAndResolves_RealPG|TestCryptoScannerReadinessFollowsFinalizedCatchUp_RealPG|TestSilentNetworksDoNotHoldUpCreditsOnOthers_RealPG|TestRangeIsRescannedAfterATimeoutAndCreditedOnce_RealPG|TestEmbeddedFacilitatorSerializesRelayerNoncesAcrossReplicas_RealPG|TestInvoiceEmailOutboxLifecycleAndReads_RealPG|TestInvoiceEmailOverdueBalanceRead_RealPG|TestOperationalDatabaseGuards_RealPG|TestPrepaidBalanceCurrencyRepairMigration_RealPG|TestInvoiceCollectionMinimumSerializesAndPersists_RealPG|TestInvoiceRatingRepository_RealPG|TestInvoiceSettlementSurvivesConcurrentConfirmations_RealPG|TestInvoiceSettlementWaitsForFullCoverage_RealPG|TestInvoiceSettlementRecomputesOnAlreadyConfirmedReplay_RealPG|TestMonthlyInvoiceReplaysAfterSerializationFailure_RealPG|TestMonthlyInvoiceRejectsPhaseChangedByGrant_RealPG|TestProviderCheckoutExpiryReleasesReservation_RealPG|TestStripeWebhookPreservesClosedGrantPhase_RealPG|TestPostpaidGrantBoundaryKeepsAdvanceFeeForNetting_RealPG|TestPostpaidPrepaidCreditIsTakenWhenTheInvoiceIsFinalized_RealPG|TestReturnOpenInvoicePrepaidCredit_RealPG|TestPrepaidMonthEndStatesUsageWithoutChargingTheBalanceAgain_RealPG|TestPrepaidStatementChargesMonthlyClusterFeeOnce_RealPG|TestPrepaidStatementEmailReadsAsAStatement_RealPG|TestPrepaidRoundTripMonthEndStartsTheNextMonth_RealPG|TestPostpaidMonthEndAfterPrepaidSwitchesStartsTheNextMonth_RealPG|TestPostpaidToPrepaidSwitchBillsEachPhaseOnce_RealPG|TestPostpaidPhaseCloseCollectsTheClosingInvoice_RealPG|TestPostpaidPhaseCloseRetriesWhenThePhaseChangedSinceRating_RealPG|TestUsageReportInFlightAtASwitchIsBilledByExactlyOnePhase_RealPG|TestUsageProcessedUnderTheModelATenantLeftIsPaidOnceByItsPhase_RealPG|TestUsageCorrectionStraddlingASwitchIsBilledOnce_RealPG|TestRoundTripPaysThePostpaidBaseFeeOnlyForItsOwnTime_RealPG|TestEarlyClosedPeriodKeepsItsInvoiceCreditFromTheNextDraft_RealPG|TestSwitchToPrepaidForfeitsTheUnusedAdvanceBaseFee_RealPG|TestSwitchOfAMollieAnchoredSubscriptionFinalizesItsDraft_RealPG|TestSwitchClosesItsPhaseWithAnOverlappingDraftStartingElsewhere_RealPG|TestPrepaidSettlementWaitsForASwitchClosingItsPhase_RealPG|TestLivepeerFundingSignerLostLock_RealPG|TestLivepeerFundingDailyCapCountsOnlyCommittedFunds_RealPG|TestReviewedForeignQuotesKeepAcceptedIdentityAfterPolicyChanges_RealPG|TestVATQuoteRetainsTheDecisionEvidence_RealPG|TestPostpaidTaxReviewHoldsAndResumesSameInvoice_RealPG|TestPostpaidTaxReviewCannotAdvanceBillingPhase_RealPG|TestTaxedMollieRecurringWebhookKeepsPaymentLifecycle_RealPG|TestProviderTaxProfileRetainsOneIdentityAcrossEvidenceRefresh_RealPG|TestStripeRenewalRequiresMatchingTaxSetup_RealPG|TestPostpaidPricingReviewIsNotReportedAsTaxReview_RealPG|TestNativeMollieIssuanceDoesNotAssessInsideLockedTransaction_RealPG|TestNativeMolliePendingOutcomeDoesNotReadSubscription_RealPG|TestStripeTransientAssessmentRetriesWithoutFreezingReview_RealPG|TestNativeMollieTransientAssessmentRetriesBeforeIssuance_RealPG|TestNativeMollieOutageGraceRetainsVisibleReview_RealPG|TestNativeMollieLegacyWhitespaceDoesNotRequireReview_RealPG|TestStripeAcceptedOriginalSurvivesCurrentConfigurationChanges_RealPG|TestStripeUnknownOriginalsRemainUnclassifiedAcrossRedelivery_RealPG|TestStripeRetainedMismatchedMoneyCannotBeReclassified_RealPG|TestStripeLegacyWhitespaceProfileRetainsOriginalIdentity_RealPG|TestNativeMollieConfirmedPaymentRetainsAcceptedSupplier_RealPG|TestNativeMolliePaymentBeforeAcceptedEvidenceRequiresReview_RealPG|TestStripeResolvedOriginalReviewStaysResolved_RealPG|TestStripeInvoiceRejectsEvidenceAfterTaxPoint_RealPG|TestStripeUnknownWebhookDoesNotReassessToday_RealPG|TestStripeReverseChargeUsesTaxPointEvidence_RealPG|TestStripeGraceOriginalKeepsDocumentReviewAfterVIESNotice_RealPG|TestBillingTaxReviewOnlyNewFactsReopen_RealPG|TestNativeMollieIncompleteRecurringProfileCollectsDutchVAT_RealPG|TestStripeIncompleteRecurringRenewalsRetainVATAndSeparateReviews_RealPG|TestRecurringTaxPreflightsIncompleteProfilesAndInvalidClaims_RealPG|TestRecurringTaxFallbackFreezesEffectiveDomesticRate_RealPG|TestRecurringTaxVIESOutageDoesNotBecomeDomesticFallback_RealPG|TestProviderGraceBackfillPreservesIssuedFactsAndClosedReviews_RealPG|TestProviderDocumentsHaveNoInactiveReassessmentSchema_RealPG|TestNativeMollieInvalidAcceptedProofKeepsConfirmedOutcome_RealPG|TestPostpaidVIESOutageRetriesWithoutPermanentReview_RealPG|TestStripeIssuedPartiesRequireAcceptedIdentity_RealPG|TestProviderRenewalDoesNotVerifyStaleTaxAfterSyncFailure_RealPG|TestProviderTaxExpectationHistoryAtPoint_RealPG|TestMollieDoesNotPromoteEvidenceAfterPayment_RealPG|TestAdvanceBaseFeeTaxReviewIsVisibleAndStable_RealPG|TestAdvanceUpgradePermanentTaxRefusalCancelsUnacceptedPurchase_RealPG|TestLegacyCryptoRepairDoesNotPromoteLaterVIESProof_RealPG|TestNativeMollieFallbackPreservesHistoricalReviewReasons_RealPG|TestNativeMollieInvalidAcceptedProfileHasReviewReason_RealPG|TestExistingRelationshipKeepsUntaxedTreatmentUntilProfileCompleted_RealPG|TestExistingMollieRelationshipKeepsItsCollectionAmount_RealPG|TestStripeDocumentsOfUnassessedRelationshipNeedNoTaxReview_RealPG|TestUsageSettlementLeavesTopUpsAndPlanChangesFree_RealPG|TestUsageSettlementStaysExactAroundConcurrentChanges_RealPG|TestParallelUsageSettlementsChargeThePeriodOnce_RealPG|TestPrepaidPhaseCloseUsesOnlyWhatItRatedBefore_RealPG|TestMonthCloseAsksTheVATServiceWithoutHoldingTheTenant_RealPG|TestTopUpQuoteAsksTheVATServiceWithoutHoldingTheTenant_RealPG|TestMonthCloseUsesOnlyEvidenceOfTheClaimInForce_RealPG|TestMonthCloseVATOutageKeepsNumbersAndGrace_RealPG|TestInvoiceLinesAreReplacedAsASet_RealPG|TestRunningUsageTotalsEqualTheFullReadOverAPeriod_RealPG|TestDraftReadsOnlyRecentUsage_RealPG|TestPostpaidDraftNeverWaitsForTheBalance_RealPG
PURSER_PRESENTMENT_GRPC_REALPG_TESTS := $(PURSER_PRESENTMENT_GRPC_REALPG_TESTS)|TestBillingDetailsNormalizeProvidedFieldsWithoutReplacingOthers_RealPG|TestBillingDiagnosisRetainsOrphanRecovery_RealPG|TestCryptoReadinessIgnoresFiatTaxReviews_RealPG|TestCryptoReadinessNeedsOnlyEffectiveDutchRate_RealPG|TestBillingTaxReviewsOperatorScopeAndAcknowledgements_RealPG|TestCompleteBillingProfileSaveStartsAssessedTax_RealPG
PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS := TestClusterMonthlyFeeKeepsSplitCycle_RealPG|TestUSDCDepositCreditsTheLockedEURAndDocumentsEURVAT_RealPG|TestX402QuoteLocksTheUSDRateForCreditAndDocument_RealPG|TestUSDInvoiceFinalizationPresentsAtTheFinalizationRate_RealPG|TestStripeSettlementFromChargeUpdatedAndRetry_RealPG|TestMollieSettlementReadsBalanceTransactionsBackToTheCursor_RealPG|TestPrepaidTopupReversalLedger_RealPG|TestLatePrepaidCryptoReceiptGoesToReviewWithoutCredit_RealPG|TestX402QuoteExpiryRefusesClaimAndRecordsLateSettlement_RealPG|TestAdvanceBilledTierUpgradeClosesThePeriodAndProratesTheBaseFee_RealPG|TestIneligibleCheckoutCompensates_RealPG|TestAdvanceSetupRefusesMidPeriodTierChange_RealPG|TestAdvanceBaseFeeCreditIsCappedAndAudited_RealPG|TestAdvanceBilledTierChangeReducesAnUnpaidPreviousBaseFeeInvoice_RealPG|TestAdvanceBilledTierChangeWaitsForAPendingPreviousBaseFeeCharge_RealPG|TestOffSessionInvoicePaymentsRecordTheInvoiceLockedEUR_RealPG|TestMollieSettlementRereadsLateRowsWithoutPinningTheCursor_RealPG|TestPurserInvoicedClusterMonthlyFeeProratesByActiveTime_RealPG|TestMollieFirstPaymentUsesThePresentmentCurrencyItWasCreatedUnder_RealPG
PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS := $(PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS)|TestFrozenBaseFeeTierChangeUsesSourceCreditWithoutMutatingTax_RealPG|TestNativeMolliePaymentsFreezeOneExclusiveTaxInvoice_RealPG|TestNativeMollieUpgradeCreditsOriginalSourceTax_RealPG|TestFundingReturnCapsSharedLotAgainstRevokedCredit_RealPG|TestTaxedAdvanceRefundDebitsOnlyNetAndCreditsOriginalVAT_RealPG|TestPrepaidAdvancesAreNotTaxedTwice_RealPG|TestRegularInvoicesFreezeExclusiveVAT_RealPG|TestVIESGraceExpiryRevalidationAndPermanentFaultBarrier_RealPG|TestStripeOriginalDocumentsImportRetryAndOwnership_RealPG|TestCryptoAdvanceCreditDocumentAndReorgAreAtomic_RealPG|TestStorageProviderCreditLookupKeepsUsageAndCorrectionShares_RealPG
PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS := $(PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS)|TestStripeResourceWebhookOwnershipUsesLocalRecords_RealPG|TestMolliePolledConflictDoesNotBlockLaterSettlements_RealPG|TestProviderNativeSettlementValuation_RealPG|TestProviderNativeEvidenceSurvivesMissingValuation_RealPG|TestProviderNativeValuationConcurrentReplay_RealPG|TestProviderNativeSettlementConstraints_RealPG|TestProviderNativeSettlementRoundingUsesUTCReferenceDate_RealPG|TestProviderSettlementRecoveryPreservesCauseAndOwner_RealPG|TestPolledBlockedSettlementRemainsVisibleWithoutWebhook_RealPG|TestProviderSettlementConflictStaysBlockedAfterValuation_RealPG
PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS := $(PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS)|TestAdvanceActivationStartsOneCappedCalendarMonth_RealPG|TestReplacementBaseFeeCannotBeCreditedTwice_RealPG|TestCheckoutRefundSettlementAndOperatorCredit_RealPG|TestHistoricalMollieSubscriptionCheckoutSettlesWithoutRefund_RealPG|TestCheckoutWakeStartsNewRecoveryAttempt_RealPG|TestDefiniteCheckoutRejectionReleasesOnlyUnboundIntent_RealPG|TestSuspensionStopRetriesAndRespectsResumption_RealPG
PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS := $(PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS)|TestHistoricalRecoveryDoesNotReplaceEstablishedSubscription_RealPG|TestCheckoutRecoveryAuditTerminalResultIsImmutable_RealPG|TestProviderWebhookAlternatingWaitFailureAlerts_RealPG|TestCheckoutRecoveryTerminalOutcomeStable_RealPG|TestForcedRecoveryOnlyLocatesProviderObjects_RealPG|TestMollieCompletionSurvivesLateSettlement_RealPG|TestAsyncFailureKeepsFenceUntilCancellation_RealPG|TestTenantClosureStopsBilling_RealPG|TestTenantClosureFencesWaitingPricingWrite_RealPG|TestTenantClosureDoesNotInvoicePhaseOpenedAfterCutoff_RealPG|TestTenantClosureCancelsLateClusterSubscription_RealPG|TestTenantClosureRecoversUnfulfilledClusterReceipts_RealPG|TestTenantClosureCancelsPendingTierUpgrade_RealPG
PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS := $(PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS)|TestPendingCheckoutPreservesEstablishedStripeSubscription_RealPG|TestProviderCheckoutAbandonedAttempts_RealPG|TestProviderCheckoutLegacyRowsDoNotFence_RealPG|TestProviderCheckoutReservationDeadline_RealPG|TestProviderCompletionBeforeDeadlineDeliveredLate_RealPG|TestProviderCheckoutLegacyNaturalWindow_RealPG|TestStripeDelayedSettlementKeepsReservationUntilTerminal_RealPG|TestHistoricalCompletedStripeCheckoutAndUnboundRecovery_RealPG|TestProviderSettlementWaitBackoffAndAgeAlert_RealPG|TestCheckoutRequestJournalAndLateResponseHandoff_RealPG|TestMollieRequestJournalHasOneHourCredentialScope_RealPG|TestPreparedCheckoutCanRecoverWithoutProvider_RealPG|TestRecoveryPreservesProviderCompletionAndOperatorCanCloseOpenCheckout_RealPG|TestMollieFirstPaymentRecoveryWinsDuringMandateFetch_RealPG|TestExpiredCheckoutUnblocksPreviousBaseFee_RealPG|TestMollieCursorAdvancePreservesConcurrentRewind_RealPG
NAVIGATOR_STORE_REALYB_TESTS := TestNavigatorStoreQueryPack_RealYugabyte|TestNavigatorHeldCertificates_RealYugabyte|TestNavigatorCustomDomainSingleLifecycle_RealYugabyte
FOGHORN_STATE_REALVALKEY_TESTS := TestRedisStateContracts_RealValkey|TestTenantCapacityContracts_RealValkey|TestTenantCapacityPlacementDeadline_RealValkey|TestTenantCapacityRenewRespectsCap_RealValkey|TestTenantCapacityBoundedCleanupCannotEraseReactivatedViewer_RealValkey|TestTenantCapacityTargetReconciledBeyondBoundedCleanup_RealValkey|TestArtifactFenceAdvance_RealValkey
FOGHORN_CONTROL_REALVALKEY_TESTS := TestStreamRegistryContracts_RealValkey|TestInboundPullViewerHerd_RealValkey|TestRelayGrantContracts_RealValkey
FOGHORN_FEDERATION_REALVALKEY_TESTS := TestFederationCacheContracts_RealValkey|TestPlacementReceipts_RealValkey

.PHONY: verify-commodore-placement-test-selection
verify-commodore-placement-test-selection:
	@./scripts/check-go-test-selection.sh api_control ./internal/grpc '$(COMMODORE_PLACEMENT_REALYB_TESTS_A)|$(COMMODORE_PLACEMENT_REALYB_TESTS_B)' '^TestMediaPlacement.*_RealYugabyte$$'
	@./scripts/check-go-test-selection.sh api_control ./internal/grpc '$(COMMODORE_MEDIA_AUTHORITY_REALPG_TESTS)' '^TestMediaAuthority.*_RealPG$$'
	@./scripts/check-go-test-selection.sh api_control ./internal/grpc '$(COMMODORE_MEDIA_AUTHORITY_REALYB_TESTS)' '^TestMediaAuthority.*_RealYugabyte$$'

verify-foghorn-test-selection: verify-commodore-placement-test-selection verify-purser-free-fallback-test-selection verify-purser-tier-downgrade-test-selection
	@./scripts/check-go-test-selection.sh api_control ./internal/grpc '$(COMMODORE_MALFORMED_IDS_REALPG_TESTS)' '^TestCommodoreMalformedIDs.*_RealPG$$'
	@./scripts/check-go-test-selection.sh api_tenants ./internal/grpc '$(QUARTERMASTER_MALFORMED_IDS_REALPG_TESTS)' '^TestQuartermasterMalformedIDs.*_RealPG$$'
	@./scripts/check-go-test-selection.sh api_consultant ./internal/chat '$(SKIPPER_MALFORMED_IDS_REALPG_TESTS)' '^TestSkipperMalformedIDs.*_RealPG$$'
	@./scripts/check-go-test-selection.sh cli ./pkg/provisioner '$(CLI_PROVISIONER_REAL_ENGINE_TESTS)' '^Test' schema_verify
	@./scripts/check-go-test-selection.sh pkg ./erasure '$(ERASURE_REGISTRY_REALPG_TESTS)' '_RealPG$$' schema_verify
	@./scripts/check-go-test-selection.sh pkg ./erasure '$(ERASURE_REGISTRY_REALCH_TESTS)' '_RealClickHouse$$' schema_verify
	@./scripts/check-go-test-selection.sh api_control ./internal/grpc '$(COMMODORE_INGEST_CLAIM_REALPG_TESTS)' '^(TestEveryPushTargetReasonIsStored_|TestValidateStreamKey_|TestSyncActiveIngestPlacement_|TestClearStreamActiveCluster_|TestPublisherLease_|TestCanonicalEmail_|TestStalledWorkersLeaveRequestsTheirConnections_|TestRegisterNotifiesTheOwnerOfAMailboxAlias_|TestEmailLinkRequestLimits_|TestRecoveryRequestOutbox_).*RealPG$$'
	@./scripts/check-go-test-selection.sh api_control ./internal/grpc '$(COMMODORE_TENANT_SUSPENSION_REALPG_TESTS)' '^TestTenantSuspension.*_RealPG$$'
	@./scripts/check-go-test-selection.sh api_control ./internal/grpc '$(COMMODORE_TENANT_ERASURE_REALPG_TESTS)' '^(TestTenantErasure|TestErasureAuthority).*_RealPG$$'
	@./scripts/check-go-test-selection.sh api_control ./internal/grpc '$(COMMODORE_PLACEMENT_ACTIVATION_REALPG_TESTS)' '^TestPlacementActivation.*_RealPG$$'
	@./scripts/check-go-test-selection.sh api_control ./internal/grpc '$(COMMODORE_CELL_CAPABILITY_REALPG_TESTS)' '^(TestRecordCapability_|TestCapabilityAck_|TestReportCapability_|TestObligationLease).*_RealPG$$'
	@./scripts/check-go-test-selection.sh cli ./cmd '$(CLI_CMD_REALPG_TESTS)' 'RealPG$$'
	@./scripts/check-go-test-selection.sh api_billing ./internal/handlers '$(PURSER_HANDLERS_REALPG_TESTS)|$(PURSER_HANDLERS_DOMAIN_EVENTS_REALPG_TESTS)|$(PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS)|$(PURSER_FREE_FALLBACK_HANDLERS_REALPG_TESTS)|$(PURSER_TIER_DOWNGRADE_HANDLERS_REALPG_TESTS)' 'RealPG$$'
	@./scripts/check-go-test-selection.sh api_billing ./internal/grpc '$(PURSER_GRPC_REALPG_TESTS)|$(PURSER_EUR_LEDGER_GRPC_REALPG_TESTS)|$(PURSER_PRESENTMENT_GRPC_REALPG_TESTS)|$(PURSER_DOMAIN_EVENTS_REALPG_TESTS)|$(PURSER_FREE_FALLBACK_GRPC_REALPG_TESTS)|$(PURSER_TIER_DOWNGRADE_GRPC_REALPG_TESTS)' 'RealPG$$'
	@./scripts/check-go-test-selection.sh api_billing ./internal/grpc '$(PURSER_OPERATOR_GRANTS_REALYB_TESTS)|$(PURSER_WEBHOOK_RETRY_REALYB_TESTS)' 'RealYugabyte$$'
	@./scripts/check-go-test-selection.sh api_billing ./internal/handlers '$(PURSER_LIVEPEER_FUNDING_REALYB_TESTS)|$(PURSER_RESERVATION_REALYB_TESTS)|$(PURSER_TOPUP_FENCE_HANDLERS_REALYB_TESTS)|$(PURSER_WEBHOOK_RECOVERY_REALYB_TESTS)' 'RealYugabyte$$'
	@./scripts/check-go-test-selection.sh api_billing ./internal/database/purserdb '$(PURSER_QUERY_CATALOG_REALYB_TESTS)' 'RealYugabyte$$'
	@./scripts/check-go-test-selection.sh api_billing ./internal/datamigrations '$(PURSER_SETTLEMENT_IDENTITY_REALYB_TESTS)' 'RealYugabyte$$'
	@./scripts/check-go-test-selection.sh api_billing ./internal/releasepreflight '$(PURSER_RELEASE_PREFLIGHT_REALPG_TESTS)' 'RealPG$$'
	@./scripts/check-go-test-selection.sh api_incidents ./internal/notify '$(LOOKOUT_DELIVERY_REALPG_TESTS)' 'RealPG$$'
	@./scripts/check-go-test-selection.sh api_incidents ./internal/notify '$(LOOKOUT_DELIVERY_REALYB_TESTS)' 'RealYugabyte$$'
	@./scripts/check-go-test-selection.sh api_control ./internal/database/commodoredb '$(COMMODORE_QUERY_CATALOG_REALPG_TESTS)' 'RealPG$$'
	@./scripts/check-go-test-selection.sh api_balancing ./internal/control '$(FOGHORN_CONTROL_REALPG_TESTS)' 'RealPG$$'
	@./scripts/check-go-test-selection.sh api_balancing ./internal/grpc '$(FOGHORN_GRPC_REALPG_TESTS)' 'RealPG$$'
	@./scripts/check-go-test-selection.sh api_balancing ./internal/triggers '$(FOGHORN_TRIGGERS_REALPG_TESTS)' 'RealPG$$'
	@./scripts/check-go-test-selection.sh api_balancing ./internal/triggers 'TestPublisherAdmissionWAN_RealYugabyte' '^TestPublisherAdmissionWAN_RealYugabyte$$'
	@./scripts/check-go-test-selection.sh api_balancing ./internal/control '$(FOGHORN_CONTROL_REALYB_TESTS)|$(FOGHORN_INVENTORY_REALYB_TESTS)|$(FOGHORN_PRESENCE_REALYB_TESTS)' 'RealYugabyte$$'
	@./scripts/check-go-test-selection.sh api_control ./internal/grpc 'TestPublisherLease_RealYugabyte' '^TestPublisherLease_RealYugabyte$$'
	@./scripts/check-go-test-selection.sh api_balancing ./internal/jobs '$(FOGHORN_JOBS_REALPG_TESTS)' 'RealPG$$'
	@./scripts/check-go-test-selection.sh api_balancing ./internal/jobs '$(FOGHORN_JOBS_REALYB_TESTS)' 'RealYugabyte$$'
	@./scripts/check-go-test-selection.sh api_balancing ./internal/federation '$(FOGHORN_FEDERATION_REALPG_TESTS)' 'RealPG$$'
	@./scripts/check-go-test-selection.sh api_balancing ./internal/mediaauthority '$(FOGHORN_MEDIA_AUTHORITY_REALPG_TESTS)' 'RealPG$$'
	@./scripts/check-go-test-selection.sh api_balancing ./internal/tenanterasure '$(FOGHORN_TENANT_ERASURE_REALPG_TESTS)' 'RealPG$$' schema_verify
	@./scripts/check-go-test-selection.sh api_balancing ./internal/mediaauthority '$(FOGHORN_MEDIA_AUTHORITY_REALYB_TESTS)' 'RealYugabyte$$'
	@./scripts/check-go-test-selection.sh api_balancing ./internal/database/foghorndb '$(FOGHORN_QUERY_CATALOG_REALPG_TESTS)' 'RealPG$$'
	@./scripts/check-go-test-selection.sh api_balancing ./internal/database/foghorndb '$(FOGHORN_QUERY_CATALOG_REALYB_TESTS)' 'RealYugabyte$$'
	@./scripts/check-go-test-selection.sh api_dns ./internal/database/navigatordb '$(NAVIGATOR_QUERY_CATALOG_REALYB_TESTS)' 'RealYugabyte$$'
	@./scripts/check-go-test-selection.sh api_control ./internal/database/commodoredb '$(COMMODORE_QUERY_CATALOG_REALYB_TESTS)' 'RealYugabyte$$'
	@FRAMEWORKS_TEST_SELECTION_TAGS=yugabyte_ha ./scripts/check-go-test-selection.sh pkg ./database '$(YUGABYTE_HA_TESTS)' '^Test' yugabyte_ha
	@FRAMEWORKS_TEST_SELECTION_TAGS=yugabyte_role_engine ./scripts/check-go-test-selection.sh cli ./pkg/provisioner '$(YUGABYTE_ROLE_ENGINE_TESTS)' '^TestYugabyteRole' yugabyte_role_engine
	@./scripts/check-go-test-selection.sh api_dns ./internal/database/navigatordb '$(NAVIGATOR_QUERY_CATALOG_REALPG_TESTS)' 'RealPG$$'
	@./scripts/check-go-test-selection.sh api_dns ./internal/store '$(NAVIGATOR_STORE_REALPG_TESTS)' 'RealPG$$'
	@./scripts/check-go-test-selection.sh api_dns ./internal/worker '$(NAVIGATOR_WORKER_REALPG_TESTS)' 'RealPG$$'
	@./scripts/check-go-test-selection.sh api_dns ./internal/store '$(NAVIGATOR_STORE_REALYB_TESTS)' 'RealYugabyte$$'
	@./scripts/check-go-test-selection.sh api_webhooks ./internal/integration '$(BOSUN_REALYB_TESTS)' 'RealYugabyte$$'
	@./scripts/check-go-test-selection.sh api_tenants ./internal/grpc '$(QUARTERMASTER_HEALTH_WRITES_REALYB_TESTS)' '^(TestUnchangedHealthReports|TestUnchangedNodeLiveness|TestWatchMembership_|TestNodeEviction_|TestTenantSuspension_|TestMachineIdentity_).*RealYugabyte$$'
	@./scripts/check-go-test-selection.sh api_balancing ./internal/state '$(FOGHORN_STATE_REALVALKEY_TESTS)' 'RealValkey$$'
	@./scripts/check-go-test-selection.sh api_balancing ./internal/control '$(FOGHORN_CONTROL_REALVALKEY_TESTS)' 'RealValkey$$'
	@./scripts/check-go-test-selection.sh api_balancing ./internal/federation '$(FOGHORN_FEDERATION_REALVALKEY_TESTS)' 'RealValkey$$'

verify-schema: verify-foghorn-test-selection
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-schema requires a running Docker daemon (real-engine tests must run, not skip)"; exit 1; }
	@echo "Verifying schema convergence + real-engine behavior tests (Docker)..."
	@# Explicit -run list so ONLY the real-engine schema tests execute — the schema_verify build tag is
	@# additive and would otherwise also run the package's ordinary (untagged) unit tests. The Yugabyte baseline
	@# reapply-and-completion test alone takes about 18 minutes, so the package bound covers the whole set.
	@cd cli && FRAMEWORKS_SCHEMA_VERIFY_FROM_TAG='$(SCHEMA_VERIFY_FROM_TAG)' go test -tags schema_verify -run '$(SCHEMA_VERIFY_TESTS)' -count=1 -timeout 3600s ./pkg/provisioner/
	@echo "Running real-engine production-path freeze + chapter-auth + thumbnail-foundation tests (Docker: claim concurrency, ledger atomicity, NULL-safe constraints, finalize-node binding, thumbnail publish/completion, deletion-saga tombstone fences, HA recovery lease)..."
	@cd api_balancing && go test -tags schema_verify -run '$(FOGHORN_CONTROL_REALPG_TESTS)' -count=1 -timeout 600s ./internal/control/
	@echo "Running real-engine admission-ledger to Redis membership-cleanup proof (Docker: tenant/revision anti-join and exact tombstone purge)..."
	@cd api_balancing && go test -tags schema_verify -run '$(FOGHORN_FEDERATION_REALPG_TESTS)' -count=1 -timeout 600s ./internal/federation/
	@cd api_balancing && go test -tags schema_verify -run '$(FOGHORN_MEDIA_AUTHORITY_REALPG_TESTS)' -count=1 -timeout 600s ./internal/mediaauthority/
	@cd api_balancing && go test -tags schema_verify -run '$(FOGHORN_TENANT_ERASURE_REALPG_TESTS)' -count=1 -timeout 600s ./internal/tenanterasure/
	@cd api_balancing && go test -tags schema_verify -run '$(FOGHORN_TRIGGERS_REALPG_TESTS)' -count=1 -timeout 600s ./internal/triggers/
	@echo "Running real-engine production-path cleanup + purge-ownership + stream-cleanup drainer + thumbnail-lifecycle integration tests (Docker: multipart-vs-stale-freeze cleanup, ownership filter NULL semantics, durable stream-cleanup convergence + local-alias routing, full publish→delete→drain lifecycle)..."
	@cd api_balancing && go test -tags schema_verify -run '$(FOGHORN_JOBS_REALPG_TESTS)' -count=1 -timeout 600s ./internal/jobs/
	@echo "Running real-engine Commodore two-phase deletion saga test (Docker: outbox claim/lease/finalize converges a stream deletion through a Foghorn delivery outage — coordination only, Foghorn RPCs faked)..."
	@cd api_control && go test -tags schema_verify -run 'TestStreamCleanupOutboxLoop_DeliveryOutageConverges_RealPG|TestUpdateArtifactCatalogSnapshot_ServingClusterEqualRevisionRepair_RealPG|TestStreamThumbnailCleanup_DispatchesEveryOwningCell_RealPG|TestRecordStreamActiveCluster_ServiceOnly_DoesNotTouchServingSet_RealPG|TestClearStreamActiveCluster_ReleasesManagedClaimAfterSoftDelete_RealPG|TestDeleteStream_RoutesToEveryServingCell_RealPG|TestRegisterStreamThumbnailServingCell_FencesOnDeletion_RealPG|TestStreamThumbnailCleanup_HangingCellDoesNotStarveSiblings_RealPG|TestRegisterVsDeleteStream_Linearizes_RealPG|TestStreamCleanupOutbox_ThumbnailPhaseMarkedThenSkipped_RealPG' -count=1 -timeout 600s ./internal/grpc/
	@echo "Running real-engine ingest placement-claim ownership tests (Docker: same-cluster theft, reserve-vs-refresh, lapse, owner-fenced renew/release, cross-writer isolation)..."
	@cd api_control && go test -tags schema_verify -run '$(COMMODORE_INGEST_CLAIM_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/
	@echo "Running real-engine account email outbox tests (Docker: failed SMTP send retries to delivery, only the delivered link verifies, expired requests and rejected recipients abandon)..."
	@cd api_control && go test -tags schema_verify -run 'TestAccountEmailOutbox_.*_RealPG' -count=1 -timeout 600s ./internal/grpc/

# The standalone schema proof for iterating on schema work. verify-prepush runs all
# of it (Migration release state and Yugabyte stages), so a gate never runs both;
# test-go-test-scripts fails if this target gains work verify-prepush does not run.
verify-schema-migrations: verify-foghorn-test-selection verify-schema-migrations-core verify-schema-yugabyte


verify-backup-restore-postgres:
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-backup-restore-postgres requires a running Docker daemon"; exit 1; }
	@$(CONTRACT_GO_TEST) cli postgres/cli-backup-restore -tags schema_verify -run '^($(CLI_BACKUP_RESTORE_REALPG_TESTS))$$' -count=1 -timeout 600s ./pkg/provisioner/

verify-backup-restore-clickhouse:
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-backup-restore-clickhouse requires a running Docker daemon"; exit 1; }
	@$(CONTRACT_GO_TEST) cli clickhouse/cli-backup-restore -tags schema_verify -run '^($(CLI_BACKUP_RESTORE_REALCH_TESTS))$$' -count=1 -timeout 600s ./pkg/provisioner/

# Runs its own single-node engine listening on localhost, as the production commands address YSQL; the shared
# contract fixture advertises the container address instead.
verify-backup-restore-yugabyte:
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-backup-restore-yugabyte requires a running Docker daemon"; exit 1; }
	@env -u FRAMEWORKS_YUGABYTE_TEST_CONTAINER $(CONTRACT_GO_TEST) cli yugabyte/cli-backup-restore -tags schema_verify -run '^($(CLI_BACKUP_RESTORE_REALYB_TESTS))$$' -count=1 -timeout 900s ./pkg/provisioner/

# Migration release state contracts (the CI "Migration release state" job). Every
# contract is its own target: migration-contract/<label> runs MC_<label> (module,
# then go test arguments) through CONTRACT_GO_TEST with <label> as its coverage
# name, and each suite in MIGRATION_CONTRACT_SUITES is a make target. Each test
# process starts its own containers on random ports, so the targets run
# MIGRATION_CONTRACT_JOBS at a time; under a parent make's job server they share
# its slots instead. MIGRATION_CONTRACTS lists the longest contracts first, so the
# parallel run ends with short ones. A test belongs to one contract only
# (scripts/check-contract-test-overlap.py). The contracts share one PostgreSQL
# server (scripts/run-postgres-contract-fixture.sh) for the helpers that create a
# database per test on it instead of a container per test.
# MIGRATION_CONTRACTS_RUN picks a subset (CI shards it with migration-contract-shard).
MIGRATION_CONTRACT_JOBS ?= 4
MIGRATION_CONTRACTS = clickhouse/periscope-query-rpc clickhouse/periscope-metering-chain-ingest postgres/cli clickhouse/cli \
	postgres/purser-handlers postgres/foghorn-control postgres/purser-grpc postgres/foghorn-federation \
	postgres/foghorn-grpc postgres/cli-cmd postgres/commodore-ingest-claims postgres/commodore-query-catalog \
	clickhouse/periscope-ingest-writers clickhouse/periscope-domain-events clickhouse/periscope-ingest-batching \
	clickhouse/periscope-query clickhouse/viewer-serving-attribution clickhouse/periscope-metering-chain \
	clickhouse/periscope-runtime-totals postgres/purser-query-catalog postgres/purser-eur-ledger \
	postgres/purser-data-migration-dry-runs postgres/purser-presentment-grpc postgres/purser-domain-events \
	postgres/purser-handlers-domain-events postgres/purser-presentment-handlers postgres/navigator-query-catalog \
	postgres/navigator-store postgres/navigator-worker postgres/lookout-query-catalog postgres/lookout-incidents \
	postgres/lookout-delivery postgres/lookout-grpc postgres/lookout-platform-issues postgres/lookout-ownership \
	postgres/skipper-query-catalog postgres/skipper-conversations postgres/skipper-metering \
	postgres/skipper-reports postgres/skipper-social postgres/skipper-baselines postgres/skipper-pagecache \
	postgres/skipper-knowledge postgres/periscope-metering postgres/periscope-data-migration-dry-runs \
	postgres/domain-event-outbox postgres/session-lock postgres/bosun postgres/commodore-bootstrap \
	postgres/erasure-registry clickhouse/erasure-registry \
	postgres/commodore-field-encryption postgres/commodore-outboxes postgres/commodore-domain-events \
	postgres/commodore-operator-accounts postgres/commodore-stream-cleanup postgres/commodore-signing-keys \
	postgres/commodore-playback-policy postgres/commodore-playback-authority-backfills \
	postgres/commodore-data-migration-dry-runs postgres/commodore-artifact-intents \
	postgres/commodore-artifact-catalog postgres/commodore-media-retention postgres/commodore-pull-source-events \
	postgres/commodore-api-tokens postgres/commodore-native-auth postgres/commodore-auth-sessions \
	postgres/commodore-auth-session-backfill postgres/quartermaster-bootstrap postgres/quartermaster-query-catalog \
	postgres/quartermaster-data-migrations postgres/quartermaster-dns-entitlement-handoff \
	postgres/quartermaster-capabilities postgres/quartermaster-health-writes postgres/quartermaster-domain-events \
	postgres/foghorn-query-catalog postgres/foghorn-jobs postgres/foghorn-media-authority postgres/foghorn-tenant-erasure \
	postgres/foghorn-triggers postgres/foghorn-data-migration-dry-runs postgres/purser-stripe \
	postgres/purser-billing postgres/purser-tieraccess postgres/purser-verification postgres/purser-bootstrap \
	postgres/purser-tier-features postgres/purser-release-preflight postgres/commodore-malformed-ids \
	postgres/quartermaster-malformed-ids postgres/skipper-malformed-ids postgres/bosun-malformed-ids \
	postgres/lookout-malformed-ids postgres/navigator-malformed-ids
MIGRATION_CONTRACT_SUITES = verify-placement-db verify-network-observer-db verify-backup-restore-postgres verify-backup-restore-clickhouse \
	verify-datamigrate-schema test-purser-free-fallback test-purser-tier-downgrade
MIGRATION_CONTRACT_TARGETS = $(addprefix migration-contract/,$(MIGRATION_CONTRACTS)) $(MIGRATION_CONTRACT_SUITES)
MIGRATION_CONTRACTS_RUN ?= $(MIGRATION_CONTRACT_TARGETS)
MIGRATION_CONTRACT_PARALLEL = $(if $(filter --jobserver%,$(MAKEFLAGS)),,-j$(MIGRATION_CONTRACT_JOBS))
MC_postgres/cli = cli -tags schema_verify -run '$(SCHEMA_VERIFY_COMMON_TESTS)|$(SCHEMA_VERIFY_POSTGRES_TESTS)' -count=1 -timeout 1200s ./pkg/provisioner/
MC_postgres/cli-cmd = cli -tags schema_verify -run '^($(CLI_CMD_REALPG_TESTS))$$' -count=1 -timeout 600s ./cmd/
MC_clickhouse/cli = cli -tags schema_verify -run '$(SCHEMA_VERIFY_CLICKHOUSE_TESTS)' -count=1 -timeout 1200s ./pkg/provisioner/
MC_postgres/commodore-ingest-claims = api_control -tags schema_verify -run '$(COMMODORE_INGEST_CLAIM_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/
MC_postgres/commodore-query-catalog = api_control -tags schema_verify -run '$(COMMODORE_QUERY_CATALOG_REALPG_TESTS)' -count=1 -timeout 600s ./internal/database/commodoredb/
MC_clickhouse/periscope-ingest-writers = api_analytics_ingest -tags schema_verify -run 'TestEveryTypedWriterAppendsToCurrentClickHouse' -count=1 -timeout 600s ./internal/database/periscopeingestdb/
MC_clickhouse/periscope-metering-chain-ingest = api_analytics_ingest -tags schema_verify -run 'TestSourceFactProjectionAndLedgerReplay_RealClickHouse|TestMirroredRawTriggerProjectsOnce_RealClickHouse|TestStreamEndFromEitherProducerLandsOnce_RealClickHouse|TestStreamRuntimeLiveAndFinalShareOneSession_RealClickHouse|TestStreamRuntimeLiveBeforeStreamStartSharesOneSession_RealClickHouse|TestStreamRuntimeReconnectKeepsTheFirstSessionKey_RealClickHouse|TestStreamRuntimeFinalClearsStartKeyedLiveRows_RealClickHouse|TestStreamRuntimeRepeatedEndsConverge_RealClickHouse|TestStreamRuntimeNextSessionStartsAfterThePrevious_RealClickHouse|TestStreamRuntimeFinalClearsRowsKeyedByAReconnect_RealClickHouse|TestStreamRuntimeDelayedEndClearsLiveWindows_RealClickHouse|TestStreamRuntimeStaleFinalChunkStaysRetracted_RealClickHouse|TestStreamRuntimeSchedulerSkipsEndedSessions_RealClickHouse|TestStreamRuntimeLiveRowsOfPulledSource_RealClickHouse|TestStreamRuntimeCorrectionRestoresThePreviousSession_RealClickHouse|TestStreamRuntimeReadLimits_RealClickHouse|TestStreamRuntimeChunkReadsTheCurrentFinal_RealClickHouse|TestStreamRuntimeRetractsFromTheOldestPossibleFinal_RealClickHouse|TestStreamRuntimeKeepsRowsOfOlderFinalSharingTheKey_RealClickHouse|TestEndedLiveSessionLimits_RealClickHouse|TestStreamRuntimeReadsStayBounded_RealClickHouse|TestStreamRuntimeRollupsFollowCorrectedSession_RealClickHouse|TestEndEventIDSQLMatchesGo_RealClickHouse|TestLedgerKeepsNewerSourceStateWhenStaleChunkLandsLast_RealClickHouse|TestAPIUsageLedgerKeepsNewestSourceStateWhenStaleChunkLandsLast_RealClickHouse|TestLedgerCatchupStaysVisibleToEveryLedgerReader_RealClickHouse|TestFinalFlushedAfterTheCursorPassedItsHandlingIsStillLedgered_RealClickHouse' -count=1 -timeout 900s ./internal/handlers/
MC_clickhouse/periscope-domain-events = api_analytics_ingest -tags schema_verify -run '$(PERISCOPE_DOMAIN_EVENTS_REALCH_TESTS)' -count=1 -timeout 600s ./internal/handlers/
MC_clickhouse/periscope-ingest-batching = api_analytics_ingest -tags schema_verify -run 'TestIngestConsumerBatchesClickHouseInserts_RealClickHouse' -count=1 -timeout 1200s ./cmd/periscope/
MC_clickhouse/periscope-query = api_analytics_query -tags schema_verify -run 'TestBillingCatalogExecutesAgainstCurrentClickHouse|TestRetainedViewerLifecycleStaysReservedAfterUpgrade_RealClickHouse|TestLongLivedViewerRetainsTrustedServingCluster_RealClickHouse' -count=1 -timeout 600s ./internal/database/periscopequerydb/
MC_clickhouse/viewer-serving-attribution = api_analytics_query -tags schema_verify -run 'TestViewerServingAttributionBackfillReplaysAndPreservesConflicts_RealClickHouse' -count=1 -timeout 600s ./internal/datamigrations/
MC_clickhouse/periscope-query-rpc = api_analytics_query -tags schema_verify -run 'TestHistoricalAndCurrentNodeMemoryHaveSameByteUnits_RealClickHouse|TestEveryRPCQuerySiteExecutesAgainstCurrentClickHouse|TestNetworkObservationsFromRollupsMatchRaw_RealClickHouse|TestNetworkObservationsReadSettledBucketsFromRollups_RealClickHouse|TestClusterWorkloadSeparatesStorageFlowStockAndScope_RealClickHouse|TestFederationSummaryPreservesOperatorHistoryWithoutDualRollupDuplicates_RealClickHouse|TestTenantDailyStatsIncludesRestreamEgressWithoutInventingViewers_RealClickHouse|TestStreamDailyAudienceUsesSessionEndDayAndExcludesEmptyGeo_RealClickHouse|TestDashboardRefreshPreservesBothPlanesAcrossOneSidedCorrections_RealClickHouse|TestStreamHealth5mUnknownHeightIsNotSD_RealClickHouse|TestRoutingEfficiencyWithoutMeasurements_RealClickHouse|TestStreamDailyAnalyticsOmitsTheZeroStream_RealClickHouse|TestRollupAveragesDoNotDependOnInsertBlocks_RealClickHouse|TestRebufferingTransitionsSpanInsertBlocks_RealClickHouse|TestRebufferingTransitionsStayOnOneNode_RealClickHouse|TestRebufferingTransitionsFollowEventOrder_RealClickHouse|TestRebufferingEndsWhenStreamEndsDry_RealClickHouse|TestRebufferingEdgeCursorsResumePaging_RealClickHouse|TestStreamRuntimeSummaryCountsLiveSessionOnce_RealClickHouse|TestStreamRuntimeSummaryIgnoresEndedSessionState_RealClickHouse|TestStreamRuntimeSummaryReadsLiveStreamsOnly_RealClickHouse|TestStreamRuntimeSummaryEndedSessionLimit_RealClickHouse|TestNetworkCapacityUsesOneFreshEligibleNodeSet_RealClickHouse|TestNetworkViewersFollowServingClusterAndFreshness_RealClickHouse|TestNetworkStreamsFollowStreamServingCluster_RealClickHouse|TestPublicNetworkSummaryAggregatesPublicClustersAcrossTenants_RealClickHouse|TestPublicNetworkSummaryDailyWindowUsesDailyRollups_RealClickHouse|TestPublicNetworkSummaryReadsOnlyItsWindow_RealClickHouse|TestPublicNetworkSummaryCountsASyncedArtifactOncePerTier_RealClickHouse|TestPublicNetworkSummaryOmitsATierWithoutAFreshSnapshot_RealClickHouse|TestPublicNetworkSummarySeriesOmitsStorageWithoutUsageRows_RealClickHouse|TestPublicNetworkSummaryCountsActiveAccounts_RealClickHouse|TestPublicNetworkSummaryCountsDailyActiveAccounts_RealClickHouse|TestPublicLiveBroadcastersCountDistinctAccounts_RealClickHouse' -count=1 -timeout 1200s ./internal/grpc/
MC_clickhouse/periscope-metering-chain = api_analytics_query -tags schema_verify -run 'TestCrossEngineMeteringReplayLateCorrectionAndFencing_RealEngines|TestAPIOnlyTenantIsMeteredBeforeTheAPILedgerProjectsIt_RealEngines|TestNewTenantCursorStartsAtItsFirstBillableFact_RealEngines' -count=1 -timeout 600s ./internal/handlers/
MC_clickhouse/periscope-runtime-totals = api_analytics_query -tags schema_verify -run '^($(PERISCOPE_RUNTIME_TOTALS_REALCH_TESTS))$$' -count=1 -timeout 600s ./internal/grpc/
MC_postgres/purser-handlers = api_billing -tags schema_verify -run '^($(PURSER_HANDLERS_REALPG_TESTS))$$' -count=1 -timeout 600s ./internal/handlers/
MC_postgres/purser-grpc = api_billing -tags schema_verify -run '$(PURSER_GRPC_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/
MC_postgres/purser-query-catalog = api_billing -tags schema_verify -run 'TestFinancialAuditReviewOccurrenceWindow_RealPG|TestVerificationReminderPageWalksTheSignUpWindow_RealPG|TestMarketplaceClusterPricingPagesWalkBothWays_RealPG|TestSettlementValuationQueueHasBoundedWork_RealPG|TestGeneratedQueryCatalogPrepares_RealPG|TestBillingEventOutboxPrunesDelivered_RealPG|TestFinancialAuditRetainsUndatedEvidence_RealPG|TestFinancialAuditSeeksBoundedUUIDPage_RealPG|TestFinancialAuditPaymentsHaveBoundedWork_RealPG' -count=1 -timeout 600s ./internal/database/purserdb/
MC_postgres/purser-eur-ledger = api_billing -tags schema_verify -run 'TestFXLookupReferenceAge_RealPG|TestFXSyncerFeedSelectionAndAgeGauge_RealPG|TestEURLedgerConversionDataMigration_RealPG|TestNativeSettlementExpandDoesNotRewriteLegacyEvidence_RealPG|TestProviderSettlementIdentityBackfill_RealPG|TestPaymentTenantBackfillIsBoundedAndRequiredBeforeValidation_RealPG|TestMoneyFXAndSettlementConstraints_RealPG|$(PURSER_EUR_LEDGER_GRPC_REALPG_TESTS)' -count=1 -timeout 600s ./internal/fx/ ./internal/datamigrations/ ./internal/grpc/
MC_postgres/purser-data-migration-dry-runs = api_billing -tags schema_verify -run '^TestEveryPurserDataMigrationDryRunIsReadOnly_RealPG$$' -count=1 -timeout 300s ./internal/datamigrations/
MC_postgres/purser-presentment-grpc = api_billing -tags schema_verify -run '$(PURSER_PRESENTMENT_GRPC_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/
MC_postgres/purser-domain-events = api_billing -tags schema_verify -run '$(PURSER_DOMAIN_EVENTS_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/
MC_postgres/purser-handlers-domain-events = api_billing -tags schema_verify -run '$(PURSER_HANDLERS_DOMAIN_EVENTS_REALPG_TESTS)' -count=1 -timeout 600s ./internal/handlers/
MC_postgres/purser-presentment-handlers = api_billing -tags schema_verify -run '$(PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS)' -count=1 -timeout 600s ./internal/handlers/
MC_postgres/navigator-query-catalog = api_dns -tags schema_verify -run '$(NAVIGATOR_QUERY_CATALOG_REALPG_TESTS)' -count=1 -timeout 600s ./internal/database/navigatordb/
MC_postgres/navigator-store = api_dns -tags schema_verify -run '$(NAVIGATOR_STORE_REALPG_TESTS)' -count=1 -timeout 600s ./internal/store/
MC_postgres/navigator-worker = api_dns -tags schema_verify -run '$(NAVIGATOR_WORKER_REALPG_TESTS)' -count=1 -timeout 600s ./internal/worker/
MC_postgres/lookout-query-catalog = api_incidents -tags schema_verify -run 'TestGeneratedQueryCatalogPrepares_RealPG' -count=1 -timeout 600s ./internal/database/lookoutdb/
MC_postgres/lookout-incidents = api_incidents -tags schema_verify -run 'TestLookoutIngestStateMachine_RealPG|TestLookoutIncidentActions_RealPG|TestLookoutIncidentRescope_RealPG|TestLookoutOwnershipIngestRace_RealPG' -count=1 -timeout 600s ./internal/incidents/
MC_postgres/lookout-delivery = api_incidents -tags schema_verify -run '$(LOOKOUT_DELIVERY_REALPG_TESTS)' -count=1 -timeout 600s ./internal/notify/
MC_postgres/lookout-grpc = api_incidents -tags schema_verify -run 'TestLookoutGRPCAuthorization_RealPG' -count=1 -timeout 600s ./internal/grpcserver/
MC_postgres/lookout-platform-issues = api_incidents -tags schema_verify -run 'TestPlatformIssuePublication_RealPG' -count=1 -timeout 600s ./internal/platformissues/
MC_postgres/lookout-ownership = api_incidents -tags schema_verify -run 'TestLookoutClusterOwnershipEvent_RealPG|TestLookoutStartupOwnershipReconcile_RealPG|TestLookoutClusterCreatedOwnership_RealPG' -count=1 -timeout 600s ./internal/ownership/
MC_postgres/skipper-query-catalog = api_consultant -tags schema_verify -run 'TestGeneratedQueryCatalogPrepares_RealPG|TestCrawlJobCatalog_RealPG' -count=1 -timeout 600s ./internal/database/skipperdb/
MC_postgres/skipper-conversations = api_consultant -tags schema_verify -run 'TestConversationQueryPack_RealPG' -count=1 -timeout 600s ./internal/chat/
MC_postgres/skipper-metering = api_consultant -tags schema_verify -run 'TestUsagePublicationRepository_RealPG' -count=1 -timeout 600s ./internal/metering/
MC_postgres/skipper-reports = api_consultant -tags schema_verify -run 'TestReportRepository_RealPG' -count=1 -timeout 600s ./internal/heartbeat/
MC_postgres/skipper-social = api_consultant -tags schema_verify -run 'TestSocialPostRepository_RealPG' -count=1 -timeout 600s ./internal/social/
MC_postgres/skipper-baselines = api_consultant -tags schema_verify -run 'TestBaselineRepository_RealPG' -count=1 -timeout 600s ./internal/diagnostics/
MC_postgres/skipper-pagecache = api_consultant -tags schema_verify -run 'TestPageCacheRepository_RealPG' -count=1 -timeout 600s ./internal/knowledge/
MC_postgres/skipper-knowledge = api_consultant -tags schema_verify -run 'TestKnowledgeRepository_RealPG|TestReapAbandonedCrawlJobsUnblocksTheSitemap_RealPG|TestReapAbandonedCrawlJobsLeavesLiveCrawlsAlone_RealPG|TestReapAbandonedCrawlJobsLeavesSettledJobsAlone_RealPG' -count=1 -timeout 600s ./internal/knowledge/
MC_postgres/periscope-metering = api_analytics_query -tags schema_verify -run 'TestGeneratedQueryCatalogPrepares_RealPG|TestMeteringStateTransitions_RealPG' -count=1 -timeout 600s ./internal/database/meteringdb/
MC_postgres/periscope-data-migration-dry-runs = api_analytics_query -tags schema_verify -run '^TestEveryPeriscopeDataMigrationDryRunIsReadOnly_RealPG$$' -count=1 -timeout 600s ./internal/datamigrations/
MC_postgres/domain-event-outbox = pkg -tags schema_verify -run '$(DOMAIN_EVENT_OUTBOX_REALPG_TESTS)' -count=1 -timeout 600s ./events/outbox/
MC_postgres/session-lock = pkg -tags schema_verify -run '$(PKG_DATABASE_REALPG_TESTS)' -count=1 -timeout 600s ./database/
MC_postgres/erasure-registry = pkg -tags schema_verify -run '$(ERASURE_REGISTRY_REALPG_TESTS)' -count=1 -timeout 600s ./erasure/
MC_clickhouse/erasure-registry = pkg -tags schema_verify -run '$(ERASURE_REGISTRY_REALCH_TESTS)' -count=1 -timeout 600s ./erasure/
MC_postgres/bosun = api_webhooks -tags schema_verify -run '$(BOSUN_REALPG_TESTS)' -count=1 -timeout 900s ./internal/...
MC_postgres/commodore-bootstrap = api_control -tags schema_verify -run 'TestBootstrapAccountsRepository_RealPG|TestBootstrapPullStreamsRepository_RealPG|TestBootstrapMistNativeRepository_RealPG' -count=1 -timeout 600s ./internal/bootstrap/
MC_postgres/commodore-field-encryption = api_control -tags schema_verify -run 'TestFieldEncryptionKeysetSweepAndVerify_RealPG' -count=1 -timeout 600s ./internal/datamigrations/
MC_postgres/commodore-outboxes = api_control -tags schema_verify -run 'TestDurableOutboxRepositories_RealPG' -count=1 -timeout 600s ./internal/grpc/
MC_postgres/commodore-domain-events = api_control -tags schema_verify -run '$(COMMODORE_DOMAIN_EVENTS_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/
MC_postgres/commodore-operator-accounts = api_control -tags schema_verify -run '$(COMMODORE_ACCOUNT_LIFECYCLE_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/
MC_postgres/commodore-stream-cleanup = api_control -tags schema_verify -run 'TestStreamCleanupOutboxLoop_DeliveryOutageConverges_RealPG|TestStreamThumbnailCleanup_DispatchesEveryOwningCell_RealPG|TestStreamThumbnailCleanup_HangingCellDoesNotStarveSiblings_RealPG|TestRecordStreamActiveCluster_ServiceOnly_DoesNotTouchServingSet_RealPG|TestRegisterStreamThumbnailServingCell_FencesOnDeletion_RealPG|TestRegisterVsDeleteStream_Linearizes_RealPG|TestStreamCleanupOutbox_ThumbnailPhaseMarkedThenSkipped_RealPG|TestDeleteStream_RoutesToEveryServingCell_RealPG|TestClaimStreamCleanupOutboxBatch_TenantFencedLease_RealPG' -count=1 -timeout 600s ./internal/grpc/
MC_postgres/commodore-signing-keys = api_control -tags schema_verify -run 'TestSigningKeyRepository_RealPG' -count=1 -timeout 600s ./internal/grpc/
MC_postgres/commodore-playback-policy = api_control -tags schema_verify -run '^(TestPlaybackPolicyRepository_RealPG|TestRecordingPolicySnapshot_RealPG|TestRecordingPolicyConcurrentChanges_RealPG)$$' -count=1 -timeout 900s ./internal/grpc/
MC_postgres/commodore-playback-authority-backfills = api_control -tags schema_verify -run '^(TestDVRPlaybackAuthorityBackfillKeepsReadyRecordings_RealPG|TestChapterPlaybackAuthorityBackfillKeepsOrphanedChaptersClosed_RealPG)$$' -count=1 -timeout 300s ./internal/datamigrations/
MC_postgres/commodore-data-migration-dry-runs = api_control -tags schema_verify -run '^TestEveryCommodoreDataMigrationDryRunIsReadOnly_RealPG$$' -count=1 -timeout 300s ./internal/datamigrations/
MC_postgres/commodore-artifact-intents = api_control -tags schema_verify -run 'TestArtifactCreationIntentRepository_RealPG' -count=1 -timeout 600s ./internal/grpc/
MC_postgres/commodore-artifact-catalog = api_control -tags schema_verify -run 'TestUpdateArtifactCatalogSnapshot_ServingClusterEqualRevisionRepair_RealPG' -count=1 -timeout 600s ./internal/grpc/
MC_postgres/commodore-media-retention = api_control -tags schema_verify -run 'TestMediaRetentionRepository_RealPG|TestGetClipCatalogLifecycle_RealPG|TestAssetsCreatedWithoutBillingAreSettledLater_RealPG|TestClipExpiresOnTheRequestedDate_RealPG|TestMediaRetentionAnswers_RealPG|TestRestoreExpiredRecording_RealPG|TestRestoreExpiredMediaRefusals_RealPG|TestRestoreExpiredClipAndUpload_RealPG|TestRetentionSweepAppliesTheCustomersChoice_RealPG|TestSnapshotShortOfTheChoiceReopensTheSweep_RealPG|TestRetentionSweepPassesAnUnreachableCell_RealPG|TestRetentionSweepLeavesAClosedAccount_RealPG|TestRestoreRefusesAClosedAccount_RealPG' -count=1 -timeout 600s ./internal/grpc/
MC_postgres/commodore-pull-source-events = api_control -tags schema_verify -run 'TestPullSourceEventRepository_RealPG' -count=1 -timeout 600s ./internal/grpc/
MC_postgres/commodore-api-tokens = api_control -tags schema_verify -run 'TestAPITokenRepository_RealPG' -count=1 -timeout 600s ./internal/grpc/
MC_postgres/commodore-native-auth = api_control -tags schema_verify -run 'TestNativeAuthorizationRepository_RealPG|TestDeviceAuthorizationKeepsRequestMetadata_RealPG|TestAuthorizationCodeKeepsApprovedMetadata_RealPG' -count=1 -timeout 600s ./internal/grpc/
MC_postgres/commodore-auth-sessions = api_control -tags schema_verify -run '^TestAuthSessionLifecycle_RealPG$$|^TestPasswordLoginCannotCrossPasswordReset_RealPG$$|^TestPasswordResetDrainsOldRefreshRotation_RealPG$$|^TestPasswordChangePreservesCurrentSession_RealPG$$|^TestLinkEmailPreservesCurrentSession_RealPG$$|^TestAuthCodeRetention_RealPG$$|^TestSessionRetention_RealPG$$|^TestAuthSessionRevocationClock_RealPG$$|^TestSessionSecurityEmail_RealPG$$|^TestAuthSessionCapBatches_RealPG$$|^TestLegacySessionAdoptionEnforcesCap_RealPG$$|^TestWalletSignInAuditContainsVerifiedWalletAndCoarseIP_RealPG$$|^TestSecurityWalletListFiltersCurrentTenant_RealPG$$' -count=1 -timeout 300s ./internal/grpc/
MC_postgres/commodore-auth-session-backfill = api_control -tags schema_verify -run '^TestAuthSessionBackfillNormalizesCaps_RealPG$$|^TestSessionCapSkipsExpiredHistoryDurably_RealPG$$|^TestAuthSessionBackfillUsesUTC_RealPG$$' -count=1 -timeout 300s ./internal/datamigrations/
MC_postgres/quartermaster-bootstrap = api_tenants -tags schema_verify -run 'TestBootstrap.*_RealPG|TestManifestRegistryRetiresOnlyOwnedScope_RealPG' -count=1 -timeout 600s ./internal/bootstrap/
MC_postgres/quartermaster-query-catalog = api_tenants -tags schema_verify -run 'TestServiceHealthLookupUsesOrderedIndex_RealPG|TestGeneratedQueryCatalogPrepares_RealPG|TestPeerDiscoveryCanonicalControlCells_RealPG|TestPeerDiscoveryAddressIsStableAcrossReplicaHeartbeats_RealPG|TestManualQueryAdapters_RealPG|TestConvertedRuntimeAdapters_RealPG|TestDNSEntitlementExpandPreservesPaidAliasesUntilObservation_RealPG|TestListTenantEffectiveAccessUsesCanonicalActiveGrantPredicate_RealPG|TestMediaPlacementInventory_RealPG|TestMediaCapacityConsent_RealPG|TestMediaAuthorityRefreshCoalescing_RealPG|TestListHealthyServiceNodesConsistentRead_RealPG|TestPrivateClusterControlCellFoghorns_RealPG|TestTenantControlRecipientsCanonicalizeWithoutAdmission_RealPG|TestClusterControlCellReassignment_RealPG|TestServiceEventOutboxScopeAndLeaseToken_RealPG|TestVisibleClusterGatewayPresence_RealPG|TestOutboxesPruneDelivered_RealPG|TestFoghornControlListenerSelectedByMarker_RealPG|TestReleaseTargetConditionalSave_RealPG|TestReleaseTargetUpdatedAtAdvances_RealPG|TestReleaseTargetConcurrentSaves_RealPG|TestSelfHostedReleaseTargetDefaults_RealPG|$(QUARTERMASTER_EDGE_UPDATES_REALPG_TESTS)' -count=1 -timeout 600s ./internal/database/quartermasterdb/
MC_postgres/quartermaster-data-migrations = api_tenants -tags schema_verify -run 'TestTenantDNSEntitlementsRunAndVerifyRealPG|TestNodeIdentityKeyGateUsesRemediationOwnershipRealPG|TestEveryQuartermasterDataMigrationDryRunIsReadOnly_RealPG' -count=1 -timeout 600s ./internal/datamigrations/
MC_postgres/quartermaster-dns-entitlement-handoff = api_tenants -tags schema_verify -run 'TestCompleteTenantDNSEntitlementHandoffRealPG|TestCapacityConsentManagement_RealPG|TestPrivateClusterOwnershipLimitSerializes_RealPG|TestServiceCatalogWritersConverge_RealPG|TestUpdateClusterFields_RealPG|TestPlatformOfficialChangeRefreshesAuthority_RealPG|TestEdgeEnrollmentAuthority_RealPG|TestNodeCapacityManagement_RealPG|TestClusterBandwidthLimitsRejected_RealPG|TestReleaseTargetTimeSurvivesTheMessage_RealPG|TestUnpauseOneClusterAtATime_RealPG' -count=1 -timeout 600s ./internal/grpc/
MC_postgres/quartermaster-capabilities = api_tenants -tags schema_verify -run '$(QUARTERMASTER_CAPABILITIES_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/
MC_postgres/quartermaster-health-writes = api_tenants -tags schema_verify -run '$(QUARTERMASTER_HEALTH_WRITES_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/
MC_postgres/quartermaster-domain-events = api_tenants -tags schema_verify -run '$(QUARTERMASTER_DOMAIN_EVENTS_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/
MC_postgres/foghorn-query-catalog = api_balancing -tags schema_verify -run '$(FOGHORN_QUERY_CATALOG_REALPG_TESTS)' -count=1 -timeout 600s ./internal/database/foghorndb/
MC_postgres/foghorn-control = api_balancing -tags schema_verify -run '$(FOGHORN_CONTROL_REALPG_TESTS)' -count=1 -timeout 600s ./internal/control/
MC_postgres/foghorn-grpc = api_balancing -tags schema_verify -run '$(FOGHORN_GRPC_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/
MC_postgres/foghorn-jobs = api_balancing -tags schema_verify -run '$(FOGHORN_JOBS_REALPG_TESTS)' -count=1 -timeout 600s ./internal/jobs/
MC_postgres/foghorn-federation = api_balancing -tags schema_verify -run '$(FOGHORN_FEDERATION_REALPG_TESTS)' -count=1 -timeout 600s ./internal/federation/
MC_postgres/foghorn-media-authority = api_balancing -tags schema_verify -run '$(FOGHORN_MEDIA_AUTHORITY_REALPG_TESTS)' -count=1 -timeout 600s ./internal/mediaauthority/
MC_postgres/foghorn-tenant-erasure = api_balancing -tags schema_verify -run '$(FOGHORN_TENANT_ERASURE_REALPG_TESTS)' -count=1 -timeout 600s ./internal/tenanterasure/
MC_postgres/foghorn-triggers = api_balancing -tags schema_verify -run '$(FOGHORN_TRIGGERS_REALPG_TESTS)' -count=1 -timeout 600s ./internal/triggers/
MC_postgres/foghorn-data-migration-dry-runs = api_balancing -tags schema_verify -run '^(TestEveryFoghornDataMigrationDryRunIsReadOnly|TestChapterRetentionBackfillTakesTheRecordingsRetention)_RealPG$$' -count=1 -timeout 300s ./internal/datamigrations/
MC_postgres/purser-stripe = api_billing -tags schema_verify -run 'TestStripeMeterEventRepository_RealPG' -count=1 -timeout 600s ./internal/stripe/
MC_postgres/purser-billing = api_billing -tags schema_verify -run 'TestLoadEffectiveTierPartialOverrides_RealPG|TestPlacementTariffSnapshot_RealPG|TestPlacementPriceBoundaries_RealPG|TestPlacementAllowanceUsage_RealPG' -count=1 -timeout 600s ./internal/billing/ ./internal/pricing/
MC_postgres/purser-tieraccess = api_billing -tags schema_verify -run 'TestTierAccessEligibilityQuery_RealPG|TestDNSEntitlementUpgradeCatalogAndSuspendedLookup_RealPG' -count=1 -timeout 600s ./internal/tieraccess/
MC_postgres/purser-verification = api_billing -tags schema_verify -run '^Test(VerifyByCardConcurrentSameCard|VerificationNeedsPaymentCommitmentOrGrant|ReturnedPaymentIsNoEvidenceButKeepsTheRow|VerificationReviewListsTierVerificationsWithoutEvidence|CardOfUnpaidPayAsYouGoTenantVerifiesNoOther|TenantVerificationClassificationVerifiesOnlyPayingTenants|PaymentsVerifyTenantInTheirOwnTransaction|TenantTrustLevelAgreesBeforeAndAfterClassification)_RealPG$$' -count=1 -timeout 600s ./internal/verification/ ./internal/datamigrations/
MC_postgres/purser-bootstrap = api_billing -tags schema_verify -run 'TestBootstrapPricingRepositories_RealPG|TestBootstrapCustomerBillingRepository_RealPG|TestBootstrapFreshDerivedGrantSetsAnEdgePrimaryBeforeInvalidation_RealPG|TestBootstrapDeclaredGrantIsIdempotent_RealPG|TestBootstrapGrantWithoutAssignedTierPreservesHistory_RealPG|TestBootstrapPendingExpiryIsPerTenantAndLiveDeclarationReplacesFallback_RealPG|TestBootstrapTierCatalogRepository_RealPG|TestTierStripeSyncRepository_RealPG' -count=1 -timeout 600s ./internal/bootstrap/
MC_postgres/purser-tier-features = api_billing -tags schema_verify -run '$(PURSER_TIER_FEATURES_REALPG_TESTS)' -count=1 -timeout 600s ./internal/bootstrap/
MC_postgres/purser-release-preflight = api_billing -tags schema_verify -run '^($(PURSER_RELEASE_PREFLIGHT_REALPG_TESTS))$$' -count=1 -timeout 600s ./internal/releasepreflight/
MC_postgres/commodore-malformed-ids = api_control -tags schema_verify -run '^($(COMMODORE_MALFORMED_IDS_REALPG_TESTS))$$' -count=1 -timeout 600s ./internal/grpc/
MC_postgres/quartermaster-malformed-ids = api_tenants -tags schema_verify -run '^($(QUARTERMASTER_MALFORMED_IDS_REALPG_TESTS))$$' -count=1 -timeout 600s ./internal/grpc/
MC_postgres/skipper-malformed-ids = api_consultant -tags schema_verify -run '^($(SKIPPER_MALFORMED_IDS_REALPG_TESTS))$$' -count=1 -timeout 600s ./internal/chat/
MC_postgres/bosun-malformed-ids = api_webhooks -tags schema_verify -run '^(TestBosunMalformedIDsStayOutOfPostgres_RealPG)$$' -count=1 -timeout 600s ./cmd/bosun/
MC_postgres/lookout-malformed-ids = api_incidents -tags schema_verify -run '^(TestLookoutMalformedIDsStayOutOfPostgres_RealPG)$$' -count=1 -timeout 600s ./cmd/lookout/
MC_postgres/navigator-malformed-ids = api_dns -tags schema_verify -run '^(TestNavigatorMalformedIDsStayOutOfPostgres_RealPG)$$' -count=1 -timeout 600s ./cmd/navigator/

# Not .PHONY: make skips the pattern-rule search for phony targets.
migration-contract/%:
	@$(if $(MC_$*),,$(error no contract MC_$* for $@))$(CURDIR)/scripts/run-labelled.sh $* env FRAMEWORKS_SCHEMA_VERIFY_FROM_TAG='$(SCHEMA_VERIFY_FROM_TAG)' \
		$(CONTRACT_GO_TEST) $(firstword $(MC_$*)) $* $(wordlist 2,$(words $(MC_$*)),$(MC_$*))

# Shard <i>/<n> of MIGRATION_CONTRACT_TARGETS is every n-th target from the i-th;
# MIGRATION_CONTRACTS lists the longest first, so each shard gets one of the n
# longest. migration-contract-shard SHARD=<i>/<n> prints one, and
# verify-schema-migrations-core-shard-<i>-of-<n> runs one (the CI matrix jobs).
MIGRATION_CONTRACT_SHARD_AWK = BEGIN { if (split(shard, s, "/") != 2 || s[1] < 1 || s[1] > s[2]) exit 2 } (NR - 1) % s[2] == s[1] - 1
migration-contract-shard-targets = $(or $(shell printf '%s\n' $(MIGRATION_CONTRACT_TARGETS) | awk -v shard='$(1)' '$(MIGRATION_CONTRACT_SHARD_AWK)'),$(error shard "$(1)" selects no migration contract; use <i>/<n> with 1 <= i <= n))
MIGRATION_CONTRACT_SHARD_RUN = $(call migration-contract-shard-targets,$(subst -of-,/,$*))
.PHONY: migration-contract-shard
migration-contract-shard:
	@printf '%s\n' $(call migration-contract-shard-targets,$(SHARD))

verify-schema-migrations-core-shard-%:
	@$(MAKE) --no-print-directory verify-schema-migrations-core MIGRATION_CONTRACTS_RUN='$(MIGRATION_CONTRACT_SHARD_RUN)'

verify-schema-migrations-core: verify-foghorn-test-selection
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-schema-migrations requires a running Docker daemon"; exit 1; }
	@$(CURDIR)/scripts/run-postgres-contract-fixture.sh $(MAKE) --no-print-directory -k $(MIGRATION_CONTRACT_PARALLEL) $(MIGRATION_CONTRACTS_RUN)

# Granular subsets of the suite above, for iterating on one engine without the full run.
verify-navigator-db: verify-foghorn-test-selection
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-navigator-db requires a running Docker daemon"; exit 1; }
	@echo "Verifying Navigator's generated query catalog and store behavior on PostgreSQL and YugabyteDB (Docker)..."
	@$(CONTRACT_GO_TEST) api_dns postgres/navigator-query-catalog -tags schema_verify -run '$(NAVIGATOR_QUERY_CATALOG_REALPG_TESTS)' -count=1 -timeout 600s ./internal/database/navigatordb/
	@$(CONTRACT_GO_TEST) api_dns postgres/navigator-store -tags schema_verify -run '$(NAVIGATOR_STORE_REALPG_TESTS)' -count=1 -timeout 600s ./internal/store/
	@$(CONTRACT_GO_TEST) api_dns postgres/navigator-worker -tags schema_verify -run '$(NAVIGATOR_WORKER_REALPG_TESTS)' -count=1 -timeout 600s ./internal/worker/
	@$(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory -k -j1 verify-yugabyte-navigator-contracts verify-yugabyte-distributed-navigator

verify-lookout-db:
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-lookout-db requires a running Docker daemon"; exit 1; }
	@echo "Verifying Lookout's incident state machine and delivery outbox on PostgreSQL (Docker)..."
	@$(CONTRACT_GO_TEST) api_incidents postgres/lookout-query-catalog -tags schema_verify -run 'TestGeneratedQueryCatalogPrepares_RealPG' -count=1 -timeout 600s ./internal/database/lookoutdb/
	@$(CONTRACT_GO_TEST) api_incidents postgres/lookout-incidents -tags schema_verify -run 'TestLookoutIngestStateMachine_RealPG|TestLookoutIncidentActions_RealPG|TestLookoutIncidentRescope_RealPG|TestLookoutOwnershipIngestRace_RealPG' -count=1 -timeout 600s ./internal/incidents/
	@$(CONTRACT_GO_TEST) api_incidents postgres/lookout-delivery -tags schema_verify -run '$(LOOKOUT_DELIVERY_REALPG_TESTS)' -count=1 -timeout 600s ./internal/notify/
	@$(CONTRACT_GO_TEST) api_incidents postgres/lookout-grpc -tags schema_verify -run 'TestLookoutGRPCAuthorization_RealPG' -count=1 -timeout 600s ./internal/grpcserver/
	@$(CONTRACT_GO_TEST) api_incidents postgres/lookout-ownership -tags schema_verify -run 'TestLookoutClusterOwnershipEvent_RealPG|TestLookoutStartupOwnershipReconcile_RealPG|TestLookoutClusterCreatedOwnership_RealPG' -count=1 -timeout 600s ./internal/ownership/
	@$(CONTRACT_GO_TEST) api_incidents postgres/lookout-platform-issues -tags schema_verify -run 'TestPlatformIssuePublication_RealPG' -count=1 -timeout 600s ./internal/platformissues/

verify-bosun-db:
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-bosun-db requires a running Docker daemon"; exit 1; }
	@echo "Verifying Bosun's webhook ledger, delivery leases, and Kafka offset ordering on PostgreSQL (Docker)..."
	@$(CONTRACT_GO_TEST) api_webhooks postgres/bosun -tags schema_verify -run '$(BOSUN_REALPG_TESTS)' -count=1 -timeout 900s ./internal/...

verify-skipper-db:
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-skipper-db requires a running Docker daemon"; exit 1; }
	@echo "Verifying Skipper's converted repositories on PostgreSQL (Docker)..."
	@$(CONTRACT_GO_TEST) api_consultant postgres/skipper-query-catalog -tags schema_verify -run 'TestGeneratedQueryCatalogPrepares_RealPG|TestCrawlJobCatalog_RealPG' -count=1 -timeout 600s ./internal/database/skipperdb/
	@$(CONTRACT_GO_TEST) api_consultant postgres/skipper-conversations -tags schema_verify -run 'TestConversationQueryPack_RealPG' -count=1 -timeout 600s ./internal/chat/
	@$(CONTRACT_GO_TEST) api_consultant postgres/skipper-metering -tags schema_verify -run 'TestUsagePublicationRepository_RealPG' -count=1 -timeout 600s ./internal/metering/
	@$(CONTRACT_GO_TEST) api_consultant postgres/skipper-reports -tags schema_verify -run 'TestReportRepository_RealPG' -count=1 -timeout 600s ./internal/heartbeat/
	@$(CONTRACT_GO_TEST) api_consultant postgres/skipper-social -tags schema_verify -run 'TestSocialPostRepository_RealPG' -count=1 -timeout 600s ./internal/social/
	@$(CONTRACT_GO_TEST) api_consultant postgres/skipper-baselines -tags schema_verify -run 'TestBaselineRepository_RealPG' -count=1 -timeout 600s ./internal/diagnostics/
	@$(CONTRACT_GO_TEST) api_consultant postgres/skipper-pagecache -tags schema_verify -run 'TestPageCacheRepository_RealPG' -count=1 -timeout 600s ./internal/knowledge/
	@$(CONTRACT_GO_TEST) api_consultant postgres/skipper-knowledge -tags schema_verify -run 'TestKnowledgeRepository_RealPG|TestReapAbandonedCrawlJobsUnblocksTheSitemap_RealPG|TestReapAbandonedCrawlJobsLeavesLiveCrawlsAlone_RealPG|TestReapAbandonedCrawlJobsLeavesSettledJobsAlone_RealPG' -count=1 -timeout 600s ./internal/knowledge/

verify-periscope-metering-db:
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-periscope-metering-db requires a running Docker daemon"; exit 1; }
	@echo "Verifying Periscope Metering's generated PostgreSQL catalog and state transitions (Docker)..."
	@$(CONTRACT_GO_TEST) api_analytics_query postgres/periscope-metering -tags schema_verify -run 'TestGeneratedQueryCatalogPrepares_RealPG|TestMeteringStateTransitions_RealPG' -count=1 -timeout 600s ./internal/database/meteringdb/
	@$(CONTRACT_GO_TEST) api_analytics_query postgres/periscope-data-migration-dry-runs -tags schema_verify -run '^TestEveryPeriscopeDataMigrationDryRunIsReadOnly_RealPG$$' -count=1 -timeout 600s ./internal/datamigrations/

verify-periscope-ingest-db:
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-periscope-ingest-db requires a running Docker daemon"; exit 1; }
	@echo "Verifying every Periscope Ingest typed writer and the domain event projections against current ClickHouse (Docker)..."
	@$(CONTRACT_GO_TEST) api_analytics_ingest clickhouse/periscope-ingest-writers -tags schema_verify -run 'TestEveryTypedWriterAppendsToCurrentClickHouse' -count=1 -timeout 600s ./internal/database/periscopeingestdb/
	@$(CONTRACT_GO_TEST) api_analytics_ingest clickhouse/periscope-domain-events -tags schema_verify -run '$(PERISCOPE_DOMAIN_EVENTS_REALCH_TESTS)' -count=1 -timeout 600s ./internal/handlers/
	@$(CONTRACT_GO_TEST) api_analytics_ingest clickhouse/periscope-ingest-batching -tags schema_verify -run 'TestIngestConsumerBatchesClickHouseInserts_RealClickHouse' -count=1 -timeout 1200s ./cmd/periscope/

verify-periscope-query-db:
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-periscope-query-db requires a running Docker daemon"; exit 1; }
	@echo "Verifying Periscope Query's service-owned ClickHouse catalog (Docker)..."
	@$(CONTRACT_GO_TEST) api_analytics_query clickhouse/periscope-query -tags schema_verify -run 'TestBillingCatalogExecutesAgainstCurrentClickHouse|TestRetainedViewerLifecycleStaysReservedAfterUpgrade_RealClickHouse|TestLongLivedViewerRetainsTrustedServingCluster_RealClickHouse' -count=1 -timeout 600s ./internal/database/periscopequerydb/
	@$(CONTRACT_GO_TEST) api_analytics_query clickhouse/viewer-serving-attribution -tags schema_verify -run 'TestViewerServingAttributionBackfillReplaysAndPreservesConflicts_RealClickHouse' -count=1 -timeout 600s ./internal/datamigrations/
	@$(CONTRACT_GO_TEST) api_analytics_query clickhouse/periscope-query-rpc -tags schema_verify -run 'TestHistoricalAndCurrentNodeMemoryHaveSameByteUnits_RealClickHouse|TestEveryRPCQuerySiteExecutesAgainstCurrentClickHouse|TestNetworkObservationsFromRollupsMatchRaw_RealClickHouse|TestNetworkObservationsReadSettledBucketsFromRollups_RealClickHouse|TestClusterWorkloadSeparatesStorageFlowStockAndScope_RealClickHouse|TestFederationSummaryPreservesOperatorHistoryWithoutDualRollupDuplicates_RealClickHouse|TestTenantDailyStatsIncludesRestreamEgressWithoutInventingViewers_RealClickHouse|TestStreamDailyAudienceUsesSessionEndDayAndExcludesEmptyGeo_RealClickHouse|TestDashboardRefreshPreservesBothPlanesAcrossOneSidedCorrections_RealClickHouse|TestStreamHealth5mUnknownHeightIsNotSD_RealClickHouse|TestRoutingEfficiencyWithoutMeasurements_RealClickHouse|TestStreamDailyAnalyticsOmitsTheZeroStream_RealClickHouse|TestRollupAveragesDoNotDependOnInsertBlocks_RealClickHouse|TestRebufferingTransitionsSpanInsertBlocks_RealClickHouse|TestRebufferingTransitionsStayOnOneNode_RealClickHouse|TestRebufferingTransitionsFollowEventOrder_RealClickHouse|TestRebufferingEndsWhenStreamEndsDry_RealClickHouse|TestRebufferingEdgeCursorsResumePaging_RealClickHouse|TestStreamRuntimeSummaryCountsLiveSessionOnce_RealClickHouse|TestStreamRuntimeSummaryIgnoresEndedSessionState_RealClickHouse|TestStreamRuntimeSummaryReadsLiveStreamsOnly_RealClickHouse|TestStreamRuntimeSummaryEndedSessionLimit_RealClickHouse|TestNetworkCapacityUsesOneFreshEligibleNodeSet_RealClickHouse|TestNetworkViewersFollowServingClusterAndFreshness_RealClickHouse|TestNetworkStreamsFollowStreamServingCluster_RealClickHouse|TestPublicNetworkSummaryAggregatesPublicClustersAcrossTenants_RealClickHouse|TestPublicNetworkSummaryDailyWindowUsesDailyRollups_RealClickHouse|TestPublicNetworkSummaryReadsOnlyItsWindow_RealClickHouse|TestPublicNetworkSummaryCountsASyncedArtifactOncePerTier_RealClickHouse|TestPublicNetworkSummaryOmitsATierWithoutAFreshSnapshot_RealClickHouse|TestPublicNetworkSummarySeriesOmitsStorageWithoutUsageRows_RealClickHouse|TestPublicNetworkSummaryCountsActiveAccounts_RealClickHouse|TestPublicNetworkSummaryCountsDailyActiveAccounts_RealClickHouse|TestPublicLiveBroadcastersCountDistinctAccounts_RealClickHouse' -count=1 -timeout 1200s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_analytics_query clickhouse/periscope-runtime-totals -tags schema_verify -run '^($(PERISCOPE_RUNTIME_TOTALS_REALCH_TESTS))$$' -count=1 -timeout 600s ./internal/grpc/

verify-periscope-metering-chain:
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-periscope-metering-chain requires a running Docker daemon"; exit 1; }
	@echo "Verifying the source-fact, final-fact, ledger, billing, cursor, and reservation chain on real ClickHouse/PostgreSQL (Docker)..."
	@$(CONTRACT_GO_TEST) api_analytics_ingest clickhouse/periscope-metering-chain-ingest -tags schema_verify -run 'TestSourceFactProjectionAndLedgerReplay_RealClickHouse|TestMirroredRawTriggerProjectsOnce_RealClickHouse|TestStreamEndFromEitherProducerLandsOnce_RealClickHouse|TestStreamRuntimeLiveAndFinalShareOneSession_RealClickHouse|TestStreamRuntimeLiveBeforeStreamStartSharesOneSession_RealClickHouse|TestStreamRuntimeReconnectKeepsTheFirstSessionKey_RealClickHouse|TestStreamRuntimeFinalClearsStartKeyedLiveRows_RealClickHouse|TestStreamRuntimeRepeatedEndsConverge_RealClickHouse|TestStreamRuntimeNextSessionStartsAfterThePrevious_RealClickHouse|TestStreamRuntimeFinalClearsRowsKeyedByAReconnect_RealClickHouse|TestStreamRuntimeDelayedEndClearsLiveWindows_RealClickHouse|TestStreamRuntimeStaleFinalChunkStaysRetracted_RealClickHouse|TestStreamRuntimeSchedulerSkipsEndedSessions_RealClickHouse|TestStreamRuntimeLiveRowsOfPulledSource_RealClickHouse|TestStreamRuntimeCorrectionRestoresThePreviousSession_RealClickHouse|TestStreamRuntimeReadLimits_RealClickHouse|TestStreamRuntimeChunkReadsTheCurrentFinal_RealClickHouse|TestStreamRuntimeRetractsFromTheOldestPossibleFinal_RealClickHouse|TestStreamRuntimeKeepsRowsOfOlderFinalSharingTheKey_RealClickHouse|TestEndedLiveSessionLimits_RealClickHouse|TestStreamRuntimeReadsStayBounded_RealClickHouse|TestStreamRuntimeRollupsFollowCorrectedSession_RealClickHouse|TestEndEventIDSQLMatchesGo_RealClickHouse|TestLedgerKeepsNewerSourceStateWhenStaleChunkLandsLast_RealClickHouse|TestAPIUsageLedgerKeepsNewestSourceStateWhenStaleChunkLandsLast_RealClickHouse|TestLedgerCatchupStaysVisibleToEveryLedgerReader_RealClickHouse|TestFinalFlushedAfterTheCursorPassedItsHandlingIsStillLedgered_RealClickHouse' -count=1 -timeout 900s ./internal/handlers/
	@$(CONTRACT_GO_TEST) api_analytics_query clickhouse/periscope-metering-chain -tags schema_verify -run 'TestCrossEngineMeteringReplayLateCorrectionAndFencing_RealEngines|TestAPIOnlyTenantIsMeteredBeforeTheAPILedgerProjectsIt_RealEngines|TestNewTenantCursorStartsAtItsFirstBillableFact_RealEngines' -count=1 -timeout 600s ./internal/handlers/
	@$(CONTRACT_GO_TEST) api_billing postgres/periscope-metering-v2-compat -tags schema_verify -run 'TestV3UsageRowsRemainImmutableOnConflictingReplay_RealPG|TestV2UsageEnvelopePersistsIdempotentlyOnV3Schema_RealPG|TestV2ProviderReplayAdoptsBackfilledEmptyDimensions_RealPG|TestMeteringSourceRegionRemainsAuthoritative_RealPG|TestPrepaidUsageSettlementMatchesAppliedBalanceTransactions_RealPG' -count=1 -timeout 600s ./internal/handlers/

verify-commodore-db:
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-commodore-db requires a running Docker daemon"; exit 1; }
	@echo "Verifying Commodore's converted repositories on PostgreSQL (Docker)..."
	@$(MAKE) --no-print-directory verify-placement-db
	@$(CONTRACT_GO_TEST) api_control postgres/commodore-bootstrap -tags schema_verify -run 'TestBootstrapAccountsRepository_RealPG|TestBootstrapPullStreamsRepository_RealPG|TestBootstrapMistNativeRepository_RealPG' -count=1 -timeout 600s ./internal/bootstrap/
	@$(CONTRACT_GO_TEST) api_control postgres/commodore-query-catalog -tags schema_verify -run '$(COMMODORE_QUERY_CATALOG_REALPG_TESTS)' -count=1 -timeout 600s ./internal/database/commodoredb/
	@$(CONTRACT_GO_TEST) api_control postgres/commodore-field-encryption -tags schema_verify -run 'TestFieldEncryptionKeysetSweepAndVerify_RealPG' -count=1 -timeout 600s ./internal/datamigrations/
	@$(CONTRACT_GO_TEST) api_control postgres/commodore-outboxes -tags schema_verify -run 'TestDurableOutboxRepositories_RealPG' -count=1 -timeout 600s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_control postgres/commodore-domain-events -tags schema_verify -run '$(COMMODORE_DOMAIN_EVENTS_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_control postgres/commodore-operator-accounts -tags schema_verify -run '$(COMMODORE_ACCOUNT_LIFECYCLE_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_control postgres/commodore-stream-cleanup -tags schema_verify -run 'TestStreamCleanupOutboxLoop_DeliveryOutageConverges_RealPG|TestStreamThumbnailCleanup_DispatchesEveryOwningCell_RealPG|TestStreamThumbnailCleanup_HangingCellDoesNotStarveSiblings_RealPG|TestRecordStreamActiveCluster_ServiceOnly_DoesNotTouchServingSet_RealPG|TestClearStreamActiveCluster_ReleasesManagedClaimAfterSoftDelete_RealPG|TestRegisterStreamThumbnailServingCell_FencesOnDeletion_RealPG|TestRegisterVsDeleteStream_Linearizes_RealPG|TestStreamCleanupOutbox_ThumbnailPhaseMarkedThenSkipped_RealPG|TestDeleteStream_RoutesToEveryServingCell_RealPG|TestClaimStreamCleanupOutboxBatch_TenantFencedLease_RealPG' -count=1 -timeout 600s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_control postgres/commodore-signing-keys -tags schema_verify -run 'TestSigningKeyRepository_RealPG' -count=1 -timeout 600s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_control postgres/commodore-playback-policy -tags schema_verify -run '^(TestPlaybackPolicyRepository_RealPG|TestRecordingPolicySnapshot_RealPG|TestRecordingPolicyConcurrentChanges_RealPG)$$' -count=1 -timeout 900s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_control postgres/commodore-playback-authority-backfills -tags schema_verify -run '^(TestDVRPlaybackAuthorityBackfillKeepsReadyRecordings_RealPG|TestChapterPlaybackAuthorityBackfillKeepsOrphanedChaptersClosed_RealPG)$$' -count=1 -timeout 300s ./internal/datamigrations/
	@$(CONTRACT_GO_TEST) api_control postgres/commodore-data-migration-dry-runs -tags schema_verify -run '^TestEveryCommodoreDataMigrationDryRunIsReadOnly_RealPG$$' -count=1 -timeout 300s ./internal/datamigrations/
	@$(CONTRACT_GO_TEST) api_control postgres/commodore-artifact-intents -tags schema_verify -run 'TestArtifactCreationIntentRepository_RealPG' -count=1 -timeout 600s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_control postgres/commodore-artifact-catalog -tags schema_verify -run 'TestUpdateArtifactCatalogSnapshot_ServingClusterEqualRevisionRepair_RealPG' -count=1 -timeout 600s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_control postgres/commodore-media-retention -tags schema_verify -run 'TestMediaRetentionRepository_RealPG|TestGetClipCatalogLifecycle_RealPG|TestAssetsCreatedWithoutBillingAreSettledLater_RealPG|TestClipExpiresOnTheRequestedDate_RealPG|TestMediaRetentionAnswers_RealPG|TestRestoreExpiredRecording_RealPG|TestRestoreExpiredMediaRefusals_RealPG|TestRestoreExpiredClipAndUpload_RealPG|TestRetentionSweepAppliesTheCustomersChoice_RealPG|TestSnapshotShortOfTheChoiceReopensTheSweep_RealPG|TestRetentionSweepPassesAnUnreachableCell_RealPG|TestRetentionSweepLeavesAClosedAccount_RealPG|TestRestoreRefusesAClosedAccount_RealPG' -count=1 -timeout 600s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_control postgres/commodore-pull-source-events -tags schema_verify -run 'TestPullSourceEventRepository_RealPG' -count=1 -timeout 600s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_control postgres/commodore-api-tokens -tags schema_verify -run 'TestAPITokenRepository_RealPG' -count=1 -timeout 600s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_control postgres/commodore-native-auth -tags schema_verify -run 'TestNativeAuthorizationRepository_RealPG|TestDeviceAuthorizationKeepsRequestMetadata_RealPG|TestAuthorizationCodeKeepsApprovedMetadata_RealPG' -count=1 -timeout 600s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_control postgres/commodore-auth-sessions -tags schema_verify -run '^TestWalletSignInAuditContainsVerifiedWalletAndCoarseIP_RealPG$$|^TestSecurityWalletListFiltersCurrentTenant_RealPG$$|^TestAuthorizationCodeKeepsApprovedMetadata_RealPG$$|^TestDeviceAuthorizationKeepsRequestMetadata_RealPG$$|^TestAuthSessionLifecycle_RealPG$$|^TestPasswordLoginCannotCrossPasswordReset_RealPG$$|^TestPasswordResetDrainsOldRefreshRotation_RealPG$$|^TestPasswordChangePreservesCurrentSession_RealPG$$|^TestLinkEmailPreservesCurrentSession_RealPG$$|^TestAuthCodeRetention_RealPG$$|^TestSessionRetention_RealPG$$|^TestAuthSessionRevocationClock_RealPG$$|^TestAuthSessionCapBatches_RealPG$$|^TestLegacySessionAdoptionEnforcesCap_RealPG$$|^TestSessionSecurityEmail_RealPG$$' -count=1 -timeout 300s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_control postgres/commodore-auth-session-backfill -tags schema_verify -run '^TestAuthSessionBackfillUsesUTC_RealPG$$|^TestAuthSessionBackfillNormalizesCaps_RealPG$$|^TestSessionCapSkipsExpiredHistoryDurably_RealPG$$' -count=1 -timeout 300s ./internal/datamigrations/

.PHONY: verify-auth-sessions verify-yugabyte-auth-sessions
verify-auth-sessions:
	@$(CONTRACT_GO_TEST) api_control postgres/commodore-auth-session-storage -tags schema_verify -run '^TestAuthSessionsSchema_RealPG$$|^TestGeneratedQueryCatalogPrepares_RealPG$$|^TestAuthSessionCapCandidateReadsStayBounded_RealPG$$' -count=1 -timeout 300s ./internal/database/commodoredb/
	@$(CONTRACT_GO_TEST) api_control postgres/commodore-auth-sessions -tags schema_verify -run '^TestWalletSignInAuditContainsVerifiedWalletAndCoarseIP_RealPG$$|^TestSecurityWalletListFiltersCurrentTenant_RealPG$$|^TestAuthorizationCodeKeepsApprovedMetadata_RealPG$$|^TestDeviceAuthorizationKeepsRequestMetadata_RealPG$$|^TestAuthSessionLifecycle_RealPG$$|^TestPasswordLoginCannotCrossPasswordReset_RealPG$$|^TestPasswordResetDrainsOldRefreshRotation_RealPG$$|^TestPasswordChangePreservesCurrentSession_RealPG$$|^TestLinkEmailPreservesCurrentSession_RealPG$$|^TestAuthCodeRetention_RealPG$$|^TestSessionRetention_RealPG$$|^TestAuthSessionRevocationClock_RealPG$$|^TestAuthSessionCapBatches_RealPG$$|^TestLegacySessionAdoptionEnforcesCap_RealPG$$|^TestSessionSecurityEmail_RealPG$$|^TestNativeAuthorizationRepository_RealPG$$|^TestDeviceAuthorizationKeepsRequestMetadata_RealPG$$' -count=1 -timeout 300s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_control postgres/commodore-auth-session-backfill -tags schema_verify -run '^TestAuthSessionBackfillUsesUTC_RealPG$$|^TestAuthSessionBackfillNormalizesCaps_RealPG$$|^TestSessionCapSkipsExpiredHistoryDurably_RealPG$$' -count=1 -timeout 300s ./internal/datamigrations/
	@$(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory verify-yugabyte-auth-sessions

verify-yugabyte-auth-sessions: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) api_control yugabyte/commodore-auth-session-storage -tags schema_verify -run '^TestAuthSessionsSchema_RealYugabyte$$|^TestGeneratedQueryCatalogPrepares_RealYugabyte$$' -count=1 -timeout 600s ./internal/database/commodoredb/
	@$(CONTRACT_GO_TEST) api_control yugabyte/commodore-auth-sessions -tags schema_verify -run '^TestWalletSignInAuditContainsVerifiedWalletAndCoarseIP_RealYugabyte$$|^TestSecurityWalletListFiltersCurrentTenant_RealYugabyte$$|^TestAuthorizationCodeKeepsApprovedMetadata_RealYugabyte$$|^TestDeviceAuthorizationKeepsRequestMetadata_RealYugabyte$$|^TestAuthSessionLifecycle_RealYugabyte$$|^TestPasswordLoginCannotCrossPasswordReset_RealYugabyte$$|^TestPasswordResetDrainsOldRefreshRotation_RealYugabyte$$|^TestPasswordChangePreservesCurrentSession_RealYugabyte$$|^TestLinkEmailPreservesCurrentSession_RealYugabyte$$|^TestAuthCodeRetention_RealYugabyte$$|^TestSessionRetention_RealYugabyte$$|^TestAuthSessionRevocationClock_RealYugabyte$$|^TestAuthSessionCapBatches_RealYugabyte$$|^TestLegacySessionAdoptionEnforcesCap_RealYugabyte$$|^TestSessionSecurityEmail_RealYugabyte$$' -count=1 -timeout 300s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_control yugabyte/commodore-auth-session-backfill -tags schema_verify -run '^TestAuthSessionBackfillUsesUTC_RealYugabyte$$|^TestAuthSessionBackfillNormalizesCaps_RealYugabyte$$|^TestSessionCapSkipsExpiredHistoryDurably_RealYugabyte$$' -count=1 -timeout 300s ./internal/datamigrations/

verify-quartermaster-db:
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-quartermaster-db requires a running Docker daemon"; exit 1; }
	@echo "Verifying Quartermaster's converted repositories on PostgreSQL (Docker)..."
	@$(CONTRACT_GO_TEST) api_tenants postgres/quartermaster-bootstrap -tags schema_verify -run 'TestBootstrap.*_RealPG|TestManifestRegistryRetiresOnlyOwnedScope_RealPG' -count=1 -timeout 600s ./internal/bootstrap/
	@$(CONTRACT_GO_TEST) api_tenants postgres/quartermaster-query-catalog -tags schema_verify -run 'TestServiceHealthLookupUsesOrderedIndex_RealPG|TestGeneratedQueryCatalogPrepares_RealPG|TestPeerDiscoveryCanonicalControlCells_RealPG|TestPeerDiscoveryAddressIsStableAcrossReplicaHeartbeats_RealPG|TestManualQueryAdapters_RealPG|TestConvertedRuntimeAdapters_RealPG|TestDNSEntitlementExpandPreservesPaidAliasesUntilObservation_RealPG|TestListTenantEffectiveAccessUsesCanonicalActiveGrantPredicate_RealPG|TestMediaPlacementInventory_RealPG|TestMediaCapacityConsent_RealPG|TestMediaAuthorityRefreshCoalescing_RealPG|TestListHealthyServiceNodesConsistentRead_RealPG|TestPrivateClusterControlCellFoghorns_RealPG|TestTenantControlRecipientsCanonicalizeWithoutAdmission_RealPG|TestClusterControlCellReassignment_RealPG|TestServiceEventOutboxScopeAndLeaseToken_RealPG|TestVisibleClusterGatewayPresence_RealPG|TestOutboxesPruneDelivered_RealPG|TestFoghornControlListenerSelectedByMarker_RealPG|TestReleaseTargetConditionalSave_RealPG|TestReleaseTargetUpdatedAtAdvances_RealPG|TestReleaseTargetConcurrentSaves_RealPG' -count=1 -timeout 600s ./internal/database/quartermasterdb/
	@$(CONTRACT_GO_TEST) api_tenants postgres/quartermaster-data-migrations -tags schema_verify -run 'TestTenantDNSEntitlementsRunAndVerifyRealPG|TestNodeIdentityKeyGateUsesRemediationOwnershipRealPG|TestEveryQuartermasterDataMigrationDryRunIsReadOnly_RealPG' -count=1 -timeout 600s ./internal/datamigrations/
	@$(CONTRACT_GO_TEST) api_tenants postgres/quartermaster-dns-entitlement-handoff -tags schema_verify -run 'TestCompleteTenantDNSEntitlementHandoffRealPG|TestCapacityConsentManagement_RealPG|TestPrivateClusterOwnershipLimitSerializes_RealPG|TestServiceCatalogWritersConverge_RealPG|TestUpdateClusterFields_RealPG|TestPlatformOfficialChangeRefreshesAuthority_RealPG|TestEdgeEnrollmentAuthority_RealPG|TestNodeCapacityManagement_RealPG|TestClusterBandwidthLimitsRejected_RealPG|TestReleaseTargetTimeSurvivesTheMessage_RealPG|TestUnpauseOneClusterAtATime_RealPG' -count=1 -timeout 600s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_tenants postgres/quartermaster-capabilities -tags schema_verify -run '$(QUARTERMASTER_CAPABILITIES_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_tenants postgres/quartermaster-health-writes -tags schema_verify -run '$(QUARTERMASTER_HEALTH_WRITES_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_tenants postgres/quartermaster-domain-events -tags schema_verify -run '$(QUARTERMASTER_DOMAIN_EVENTS_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/

verify-quartermaster-yugabyte-db:
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-quartermaster-yugabyte-db requires a running Docker daemon"; exit 1; }
	@echo "Verifying Quartermaster's converted repositories on Yugabyte (Docker)..."
	@$(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory -k -j1 verify-yugabyte-quartermaster-contracts verify-yugabyte-distributed-quartermaster

FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestPublisherRecoveryQueueAgeUsesEligibility_RealPG|TestPublisherAdmissionOperations_RealPG|TestPublisherRecoveryDispatch_RealPG|TestAbandonIngestAdmission_WrongPIDCannotRetireAcceptedExecution_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestVodOriginalRetentionAccountingAndDelete_RealPG|TestVodOriginalStampExcludesImportsFailuresAndOptOut_RealPG|TestVodOriginalStampWaitsForReleaseActivation_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestVodOriginalReadDoesNotBlockSync_RealPG|TestVodOriginalSurvivesSyncPublication_RealPG|TestColdStorageUsageKeepsFailedRecordingBytes_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestVodOriginalStorageOutageDoesNotRetryProcessing_RealPG|TestVodOriginalStampRejectsChangedSource_RealPG
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestPurgeIncludesRetainedVodOriginal_RealPG
COMMODORE_QUERY_CATALOG_REALPG_TESTS := $(COMMODORE_QUERY_CATALOG_REALPG_TESTS)|TestVodOriginalDownloadsShareTenantBurst_RealPG
COMMODORE_QUERY_CATALOG_REALYB_TESTS := $(COMMODORE_QUERY_CATALOG_REALYB_TESTS)|TestVodOriginalDownloadsShareTenantBurst_RealYugabyte
COMMODORE_INGEST_CLAIM_REALPG_TESTS := $(COMMODORE_INGEST_CLAIM_REALPG_TESTS)|TestStalledWorkersLeaveRequestsTheirConnections_RealPG
COMMODORE_INGEST_CLAIM_REALPG_TESTS := $(COMMODORE_INGEST_CLAIM_REALPG_TESTS)|TestPublisherLease_RealPG|TestEveryPushTargetReasonIsStored_RealPG|TestCanonicalEmail_RealPG|TestRegisterNotifiesTheOwnerOfAMailboxAlias_RealPG|TestEmailLinkRequestLimits_RealPG|TestRecoveryRequestOutbox_RealPG

.PHONY: verify-publisher-schema verify-publisher-schema-postgres verify-publisher-schema-yugabyte verify-publisher-schema-yugabyte-foghorn verify-publisher-schema-yugabyte-commodore
verify-publisher-schema: verify-publisher-schema-postgres verify-publisher-schema-yugabyte

verify-publisher-schema-postgres:
	@test -n "$(SCHEMA_VERIFY_FROM_TAG)" || { echo "ERROR: publisher schema verification requires a reachable shipped tag"; exit 1; }
	@FRAMEWORKS_SCHEMA_VERIFY_FROM_TAG='$(SCHEMA_VERIFY_FROM_TAG)' $(CONTRACT_GO_TEST) cli postgres/publisher-schema -tags schema_verify -run '^(TestPostgresTaggedBaselineUpgradeEqualsCurrent|TestPostgresServiceCapabilitiesExecute|TestPostgresServiceBaselinesApplyTwice|TestPostgresBaselineEqualsReplay)$$' -v -count=1 -timeout 1200s ./pkg/provisioner/

verify-publisher-schema-yugabyte: verify-publisher-schema-yugabyte-foghorn verify-publisher-schema-yugabyte-commodore

verify-publisher-schema-yugabyte-foghorn:
	@$(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory -k -j1 verify-schema-yugabyte-unit-foghorn-compat verify-schema-yugabyte-unit-foghorn-completion verify-schema-yugabyte-unit-foghorn-preflight

verify-publisher-schema-yugabyte-commodore:
	@$(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory -k -j1 verify-schema-yugabyte-unit-commodore-compat verify-schema-yugabyte-unit-commodore-completion verify-schema-yugabyte-unit-commodore-preflight

.PHONY: verify-publisher-lookups
.PHONY: verify-stream-finalization-cascade
verify-stream-finalization-cascade:
	@$(CONTRACT_GO_TEST) api_control postgres/stream-finalization-cascade -tags schema_verify -run '^TestStreamFinalizationCascadeBounded_RealPG$$' -v -count=1 -timeout 180s ./internal/database/commodoredb/
	@$(YUGABYTE_FIXTURE) $(CONTRACT_GO_TEST) api_control yugabyte/stream-finalization-cascade -tags schema_verify -run '^TestStreamFinalizationCascadeBounded_RealYugabyte$$' -v -count=1 -timeout 300s ./internal/database/commodoredb/

verify-publisher-lookups:
	@$(CONTRACT_GO_TEST) api_balancing postgres/publisher-lookups -tags schema_verify -run '^TestPublisherLookupPlansBounded_RealPG$$' -count=1 -timeout 180s ./internal/database/foghorndb/
	@$(YUGABYTE_FIXTURE) $(CONTRACT_GO_TEST) api_balancing yugabyte/publisher-lookups -tags schema_verify -run '^TestPublisherLookupPlansBounded_RealYugabyte$$' -count=1 -timeout 300s ./internal/database/foghorndb/

.PHONY: verify-publisher-admission verify-publisher-recovery
verify-publisher-recovery:
	@$(CONTRACT_GO_TEST) api_balancing postgres/publisher-recovery-plan -tags schema_verify -run '^TestPublisherRecoverySelectionSkipsActiveSessions_RealPG$$' -count=1 -timeout 180s ./internal/database/foghorndb/
	@$(YUGABYTE_FIXTURE) $(CONTRACT_GO_TEST) api_balancing yugabyte/publisher-recovery-plan -tags schema_verify -run '^TestPublisherRecoverySelectionSkipsActiveSessions_RealYugabyte$$' -count=1 -timeout 300s ./internal/database/foghorndb/

.PHONY: verify-publisher-push-target-confirmation
verify-publisher-push-target-confirmation:
	@$(CONTRACT_GO_TEST) api_balancing postgres/publisher-push-target-confirmation -tags schema_verify -run '^TestPublisherAdmissionOperations_RealPG$$/push-target_confirmation_and_replay$$' -v -count=1 -timeout 180s ./internal/control/
	@$(YUGABYTE_FIXTURE) $(CONTRACT_GO_TEST) api_balancing yugabyte/publisher-push-target-confirmation -tags schema_verify -run '^TestPublisherAdmissionOperations_RealYugabyte$$/push-target_confirmation_and_replay$$' -v -count=1 -timeout 300s ./internal/control/

verify-publisher-admission:
	@$(CONTRACT_GO_TEST) api_control postgres/publisher-lease -tags schema_verify -run '^TestPublisherLease_RealPG$$' -count=1 -timeout 180s ./internal/grpc/
	@$(YUGABYTE_FIXTURE) $(CONTRACT_GO_TEST) api_control yugabyte/publisher-lease -tags schema_verify -run '^TestPublisherLease_RealYugabyte$$' -count=1 -timeout 300s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_balancing postgres/publisher-admission -tags schema_verify -run '^(TestPublisherRecoveryQueueAgeUsesEligibility_RealPG|TestPublisherAdmissionOperations_RealPG|TestPublisherRecoveryDispatch_RealPG)$$' -count=1 -timeout 180s ./internal/control/
	@$(YUGABYTE_FIXTURE) $(CONTRACT_GO_TEST) api_balancing yugabyte/publisher-admission -tags schema_verify -run '^($(FOGHORN_CONTROL_REALYB_TESTS))$$' -count=1 -timeout 300s ./internal/control/

.PHONY: verify-single-stream-key-db verify-single-stream-key-yugabyte
verify-single-stream-key-db:
	@$(CONTRACT_GO_TEST) api_control postgres/primary-stream-key -tags schema_verify -run '^TestStreamKeysListCurrentPrimaryAfterRotation_RealPG$$' -count=1 -timeout 180s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_control postgres/primary-stream-key-queries -tags schema_verify -run '^TestGeneratedQueryCatalogPrepares_RealPG$$' -count=1 -timeout 180s ./internal/database/commodoredb/
	@$(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory verify-single-stream-key-yugabyte

verify-single-stream-key-yugabyte: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) api_control yugabyte/primary-stream-key -tags schema_verify -run '^TestStreamKeysListCurrentPrimaryAfterRotation_RealYugabyte$$' -count=1 -timeout 300s ./internal/grpc/

.PHONY: verify-pull-ingest-db verify-pull-ingest-yugabyte
verify-pull-ingest-db:
	@$(CONTRACT_GO_TEST) api_tenants postgres/pull-cluster-capability -tags schema_verify -run '^(TestUpdateClusterFields|TestPlatformOfficialChangeRefreshesAuthority)_RealPG$$' -count=1 -timeout 180s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_balancing postgres/pull-ingest -tags schema_verify -run '^(TestPullIngestSessions|TestPullAndPushShareTenantStreamCap|TestPullBufferPIDReuse)_RealPG$$' -count=1 -timeout 240s ./internal/control/
	@$(CONTRACT_GO_TEST) api_balancing postgres/pull-buffer-events -tags schema_verify -run '^TestStreamBufferPullMintsSessionEvents_RealPG$$' -count=1 -timeout 180s ./internal/triggers/
	@$(CONTRACT_GO_TEST) api_balancing postgres/pull-query-catalog -tags schema_verify -run '^TestFoghornGeneratedQueryCatalogPrepares_RealPG$$' -count=1 -timeout 180s ./internal/database/foghorndb/
	@$(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory verify-pull-ingest-yugabyte

verify-pull-ingest-yugabyte: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) api_tenants yugabyte/pull-cluster-capability -tags schema_verify -run '^TestUpdateClusterFields_RealYugabyte$$' -count=1 -timeout 240s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_balancing yugabyte/pull-ingest -tags schema_verify -run '^(TestPullIngestSessions|TestPullAndPushShareTenantStreamCap)_RealYugabyte$$' -count=1 -timeout 300s ./internal/control/

.PHONY: verify-chapter-retention-db
verify-chapter-retention-db:
	@$(CONTRACT_GO_TEST) api_balancing postgres/chapter-retention -tags schema_verify -run '^($(FOGHORN_CHAPTER_RETENTION_REALPG_TESTS))$$' -v -count=1 -timeout 300s ./internal/control/
	@$(CONTRACT_GO_TEST) api_balancing postgres/chapter-retention-backfill -tags schema_verify -run '^(TestEveryFoghornDataMigrationDryRunIsReadOnly|TestChapterRetentionBackfillTakesTheRecordingsRetention)_RealPG$$' -v -count=1 -timeout 300s ./internal/datamigrations/

.PHONY: verify-publisher-stop-db verify-publisher-stop-yugabyte
verify-publisher-stop-db:
	@$(CONTRACT_GO_TEST) api_control postgres/stream-delete-stop -tags schema_verify -run '^TestDeleteStream(WaitsForDurableIngestRevocation|RevocationFailureRollsBackDeletion)_RealPG$$' -count=1 -timeout 180s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_balancing postgres/publisher-claim-drain -tags schema_verify -run '^(TestRetiredClaimPersistsGenerationFencedDrain|TestPublisherDrainSurvivesReconnectAndLateAcknowledgement)_RealPG$$' -count=1 -timeout 180s ./internal/control/
	@$(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory verify-publisher-stop-yugabyte

verify-publisher-stop-yugabyte: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) api_control yugabyte/stream-delete-stop -tags schema_verify -run '^TestDeleteStream(WaitsForDurableIngestRevocation|RevocationFailureRollsBackDeletion)_RealYugabyte$$' -count=1 -timeout 300s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_balancing yugabyte/publisher-claim-drain -tags schema_verify -run '^TestPublisherClaimDrain_RealYugabyte$$' -count=1 -timeout 300s ./internal/control/

.PHONY: verify-ingest-admission-wan
verify-ingest-admission-wan:
	@$(CONTRACT_GO_TEST) api_balancing postgres/ingest-admission-wan -tags schema_verify -run '^TestPublisherAdmissionWAN_RealPG$$' -v -count=1 -timeout 180s ./internal/triggers/
	@$(YUGABYTE_FIXTURE) $(CONTRACT_GO_TEST) api_balancing yugabyte/ingest-admission-wan -tags schema_verify -run '^TestPublisherAdmissionWAN_RealYugabyte$$' -v -count=1 -timeout 300s ./internal/triggers/

verify-foghorn-db: verify-foghorn-test-selection
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-foghorn-db requires a running Docker daemon"; exit 1; }
	@echo "Verifying Foghorn's generated catalog and production-path repositories on PostgreSQL, plus catalog compatibility on Yugabyte (Docker)..."
	@$(CONTRACT_GO_TEST) api_balancing postgres/foghorn-query-catalog -tags schema_verify -run '$(FOGHORN_QUERY_CATALOG_REALPG_TESTS)' -count=1 -timeout 600s ./internal/database/foghorndb/
	@$(CONTRACT_GO_TEST) api_balancing postgres/foghorn-control -tags schema_verify -run '$(FOGHORN_CONTROL_REALPG_TESTS)' -count=1 -timeout 600s ./internal/control/
	@$(CONTRACT_GO_TEST) api_balancing postgres/foghorn-grpc -tags schema_verify -run '$(FOGHORN_GRPC_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_balancing postgres/foghorn-jobs -tags schema_verify -run '$(FOGHORN_JOBS_REALPG_TESTS)' -count=1 -timeout 600s ./internal/jobs/
	@$(CONTRACT_GO_TEST) api_balancing postgres/foghorn-federation -tags schema_verify -run '$(FOGHORN_FEDERATION_REALPG_TESTS)' -count=1 -timeout 600s ./internal/federation/
	@$(CONTRACT_GO_TEST) api_balancing postgres/foghorn-media-authority -tags schema_verify -run '$(FOGHORN_MEDIA_AUTHORITY_REALPG_TESTS)' -count=1 -timeout 600s ./internal/mediaauthority/
	@$(CONTRACT_GO_TEST) api_balancing postgres/foghorn-tenant-erasure -tags schema_verify -run '$(FOGHORN_TENANT_ERASURE_REALPG_TESTS)' -count=1 -timeout 600s ./internal/tenanterasure/
	@$(CONTRACT_GO_TEST) api_balancing postgres/foghorn-triggers -tags schema_verify -run '$(FOGHORN_TRIGGERS_REALPG_TESTS)' -count=1 -timeout 600s ./internal/triggers/
	@$(CONTRACT_GO_TEST) api_balancing postgres/foghorn-data-migration-dry-runs -tags schema_verify -run '^(TestEveryFoghornDataMigrationDryRunIsReadOnly|TestChapterRetentionBackfillTakesTheRecordingsRetention)_RealPG$$' -count=1 -timeout 300s ./internal/datamigrations/
	@$(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory -k -j1 verify-yugabyte-foghorn-contracts verify-yugabyte-distributed-foghorn

verify-foghorn-valkey: verify-foghorn-test-selection
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-foghorn-valkey requires a running Docker daemon"; exit 1; }
	@echo "Verifying Foghorn state, registry, federation, relay grants, and persistence on release-pinned Valkey (Docker)..."
	@$(CONTRACT_GO_TEST) pkg valkey/redis-client -tags schema_verify -run 'TestNewUniversalClientSingle_RealValkey|TestSentinelFailover_RealValkey|TestChangelogReplayAndGap_RealValkey|TestClusterRouting_RealValkey' -count=1 -timeout 600s ./redis/
	@$(CONTRACT_GO_TEST) api_balancing valkey/foghorn-state -tags schema_verify -run '$(FOGHORN_STATE_REALVALKEY_TESTS)' -count=1 -timeout 600s ./internal/state/
	@$(CONTRACT_GO_TEST) api_balancing valkey/foghorn-control -tags schema_verify -run '$(FOGHORN_CONTROL_REALVALKEY_TESTS)' -count=1 -timeout 600s ./internal/control/
	@$(CONTRACT_GO_TEST) api_balancing valkey/foghorn-federation -tags schema_verify -run '$(FOGHORN_FEDERATION_REALVALKEY_TESTS)' -count=1 -timeout 600s ./internal/federation/

verify-schema-postgres: verify-foghorn-test-selection test-purser-free-fallback test-purser-tier-downgrade
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-schema-postgres requires a running Docker daemon"; exit 1; }
	@echo "Verifying Postgres current baseline and tagged-release upgrade convergence (Docker)..."
	@FRAMEWORKS_SCHEMA_VERIFY_FROM_TAG='$(SCHEMA_VERIFY_FROM_TAG)' $(CONTRACT_GO_TEST) cli postgres/schema -tags schema_verify -run '$(SCHEMA_VERIFY_COMMON_TESTS)|$(SCHEMA_VERIFY_POSTGRES_TESTS)' -count=1 -timeout 1200s ./pkg/provisioner/
	@cd api_billing && go test -tags schema_verify -run '^($(PURSER_HANDLERS_REALPG_TESTS))$$' -count=1 -timeout 600s ./internal/handlers/
	@cd api_billing && go test -tags schema_verify -run '$(PURSER_GRPC_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/
	@cd api_billing && go test -tags schema_verify -run 'TestFinancialAuditReviewOccurrenceWindow_RealPG|TestVerificationReminderPageWalksTheSignUpWindow_RealPG|TestMarketplaceClusterPricingPagesWalkBothWays_RealPG|TestSettlementValuationQueueHasBoundedWork_RealPG|TestGeneratedQueryCatalogPrepares_RealPG|TestBillingEventOutboxPrunesDelivered_RealPG|TestFinancialAuditRetainsUndatedEvidence_RealPG|TestFinancialAuditSeeksBoundedUUIDPage_RealPG|TestFinancialAuditPaymentsHaveBoundedWork_RealPG' -count=1 -timeout 600s ./internal/database/purserdb/
	@cd api_billing && go test -tags schema_verify -run '$(PURSER_PRESENTMENT_GRPC_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/
	@cd api_billing && go test -tags schema_verify -run '$(PURSER_DOMAIN_EVENTS_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/
	@cd api_billing && go test -tags schema_verify -run '$(PURSER_HANDLERS_DOMAIN_EVENTS_REALPG_TESTS)' -count=1 -timeout 600s ./internal/handlers/
	@cd api_billing && go test -tags schema_verify -run '$(PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS)' -count=1 -timeout 600s ./internal/handlers/
	@cd api_dns && go test -tags schema_verify -run '$(NAVIGATOR_QUERY_CATALOG_REALPG_TESTS)' -count=1 -timeout 600s ./internal/database/navigatordb/
	@cd api_dns && go test -tags schema_verify -run '$(NAVIGATOR_STORE_REALPG_TESTS)' -count=1 -timeout 600s ./internal/store/
	@cd api_consultant && go test -tags schema_verify -run 'TestGeneratedQueryCatalogPrepares_RealPG|TestCrawlJobCatalog_RealPG' -count=1 -timeout 600s ./internal/database/skipperdb/
	@cd api_consultant && go test -tags schema_verify -run 'TestConversationQueryPack_RealPG' -count=1 -timeout 600s ./internal/chat/
	@cd api_consultant && go test -tags schema_verify -run 'TestUsagePublicationRepository_RealPG' -count=1 -timeout 600s ./internal/metering/
	@cd api_consultant && go test -tags schema_verify -run 'TestReportRepository_RealPG' -count=1 -timeout 600s ./internal/heartbeat/
	@cd api_consultant && go test -tags schema_verify -run 'TestSocialPostRepository_RealPG' -count=1 -timeout 600s ./internal/social/
	@cd api_consultant && go test -tags schema_verify -run 'TestBaselineRepository_RealPG' -count=1 -timeout 600s ./internal/diagnostics/
	@cd api_consultant && go test -tags schema_verify -run 'TestPageCacheRepository_RealPG' -count=1 -timeout 600s ./internal/knowledge/
	@cd api_consultant && go test -tags schema_verify -run 'TestKnowledgeRepository_RealPG|TestReapAbandonedCrawlJobsUnblocksTheSitemap_RealPG|TestReapAbandonedCrawlJobsLeavesLiveCrawlsAlone_RealPG|TestReapAbandonedCrawlJobsLeavesSettledJobsAlone_RealPG' -count=1 -timeout 600s ./internal/knowledge/
	@cd api_analytics_query && go test -tags schema_verify -run 'TestGeneratedQueryCatalogPrepares_RealPG|TestMeteringStateTransitions_RealPG' -count=1 -timeout 600s ./internal/database/meteringdb/
	@cd api_control && go test -tags schema_verify -run 'TestBootstrapAccountsRepository_RealPG|TestBootstrapPullStreamsRepository_RealPG|TestBootstrapMistNativeRepository_RealPG' -count=1 -timeout 600s ./internal/bootstrap/
	@cd api_control && go test -tags schema_verify -run '$(COMMODORE_QUERY_CATALOG_REALPG_TESTS)' -count=1 -timeout 600s ./internal/database/commodoredb/
	@cd api_control && go test -tags schema_verify -run 'TestDurableOutboxRepositories_RealPG' -count=1 -timeout 600s ./internal/grpc/
	@cd api_control && go test -tags schema_verify -run '$(COMMODORE_DOMAIN_EVENTS_REALPG_TESTS)|$(COMMODORE_ACCOUNT_LIFECYCLE_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/
	@cd pkg && go test -tags schema_verify -run '$(DOMAIN_EVENT_OUTBOX_REALPG_TESTS)' -count=1 -timeout 600s ./events/outbox/
	@cd pkg && go test -tags schema_verify -run '$(PKG_DATABASE_REALPG_TESTS)' -count=1 -timeout 600s ./database/
	@cd api_webhooks && go test -tags schema_verify -run '$(BOSUN_REALPG_TESTS)' -count=1 -timeout 900s ./internal/...
	@cd api_control && go test -tags schema_verify -run 'TestStreamCleanupOutboxLoop_DeliveryOutageConverges_RealPG|TestStreamThumbnailCleanup_DispatchesEveryOwningCell_RealPG|TestStreamThumbnailCleanup_HangingCellDoesNotStarveSiblings_RealPG|TestRecordStreamActiveCluster_ServiceOnly_DoesNotTouchServingSet_RealPG|TestClearStreamActiveCluster_ReleasesManagedClaimAfterSoftDelete_RealPG|TestRegisterStreamThumbnailServingCell_FencesOnDeletion_RealPG|TestRegisterVsDeleteStream_Linearizes_RealPG|TestStreamCleanupOutbox_ThumbnailPhaseMarkedThenSkipped_RealPG|TestDeleteStream_RoutesToEveryServingCell_RealPG|TestClaimStreamCleanupOutboxBatch_TenantFencedLease_RealPG' -count=1 -timeout 600s ./internal/grpc/
	@cd api_control && go test -tags schema_verify -run 'TestSigningKeyRepository_RealPG' -count=1 -timeout 600s ./internal/grpc/
	@cd api_control && go test -tags schema_verify -run 'TestPlaybackPolicyRepository_RealPG' -count=1 -timeout 600s ./internal/grpc/
	@cd api_control && go test -tags schema_verify -run 'TestArtifactCreationIntentRepository_RealPG' -count=1 -timeout 600s ./internal/grpc/
	@cd api_control && go test -tags schema_verify -run 'TestUpdateArtifactCatalogSnapshot_.*_RealPG' -count=1 -timeout 600s ./internal/grpc/
	@cd api_control && go test -tags schema_verify -run 'TestMediaRetentionRepository_RealPG|TestGetClipCatalogLifecycle_RealPG|TestAssetsCreatedWithoutBillingAreSettledLater_RealPG|TestClipExpiresOnTheRequestedDate_RealPG|TestMediaRetentionAnswers_RealPG|TestRestoreExpiredRecording_RealPG|TestRestoreExpiredMediaRefusals_RealPG|TestRestoreExpiredClipAndUpload_RealPG|TestRetentionSweepAppliesTheCustomersChoice_RealPG|TestSnapshotShortOfTheChoiceReopensTheSweep_RealPG|TestRetentionSweepPassesAnUnreachableCell_RealPG|TestRetentionSweepLeavesAClosedAccount_RealPG|TestRestoreRefusesAClosedAccount_RealPG' -count=1 -timeout 600s ./internal/grpc/
	@cd api_control && go test -tags schema_verify -run 'TestPullSourceEventRepository_RealPG' -count=1 -timeout 600s ./internal/grpc/
	@cd api_control && go test -tags schema_verify -run 'TestAPITokenRepository_RealPG' -count=1 -timeout 600s ./internal/grpc/
	@cd api_control && go test -tags schema_verify -run 'TestNativeAuthorizationRepository_RealPG|TestDeviceAuthorizationKeepsRequestMetadata_RealPG|TestAuthorizationCodeKeepsApprovedMetadata_RealPG' -count=1 -timeout 600s ./internal/grpc/
	@cd api_tenants && go test -tags schema_verify -run 'TestBootstrap.*_RealPG|TestManifestRegistryRetiresOnlyOwnedScope_RealPG' -count=1 -timeout 600s ./internal/bootstrap/
	@cd api_tenants && go test -tags schema_verify -run 'TestServiceHealthLookupUsesOrderedIndex_RealPG|TestGeneratedQueryCatalogPrepares_RealPG|TestManualQueryAdapters_RealPG|TestConvertedRuntimeAdapters_RealPG|TestListTenantEffectiveAccessUsesCanonicalActiveGrantPredicate_RealPG|TestMediaPlacementInventory_RealPG|TestMediaCapacityConsent_RealPG|TestMediaAuthorityRefreshCoalescing_RealPG|TestListHealthyServiceNodesConsistentRead_RealPG|TestPrivateClusterControlCellFoghorns_RealPG|TestTenantControlRecipientsCanonicalizeWithoutAdmission_RealPG|TestClusterControlCellReassignment_RealPG|TestServiceEventOutboxScopeAndLeaseToken_RealPG|TestVisibleClusterGatewayPresence_RealPG|TestOutboxesPruneDelivered_RealPG|TestFoghornControlListenerSelectedByMarker_RealPG' -count=1 -timeout 600s ./internal/database/quartermasterdb/
	@cd api_tenants && go test -tags schema_verify -run '$(QUARTERMASTER_CAPABILITIES_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/
	@cd api_tenants && go test -tags schema_verify -run '$(QUARTERMASTER_HEALTH_WRITES_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/
	@cd api_tenants && go test -tags schema_verify -run '$(QUARTERMASTER_DOMAIN_EVENTS_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/
	@cd api_billing && go test -tags schema_verify -run 'TestStripeMeterEventRepository_RealPG' -count=1 -timeout 600s ./internal/stripe/
	@cd api_billing && go test -tags schema_verify -run 'TestLoadEffectiveTierPartialOverrides_RealPG|TestPlacementTariffSnapshot_RealPG|TestPlacementPriceBoundaries_RealPG|TestPlacementAllowanceUsage_RealPG' -count=1 -timeout 600s ./internal/billing/ ./internal/pricing/
	@cd api_billing && go test -tags schema_verify -run 'TestTierAccessEligibilityQuery_RealPG' -count=1 -timeout 600s ./internal/tieraccess/
	@cd api_billing && go test -tags schema_verify -run 'TestBootstrapPricingRepositories_RealPG|TestBootstrapCustomerBillingRepository_RealPG|TestBootstrapFreshDerivedGrantSetsAnEdgePrimaryBeforeInvalidation_RealPG|TestBootstrapDeclaredGrantIsIdempotent_RealPG|TestBootstrapGrantWithoutAssignedTierPreservesHistory_RealPG|TestBootstrapPendingExpiryIsPerTenantAndLiveDeclarationReplacesFallback_RealPG|TestBootstrapTierCatalogRepository_RealPG|TestTierStripeSyncRepository_RealPG' -count=1 -timeout 600s ./internal/bootstrap/
	@cd api_billing && go test -tags schema_verify -run '$(PURSER_TIER_FEATURES_REALPG_TESTS)' -count=1 -timeout 600s ./internal/bootstrap/
	@echo "Verifying the real PostgreSQL admission-ledger proof drives exact Redis membership cleanup..."
	@cd api_balancing && go test -tags schema_verify -run 'TestMembershipTombstoneCleanup_PostgresProofToRedisPurge_RealPG' -count=1 -timeout 600s ./internal/federation/
	@cd api_balancing && go test -tags schema_verify -run '$(FOGHORN_DOMAIN_EVENTS_REALPG_TESTS)' -count=1 -timeout 600s ./internal/control/
	@cd api_balancing && go test -tags schema_verify -run '$(FOGHORN_GRPC_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/
	@cd api_balancing && go test -tags schema_verify -run '$(FOGHORN_TRIGGERS_REALPG_TESTS)' -count=1 -timeout 600s ./internal/triggers/

# Every Yugabyte contract except the RF3 HA and relayout rehearsal clusters runs in one of six lanes. A lane is one
# single-node engine (YUGABYTE_FIXTURE, data on tmpfs) that runs its contract test processes one after another; the
# contracts isolate by database, and up to YUGABYTE_CONTRACT_JOBS lanes run at once. A lane never runs two processes
# at once, and a process creates its databases before it runs DDL in several of them at once, because on YugabyteDB
# a CREATE DATABASE fails while another database runs DDL, and a DROP or RENAME DATABASE or CREATE ROLE aborts that
# DDL or silently invalidates its online index builds (docs/architecture/database-ha.md). The lanes are balanced by
# measured duration. The backup and restore round trip runs beside them with an engine of its own because it drops
# and recreates the purser roles and database, and so does the yugabyte role contract (verify-yugabyte-role-engine),
# whose tests each start an engine laid out as a role-managed host.
verify-schema-yugabyte: verify-foghorn-test-selection
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-schema-yugabyte requires a running Docker daemon"; exit 1; }
	@$(MAKE) --no-print-directory verify-schema-yugabyte-selection-contracts
	@$(MAKE) --no-print-directory $(YUGABYTE_CONTRACT_MAKEFLAGS) verify-yugabyte-contract-lanes

verify-schema-yugabyte-schema: verify-foghorn-test-selection
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-schema-yugabyte-schema requires a running Docker daemon"; exit 1; }
	@$(MAKE) --no-print-directory verify-schema-yugabyte-selection-contracts
	@$(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory -k -j1 verify-schema-yugabyte-engine-contracts verify-schema-yugabyte-database-contracts

verify-yugabyte-services: verify-foghorn-test-selection
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-yugabyte-services requires a running Docker daemon"; exit 1; }
	@$(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory -k -j1 verify-yugabyte-service-suites

YUGABYTE_FIXTURE := $(CURDIR)/scripts/run-yugabyte-contract-fixture.sh
# Lanes running at once on one machine. Each lane's engine peaks at YUGABYTE_ENGINE_PEAK_MEMORY and keeps about one
# core busy, so two fit a 16 GB Docker VM beside the test binaries and their builds.
YUGABYTE_CONTRACT_JOBS ?= 2
# A lane's output streams as it runs, each line prefixed with the lane, so a cancelled or timed-out run keeps it.
YUGABYTE_CONTRACT_MAKEFLAGS := -k -j$(YUGABYTE_CONTRACT_JOBS)
YUGABYTE_LANE := $(CURDIR)/scripts/run-labelled.sh
# Longest lane first: make -j starts prerequisites in this order, so the long lanes never start last and set the
# wall time on their own.
YUGABYTE_CONTRACT_LANE_TARGETS := yugabyte-lane-4 yugabyte-lane-5 yugabyte-role-engine-contracts-b yugabyte-role-engine-contracts-a
YUGABYTE_CONTRACT_LANE_TARGETS += yugabyte-lane-1 yugabyte-lane-6 yugabyte-lane-2 yugabyte-lane-3 yugabyte-purser-colocated
YUGABYTE_CONTRACT_LANE_TARGETS += yugabyte-purser-distributed verify-backup-restore-yugabyte
verify-yugabyte-contract-lanes: $(YUGABYTE_CONTRACT_LANE_TARGETS)

# The CI "Yugabyte database contract" jobs: ci.yml runs each target on a runner of its own, from the matrix
# yugabyte-ci-matrix prints. Together they are what verify-yugabyte-contracts runs on one machine; the Foghorn test
# selection check that verify-schema-yugabyte runs first is a prerequisite of verify-yugabyte-ha.
YUGABYTE_CI_JOBS := verify-schema-yugabyte-selection-contracts $(YUGABYTE_CONTRACT_LANE_TARGETS) verify-yugabyte-ha
yugabyte-ci-matrix:
	@printf '%s\n' $(YUGABYTE_CI_JOBS) | jq -Rnc '{target: [inputs]}'

# The yugabyte Ansible role's init, schema and migrate task files applied by ansible-playbook to the pinned engine:
# every baseline, a fresh install and an upgrade through every migration, and statement-level rerun and retry.
# Needs ansible-playbook and the pinned collections (make ansible-galaxy-install); the engine containers run without
# a network, from an image built once per host with the role's psycopg2 prerequisite.
verify-yugabyte-role-engine: verify-foghorn-test-selection
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-yugabyte-role-engine requires a running Docker daemon"; exit 1; }
	@$(MAKE) --no-print-directory yugabyte-role-engine-contracts

yugabyte-role-engine-contracts: yugabyte-role-engine-contracts-a yugabyte-role-engine-contracts-b

# The role contracts are among the longest Yugabyte jobs, so they have no prerequisite that would delay their
# start; the shared collection install runs once, only when a fresh checkout has none. The fresh install and the
# upgrade each apply every migration item through its own polled async job, so they run in separate lanes to keep
# each lane inside its 60-minute go test timeout.
yugabyte-role-engine-collections:
	@test -d $(ANSIBLE_DIR)/$(ANSIBLE_CACHE_REL)/ansible_collections/community/postgresql || $(MAKE) --no-print-directory ansible-galaxy-install

yugabyte-role-engine-contracts-a: yugabyte-role-engine-collections
	@$(YUGABYTE_LANE) role-engine-a $(CONTRACT_GO_TEST) cli yugabyte/role-engine-a -tags yugabyte_role_engine -run '^($(YUGABYTE_ROLE_ENGINE_TESTS_A))$$' -count=1 -timeout 60m ./pkg/provisioner/

yugabyte-role-engine-contracts-b: yugabyte-role-engine-collections
	@$(YUGABYTE_LANE) role-engine-b $(CONTRACT_GO_TEST) cli yugabyte/role-engine-b -tags yugabyte_role_engine -run '^($(YUGABYTE_ROLE_ENGINE_TESTS_B))$$' -count=1 -timeout 60m ./pkg/provisioner/

yugabyte-lane-1:
	@$(YUGABYTE_LANE) lane-1 $(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory -k -j1 verify-schema-yugabyte-engine-TestYugabyteRelayoutMovesDatabaseIntoDeclaredLayout verify-schema-yugabyte-unit-purser-completion verify-schema-yugabyte-engine-TestMigrationPrecheckRefusesDuplicateFingerprints_RealYugabyte verify-schema-yugabyte-engine-TestYugabyteRelayoutLeaseExcludesSecondOwner verify-schema-yugabyte-engine-TestYugabyteRelayoutTakeoverEndsTheStaleOwnersRemoteWork verify-schema-yugabyte-engine-TestYugabyteRelayoutRestoresADefaultACL verify-schema-yugabyte-engine-TestYugabyteColocatedDDLAbortsAreRetryable verify-schema-yugabyte-engine-TestYugabyteDistributedOptOutSplits verify-schema-yugabyte-engine-TestYugabyteRelayoutWorkerAdmissionFailsClosed verify-yugabyte-distributed-quartermaster verify-yugabyte-distributed-periscope-metering

yugabyte-lane-2:
	@$(YUGABYTE_LANE) lane-2 $(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory -k -j1 verify-schema-yugabyte-unit-purser-compat verify-schema-yugabyte-unit-purser-preflight verify-schema-yugabyte-engine-TestYugabyteRelayoutCutoverRunsTheWindowFromPrepare verify-schema-yugabyte-engine-TestYugabyteRelayoutRollbackRestoresOriginalDatabase verify-schema-yugabyte-engine-TestYugabyteRelayoutVerifyRejectsAChangedShadow verify-schema-yugabyte-engine-TestYugabyteCompactionDropsDeletedRows verify-yugabyte-shared-baseline-reuse

yugabyte-lane-3:
	@$(YUGABYTE_LANE) lane-3 $(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory -k -j1 verify-schema-yugabyte-unit-commodore-compat verify-schema-yugabyte-unit-commodore-completion verify-schema-yugabyte-unit-commodore-preflight verify-schema-yugabyte-engine-TestYugabyteRelayoutRollbackResumesAfterAnInterruptedRollback verify-schema-yugabyte-engine-TestYugabyteRelayoutRefusesASchemaChangedAfterPrepare verify-yugabyte-distributed-navigator

yugabyte-lane-4:
	@$(YUGABYTE_LANE) lane-4 $(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory -k -j1 verify-schema-yugabyte-unit-foghorn-compat verify-schema-yugabyte-unit-foghorn-completion verify-schema-yugabyte-unit-foghorn-preflight verify-schema-yugabyte-unit-quartermaster-preflight verify-yugabyte-foghorn-contracts verify-yugabyte-distributed-commodore

yugabyte-lane-5:
	@$(YUGABYTE_LANE) lane-5 $(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory -k -j1 verify-schema-yugabyte-unit-quartermaster-compat verify-schema-yugabyte-unit-quartermaster-completion verify-yugabyte-quartermaster-contracts verify-schema-yugabyte-unit-bosun-compat verify-schema-yugabyte-unit-bosun-completion verify-schema-yugabyte-unit-bosun-preflight verify-schema-yugabyte-unit-lookout-compat verify-schema-yugabyte-unit-lookout-completion verify-schema-yugabyte-unit-lookout-preflight verify-schema-yugabyte-unit-navigator-compat verify-schema-yugabyte-unit-navigator-completion verify-schema-yugabyte-unit-navigator-preflight verify-yugabyte-distributed-foghorn

yugabyte-lane-6:
	@$(YUGABYTE_LANE) lane-6 $(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory -k -j1 verify-schema-yugabyte-unit-periscope-compat verify-schema-yugabyte-unit-periscope-completion verify-schema-yugabyte-unit-periscope-preflight verify-schema-yugabyte-unit-skipper-compat verify-schema-yugabyte-unit-skipper-completion verify-schema-yugabyte-unit-skipper-preflight verify-yugabyte-commodore-contracts verify-yugabyte-navigator-contracts verify-yugabyte-lookout-contracts verify-yugabyte-bosun-contracts verify-yugabyte-skipper-contracts verify-yugabyte-periscope-metering-contracts verify-yugabyte-network-observer-contracts verify-yugabyte-session-lock-engine

# Existing production databases stay distributed until an operator relays them out, so every service whose database
# is declared colocated also runs its contracts on distributed databases, which receive the same layout-rewritten
# baseline (see dockerpg.SharedYugabyteLayoutEnv); their coverage profiles carry a -distributed suffix.
.PHONY: yugabyte-purser-colocated yugabyte-purser-distributed
yugabyte-purser-colocated:
	@$(YUGABYTE_LANE) purser-colocated $(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory -k -j1 verify-yugabyte-purser-contracts

yugabyte-purser-distributed:
	@$(YUGABYTE_LANE) purser-distributed $(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory -k -j1 verify-yugabyte-distributed-purser

YUGABYTE_COLOCATED_SERVICES := commodore foghorn foghorn-authority purser quartermaster navigator periscope-metering
verify-yugabyte-distributed-%: verify-yugabyte-shared-fixture
	@FRAMEWORKS_YUGABYTE_TEST_LAYOUT=distributed CONTRACT_COVERAGE_VARIANT=distributed $(MAKE) --no-print-directory -k -j1 verify-yugabyte-$*-contracts

verify-yugabyte-shared-fixture:
	@test -n "$$FRAMEWORKS_YUGABYTE_TEST_DSN" -a -n "$$FRAMEWORKS_YUGABYTE_TEST_CONTAINER" || { echo "ERROR: invoke Yugabyte contracts through their public Make target"; exit 1; }

# Each engine contract builds and relayouts a production-shaped database and runs for minutes, so each gets its own
# test binary and budget: a timeout names the contract that ran out.
YUGABYTE_ENGINE_CONTRACT_TARGETS := $(addprefix verify-schema-yugabyte-engine-,$(subst |, ,$(SCHEMA_VERIFY_YUGABYTE_ENGINE_TESTS)))
verify-schema-yugabyte-engine-contracts: $(YUGABYTE_ENGINE_CONTRACT_TARGETS)

verify-schema-yugabyte-engine-%: verify-yugabyte-shared-fixture
	@echo "Verifying Yugabyte colocation engine contract $*..."
	@$(CONTRACT_GO_TEST) cli yugabyte/colocation-engine/$* -tags schema_verify -run '^$*$$' -count=1 -timeout 1800s ./pkg/provisioner/

# verify-schema-yugabyte-unit-<database>-<group> runs one contract group for one database in one test process. The
# compat group runs the tagged upgrade paths and the current-baseline capabilities together, so both read one current
# declared-layout database; each group writes its own coverage profile.
YUGABYTE_SCHEMA_GROUPS := compat completion preflight
# Every YUGABYTE_SCHEMA_DATABASES entry with every YUGABYTE_SCHEMA_GROUPS group, largest databases first.
YUGABYTE_SCHEMA_UNIT_TARGETS := verify-schema-yugabyte-unit-purser-compat verify-schema-yugabyte-unit-purser-completion verify-schema-yugabyte-unit-purser-preflight verify-schema-yugabyte-unit-commodore-compat verify-schema-yugabyte-unit-commodore-completion verify-schema-yugabyte-unit-commodore-preflight verify-schema-yugabyte-unit-foghorn-compat verify-schema-yugabyte-unit-foghorn-completion verify-schema-yugabyte-unit-foghorn-preflight verify-schema-yugabyte-unit-quartermaster-compat verify-schema-yugabyte-unit-quartermaster-completion verify-schema-yugabyte-unit-quartermaster-preflight verify-schema-yugabyte-unit-bosun-compat verify-schema-yugabyte-unit-bosun-completion verify-schema-yugabyte-unit-bosun-preflight verify-schema-yugabyte-unit-lookout-compat verify-schema-yugabyte-unit-lookout-completion verify-schema-yugabyte-unit-lookout-preflight verify-schema-yugabyte-unit-navigator-compat verify-schema-yugabyte-unit-navigator-completion verify-schema-yugabyte-unit-navigator-preflight verify-schema-yugabyte-unit-periscope-compat verify-schema-yugabyte-unit-periscope-completion verify-schema-yugabyte-unit-periscope-preflight verify-schema-yugabyte-unit-skipper-compat verify-schema-yugabyte-unit-skipper-completion verify-schema-yugabyte-unit-skipper-preflight
verify-schema-yugabyte-database-contracts: $(YUGABYTE_SCHEMA_UNIT_TARGETS)

verify-schema-yugabyte-unit-%: verify-yugabyte-shared-fixture
	@database='$(word 1,$(subst -, ,$*))'; group='$(word 2,$(subst -, ,$*))'; \
	case " $(YUGABYTE_SCHEMA_DATABASES) " in *" $$database "*) ;; *) echo "ERROR: unknown Yugabyte schema database $$database"; exit 2;; esac; \
	case "$$group" in \
		compat) tests='$(SCHEMA_VERIFY_YUGABYTE_COMPAT_TESTS)'; coverage="schema-$$database" ;; \
		completion) tests='$(SCHEMA_VERIFY_YUGABYTE_COMPLETION_TESTS)'; coverage="schema-$$database-completion" ;; \
		preflight) tests='$(SCHEMA_VERIFY_YUGABYTE_PREFLIGHT_TESTS)'; coverage="schema-$$database-preflight" ;; \
		*) echo "ERROR: unknown Yugabyte schema contract group $$group"; exit 2 ;; \
	esac; \
	echo "Verifying $$database Yugabyte $$group contract (Docker)..."; \
	FRAMEWORKS_YUGABYTE_DATABASES="$$database" FRAMEWORKS_SCHEMA_VERIFY_FROM_TAG='$(SCHEMA_VERIFY_FROM_TAG)' \
		$(CONTRACT_GO_TEST) cli "yugabyte/$$coverage" -tags schema_verify -run "^($$tests)\$$" -count=1 -timeout 1800s ./pkg/provisioner/

verify-yugabyte-service-suites: verify-yugabyte-commodore-contracts verify-yugabyte-foghorn-contracts verify-yugabyte-purser-contracts verify-yugabyte-quartermaster-contracts verify-yugabyte-navigator-contracts verify-yugabyte-lookout-contracts verify-yugabyte-bosun-contracts verify-yugabyte-skipper-contracts verify-yugabyte-periscope-metering-contracts verify-yugabyte-network-observer-contracts

verify-yugabyte-relayout-rehearsal:
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-yugabyte-relayout-rehearsal requires a running Docker daemon"; exit 1; }
	@echo "Rehearsing a production-shaped relayout on a three-node RF3 Yugabyte cluster (Docker)..."
	@FRAMEWORKS_YUGABYTE_REHEARSAL=1 $(CONTRACT_GO_TEST) cli yugabyte/relayout-rehearsal -tags schema_verify -run '$(YUGABYTE_RELAYOUT_REHEARSAL_TESTS)' -count=1 -v -timeout 3600s ./pkg/provisioner/

verify-yugabyte-layout-benchmark:
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-yugabyte-layout-benchmark requires a running Docker daemon"; exit 1; }
	@echo "Benchmarking colocated write_rate_benchmark tables against distributed placement (Docker)..."
	@FRAMEWORKS_YUGABYTE_BENCHMARK=1 $(CURDIR)/scripts/run-yugabyte-contract-fixture.sh $(CONTRACT_GO_TEST) cli yugabyte/layout-benchmark -tags schema_verify -run '$(YUGABYTE_LAYOUT_BENCHMARK_TESTS)' -count=1 -v -timeout 3600s ./pkg/provisioner/

.PHONY: verify-yugabyte-explain-audit explain-audit-budget test-explainaudit
# The explain audit seeds every service database with production-shaped volumes, in its declared layout and fully
# distributed, and runs EXPLAIN (ANALYZE, DIST) for every sqlc and statically resolvable hand-written statement. It
# fails when a plan gains a large sequential scan, a whole-table sort, read amplification, storage round trips, a
# per-row subplan or an unbatched nested loop beyond scripts/explainaudit/budget.json. Raw plans, results.json and a
# ranked report.md land in EXPLAIN_AUDIT_OUT; explain-audit-budget rewrites the budget from a run.
EXPLAIN_AUDIT_OUT ?= $(CURDIR)/.explain-audit
verify-yugabyte-explain-audit: test-explainaudit
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-yugabyte-explain-audit requires a running Docker daemon"; exit 1; }
	@$(CURDIR)/scripts/run-yugabyte-contract-fixture.sh bash -c 'cd "$(CURDIR)/scripts/explainaudit" && go run . -out "$(EXPLAIN_AUDIT_OUT)" $(EXPLAIN_AUDIT_ARGS)'
	# Subset audits can omit this query or a layout; the full gate checks both.
	@if [ -z "$(strip $(EXPLAIN_AUDIT_ARGS))" ]; then \
		EXPLAIN_AUDIT_REPORT="$(EXPLAIN_AUDIT_OUT)/results.json" $(MAKE) --no-print-directory test-explainaudit; \
	fi

explain-audit-budget:
	@docker info >/dev/null 2>&1 || { echo "ERROR: explain-audit-budget requires a running Docker daemon"; exit 1; }
	@$(CURDIR)/scripts/run-yugabyte-contract-fixture.sh bash -c 'cd "$(CURDIR)/scripts/explainaudit" && go run . -out "$(EXPLAIN_AUDIT_OUT)" -write-budget $(EXPLAIN_AUDIT_ARGS)'

test-explainaudit:
	@cd scripts/explainaudit && go test $(GO_TEST_FLAGS) -count=1 ./...

.PHONY: benchmark-yugabyte-catalog-preload
benchmark-yugabyte-catalog-preload:
	@for preload in false true; do \
		FRAMEWORKS_YUGABYTE_CATALOG_PRELOAD=$$preload $(CURDIR)/scripts/run-yugabyte-contract-fixture.sh \
		bash -c 'cd "$(CURDIR)/scripts/explainaudit" && go run . -catalog-preload-probe -out "$(EXPLAIN_AUDIT_OUT)"' || exit $$?; \
	done

verify-schema-yugabyte-selection-contracts:
	@echo "Verifying Yugabyte schema harness and database selection..."
	@FRAMEWORKS_SCHEMA_VERIFY_FROM_TAG='$(SCHEMA_VERIFY_FROM_TAG)' $(CONTRACT_GO_TEST) cli yugabyte/schema-selection -tags schema_verify -run '$(SCHEMA_VERIFY_YUGABYTE_STATIC_TESTS)' -count=1 -timeout 1200s ./pkg/provisioner/


.PHONY: verify-yugabyte-commodore-contracts-a verify-yugabyte-commodore-contracts-b verify-yugabyte-commodore-contracts-c verify-yugabyte-commodore-contracts-d
verify-yugabyte-commodore-contracts: verify-commodore-placement-test-selection verify-yugabyte-commodore-operator-accounts verify-yugabyte-commodore-contracts-a verify-yugabyte-commodore-contracts-b verify-yugabyte-commodore-contracts-c verify-yugabyte-commodore-contracts-d

verify-yugabyte-commodore-contracts-a: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) api_control yugabyte/publisher-lease -tags schema_verify -run '^TestPublisherLease_RealYugabyte$$' -count=1 -timeout 300s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_control yugabyte/commodore-recording-policy -tags schema_verify -run '^TestRecordingPolicyConcurrentChanges_RealYugabyte$$' -count=1 -timeout 900s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_control yugabyte/commodore-query-catalog -tags schema_verify -run '$(COMMODORE_QUERY_CATALOG_REALYB_TESTS)' -count=1 -timeout 1200s ./internal/database/commodoredb/
	@$(CONTRACT_GO_TEST) api_control yugabyte/commodore-placement-a -tags schema_verify -run '^($(COMMODORE_PLACEMENT_REALYB_TESTS_A))$$' -count=1 -timeout 600s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_control yugabyte/commodore-account-email -tags schema_verify -run '^TestAccountEmailOutbox_(RetriesUntilDelivered|AbandonsRejectedRecipient)_RealYugabyte$$' -count=1 -timeout 600s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_control yugabyte/commodore-auth-sessions -tags schema_verify -run '^TestWalletSignInAuditContainsVerifiedWalletAndCoarseIP_RealYugabyte$$|^TestSecurityWalletListFiltersCurrentTenant_RealYugabyte$$|^TestAuthorizationCodeKeepsApprovedMetadata_RealYugabyte$$|^TestDeviceAuthorizationKeepsRequestMetadata_RealYugabyte$$|^TestAuthSessionLifecycle_RealYugabyte$$|^TestPasswordLoginCannotCrossPasswordReset_RealYugabyte$$|^TestPasswordResetDrainsOldRefreshRotation_RealYugabyte$$|^TestPasswordChangePreservesCurrentSession_RealYugabyte$$|^TestLinkEmailPreservesCurrentSession_RealYugabyte$$|^TestAuthCodeRetention_RealYugabyte$$|^TestSessionRetention_RealYugabyte$$|^TestAuthSessionRevocationClock_RealYugabyte$$|^TestAuthSessionCapBatches_RealYugabyte$$|^TestLegacySessionAdoptionEnforcesCap_RealYugabyte$$|^TestSessionSecurityEmail_RealYugabyte$$' -count=1 -timeout 300s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_control yugabyte/commodore-auth-session-backfill -tags schema_verify -run '^TestAuthSessionBackfillUsesUTC_RealYugabyte$$|^TestAuthSessionBackfillNormalizesCaps_RealYugabyte$$|^TestSessionCapSkipsExpiredHistoryDurably_RealYugabyte$$' -count=1 -timeout 300s ./internal/datamigrations/

verify-yugabyte-commodore-contracts-b: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) api_control yugabyte/commodore-placement-b -tags schema_verify -run '^($(COMMODORE_PLACEMENT_REALYB_TESTS_B))$$' -count=1 -timeout 600s ./internal/grpc/

verify-yugabyte-commodore-contracts-c: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) api_control yugabyte/commodore-media-authority-c -tags schema_verify -run '^($(COMMODORE_MEDIA_AUTHORITY_REALYB_TESTS_C))$$' -count=1 -timeout 900s ./internal/grpc/

.PHONY: verify-yugabyte-commodore-operator-accounts
verify-yugabyte-commodore-operator-accounts: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) api_control yugabyte/commodore-operator-accounts -tags schema_verify -run '^(TestOperatorAccountLifecycle_RealYugabyte|TestAccountLimits_RealYugabyte|TestAccountIngestRevocationWorkerRequiresConfirmedStop_RealYugabyte|TestDeleteStreamWaitsForDurableIngestRevocation_RealYugabyte|TestDeleteStreamRevocationFailureRollsBackDeletion_RealYugabyte|TestStreamKeysListCurrentPrimaryAfterRotation_RealYugabyte|TestIngestStopDurability_RealYugabyte|TestRotateAndEndAtomicity_RealYugabyte|TestTenantFreeEligibility_RealYugabyte|TestFreeEligibilityOwnerCellsAndPendingCreation_RealYugabyte)$$' -count=1 -timeout 600s ./internal/grpc/

verify-yugabyte-commodore-contracts-d: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) api_control yugabyte/commodore-media-authority-d -tags schema_verify -run '^($(COMMODORE_MEDIA_AUTHORITY_REALYB_TESTS_D))$$' -count=1 -timeout 900s ./internal/grpc/

.PHONY: verify-placement-yugabyte-db verify-placement-yugabyte-contracts verify-placement-yugabyte-control-contracts verify-placement-yugabyte-authority-contracts
verify-placement-yugabyte-db: verify-placement-yugabyte-contracts

verify-placement-yugabyte-contracts: verify-commodore-placement-test-selection
	@$(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory -k -j1 verify-placement-yugabyte-control-contracts verify-yugabyte-commodore-contracts-b verify-yugabyte-commodore-contracts-c verify-placement-yugabyte-authority-contracts

verify-placement-yugabyte-control-contracts: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) api_control yugabyte/placement-query-catalog -tags schema_verify -run '^TestGeneratedQueryCatalogPrepares_RealYugabyte$$' -count=1 -timeout 600s ./internal/database/commodoredb/
	@$(CONTRACT_GO_TEST) api_control yugabyte/placement-control -tags schema_verify -run '^TestMediaPlacement(Options|Preview)_RealYugabyte$$' -count=1 -timeout 600s ./internal/grpc/

verify-placement-yugabyte-authority-contracts: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) api_balancing yugabyte/placement-authority -tags schema_verify -run '^Test(FoghornGeneratedQueryCatalogPrepares|PlacementAuthorityPairTenantAndVersionFences)_RealYugabyte$$' -count=1 -timeout 600s ./internal/database/foghorndb/

COMMODORE_PLACEMENT_REALPG_TESTS := ^TestMediaPlacement(Repository|Management|Options|Preview|CommercialPublication|CommercialParentLock|ObjectPolicy|ObjectPolicyRetainedDefault|TenantRefresh|DeadlineDelivery|DeliveryClaims|DeliveryBacklog|CellAttestation|FirstIssuance|SystemApply|PinMigration|PinMigrationConcurrentLocationEdit)_RealPG$$
# Flat list, not a compressed alternation: check-go-test-selection.sh splits a
# selector on | and compares literal test names, so the drift guard can only
# cover a family that is spelled out.
COMMODORE_PLACEMENT_ACTIVATION_REALPG_TESTS := TestPlacementActivationSurvivesConcurrentAcknowledgements_RealPG|TestPlacementActivationWaitsForEveryCell_RealPG|TestPlacementActivationSerializesConcurrentDerivation_RealPG|TestPlacementActivationBacklogConvergesStrandedChange_RealPG|TestPlacementActivationBacklogRespectsOutstandingCells_RealPG|TestPlacementActivationBacklogPagesPastBlockedScopes_RealPG|TestPlacementActivationWaitsForDependentObjects_RealPG
COMMODORE_CELL_CAPABILITY_REALPG_TESTS := TestRecordCapability_AbsentKeepsReadiness_RealPG|TestRecordCapability_ExplicitNonEnforcingDowngrades_RealPG|TestCapabilityAck_UnchangedNoWrite_RealPG|TestReportCapability_ReadyEnqueuesLegacyTenants_RealPG|TestReportCapability_ActivationNotHeldByAbandonedClaim_RealPG|TestObligationLeaseRenewal_RealPG

.PHONY: verify-placement-db
verify-placement-db:
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-placement-db requires a running Docker daemon"; exit 1; }
	@$(CONTRACT_GO_TEST) api_control postgres/commodore-placement -tags schema_verify -run '$(COMMODORE_PLACEMENT_REALPG_TESTS)|$(COMMODORE_PLACEMENT_ACTIVATION_REALPG_TESTS)|^($(COMMODORE_CELL_CAPABILITY_REALPG_TESTS))$$' -count=1 -timeout 600s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_control postgres/commodore-media-authority -tags schema_verify -run '^($(COMMODORE_MEDIA_AUTHORITY_REALPG_TESTS))$$' -count=1 -timeout 600s ./internal/grpc/


# Purser's Yugabyte contracts are the ones whose outcome depends on the engine:
# row locks, transaction conflicts, replica reads and query plans. Its business
# logic runs on PostgreSQL in verify-schema-migrations-core.
verify-yugabyte-purser-contracts: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) api_billing yugabyte/purser-reservation -tags schema_verify -run '^($(PURSER_RESERVATION_REALYB_TESTS))$$' -count=1 -timeout 600s ./internal/handlers/
	@$(CONTRACT_GO_TEST) api_billing yugabyte/purser-settlement-identity -tags schema_verify -run '^($(PURSER_SETTLEMENT_IDENTITY_REALYB_TESTS))$$' -count=1 -timeout 600s ./internal/datamigrations/
	@$(CONTRACT_GO_TEST) api_billing yugabyte/purser-operator-grants -tags schema_verify -run '^($(PURSER_OPERATOR_GRANTS_REALYB_TESTS))$$' -count=1 -timeout 600s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_billing yugabyte/purser-query-catalog -tags schema_verify -run '^($(PURSER_QUERY_CATALOG_REALYB_TESTS))$$' -count=1 -timeout 1200s ./internal/database/purserdb/
	@$(CONTRACT_GO_TEST) api_billing yugabyte/purser-livepeer-funding -tags schema_verify -run '^($(PURSER_LIVEPEER_FUNDING_REALYB_TESTS))$$' -count=1 -timeout 600s ./internal/handlers/
	@$(CONTRACT_GO_TEST) api_billing yugabyte/purser-topup-fence -tags schema_verify -run '^($(PURSER_TOPUP_FENCE_HANDLERS_REALYB_TESTS))$$' -count=1 -timeout 600s ./internal/handlers/
	@$(CONTRACT_GO_TEST) api_billing yugabyte/purser-webhook-recovery -tags schema_verify -run '^($(PURSER_WEBHOOK_RECOVERY_REALYB_TESTS))$$' -count=1 -timeout 600s ./internal/handlers/
	@$(CONTRACT_GO_TEST) api_billing yugabyte/purser-webhook-retry -tags schema_verify -run '^($(PURSER_WEBHOOK_RETRY_REALYB_TESTS))$$' -count=1 -timeout 600s ./internal/grpc/

verify-yugabyte-navigator-contracts: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) api_dns yugabyte/navigator-query-catalog -tags schema_verify -run '$(NAVIGATOR_QUERY_CATALOG_REALYB_TESTS)' -count=1 -timeout 1200s ./internal/database/navigatordb/
	@$(CONTRACT_GO_TEST) api_dns yugabyte/navigator-store -tags schema_verify -run '$(NAVIGATOR_STORE_REALYB_TESTS)' -count=1 -timeout 1200s ./internal/store/

verify-yugabyte-skipper-contracts: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) api_consultant yugabyte/skipper-query-catalog -tags schema_verify -run 'TestGeneratedQueryCatalogPrepares_RealYugabyte' -count=1 -timeout 1200s ./internal/database/skipperdb/

verify-yugabyte-lookout-contracts: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) api_incidents yugabyte/lookout-query-catalog -tags schema_verify -run 'TestGeneratedQueryCatalogPrepares_RealYugabyte' -count=1 -timeout 1200s ./internal/database/lookoutdb/
	@$(CONTRACT_GO_TEST) api_incidents yugabyte/lookout-incidents -tags schema_verify -run 'TestLookoutIngestStateMachine_RealYugabyte|TestLookoutIncidentActions_RealYugabyte|TestLookoutIncidentRescope_RealYugabyte|TestLookoutOwnershipIngestRace_RealYugabyte' -count=1 -timeout 1200s ./internal/incidents/
	@$(CONTRACT_GO_TEST) api_incidents yugabyte/lookout-delivery -tags schema_verify -run '$(LOOKOUT_DELIVERY_REALYB_TESTS)' -count=1 -timeout 1200s ./internal/notify/
	@$(CONTRACT_GO_TEST) api_incidents yugabyte/lookout-platform-issues -tags schema_verify -run 'TestPlatformIssuePublication_RealYugabyte' -count=1 -timeout 1200s ./internal/platformissues/
	@$(CONTRACT_GO_TEST) api_incidents yugabyte/lookout-ownership -tags schema_verify -run 'TestLookoutClusterOwnershipEvent_RealYugabyte|TestLookoutStartupOwnershipReconcile_RealYugabyte|TestLookoutClusterCreatedOwnership_RealYugabyte' -count=1 -timeout 1200s ./internal/ownership/

verify-yugabyte-quartermaster-contracts: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) api_tenants yugabyte/quartermaster-manifest-registry -tags schema_verify -run '^TestManifestRegistryRetiresOnlyOwnedScope_RealYugabyte$$' -count=1 -timeout 600s ./internal/bootstrap/
	@$(CONTRACT_GO_TEST) api_tenants yugabyte/quartermaster-consent-management -tags schema_verify -run 'TestCapacityConsentManagement_RealYugabyte|TestPrivateClusterOwnershipLimitSerializes_RealYugabyte|TestServiceCatalogWritersConverge_RealYugabyte|TestUpdateClusterFields_RealYugabyte|TestEdgeEnrollmentAuthority_RealYugabyte|TestNodeCapacityManagement_RealYugabyte|TestClusterBandwidthLimitsRejected_RealYugabyte|TestReleaseTargetTimeSurvivesTheMessage_RealYugabyte|TestUnpauseOneClusterAtATime_RealYugabyte' -count=1 -timeout 600s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_tenants yugabyte/quartermaster-query-catalog -tags schema_verify -run 'TestServiceHealthLookupUsesOrderedIndex_RealYugabyte|TestGeneratedQueryCatalogPrepares_RealYugabyte|TestConvertedRuntimeAdapters_RealYugabyte|TestMediaPlacementInventory_RealYugabyte|TestMediaCapacityConsent_RealYugabyte|TestMediaAuthorityRefreshCoalescing_RealYugabyte|TestListHealthyServiceNodesConsistentRead_RealYugabyte|TestOutboxesPruneDelivered_RealYugabyte|TestReleaseTargetUpdatedAtAdvances_RealYugabyte|TestReleaseTargetConcurrentSaves_RealYugabyte' -count=1 -timeout 1200s ./internal/database/quartermasterdb/
	@$(CONTRACT_GO_TEST) api_tenants yugabyte/quartermaster-health-writes -tags schema_verify -run '^($(QUARTERMASTER_HEALTH_WRITES_REALYB_TESTS))$$' -count=1 -timeout 600s ./internal/grpc/

.PHONY: verify-domain-outbox-engines verify-yugabyte-domain-outbox-engine
verify-domain-outbox-engines:
	@$(CONTRACT_GO_TEST) pkg postgres/domain-event-outbox -tags schema_verify -run '$(DOMAIN_EVENT_OUTBOX_REALPG_TESTS)' -count=1 -timeout 600s ./events/outbox/
	@$(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory verify-yugabyte-domain-outbox-engine

# The shared baseline pool hands a database back for reuse on the contract engine unless its schema changed: after a
# test that only wrote rows and the engine's auto-analyze followed, and after a raised catalog version without a schema
# change; a fresh load costs about a minute per distributed database.
.PHONY: verify-yugabyte-shared-baseline-reuse
verify-yugabyte-shared-baseline-reuse: verify-yugabyte-shared-fixture
	@FRAMEWORKS_YUGABYTE_TEST_LAYOUT=distributed $(CONTRACT_GO_TEST) pkg yugabyte/shared-baseline-reuse -tags schema_verify -run '^TestSharedYugabyteBaselineSurvivesRowWrites$$' -count=1 -timeout 600s ./testutil/dockerpg/
	@$(CONTRACT_GO_TEST) pkg yugabyte/shared-baseline-schema -tags schema_verify -run '^TestSharedYugabyteBaselineReuse_RealYugabyte$$' -count=1 -timeout 300s ./testutil/dockerpg/

verify-yugabyte-domain-outbox-engine: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) pkg yugabyte/domain-event-outbox -tags schema_verify -run 'TestDomainEventOutbox_RealYugabyte' -count=1 -timeout 600s ./events/outbox/

.PHONY: verify-session-lock-engines verify-yugabyte-session-lock-engine
verify-session-lock-engines:
	@$(CONTRACT_GO_TEST) pkg postgres/session-lock -tags schema_verify -run '$(PKG_DATABASE_REALPG_TESTS)' -count=1 -timeout 600s ./database/
	@$(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory verify-yugabyte-session-lock-engine

verify-yugabyte-session-lock-engine: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) pkg yugabyte/session-lock -tags schema_verify -run '^($(PKG_DATABASE_REALYB_TESTS))$$' -count=1 -timeout 600s ./database/
	@$(MAKE) --no-print-directory verify-datamigrate-schema-yugabyte

verify-yugabyte-bosun-contracts: verify-yugabyte-shared-fixture verify-yugabyte-domain-outbox-engine
	@$(CONTRACT_GO_TEST) api_webhooks yugabyte/bosun-ledger -tags schema_verify -run '^($(BOSUN_REALYB_TESTS))$$' -count=1 -timeout 1200s ./internal/integration/

verify-yugabyte-periscope-metering-contracts: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) api_analytics_query yugabyte/periscope-metering -tags schema_verify -run 'TestGeneratedQueryCatalogPrepares_RealYugabyte|TestMeteringStateTransitions_RealYugabyte' -count=1 -timeout 1200s ./internal/database/meteringdb/

verify-yugabyte-foghorn-contracts-a: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) api_balancing yugabyte/free-footprint -tags schema_verify -run '^TestFreeTierMediaFootprint_RealYugabyte$$' -count=1 -timeout 180s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_balancing yugabyte/publisher-admission -tags schema_verify -run '^($(FOGHORN_CONTROL_REALYB_TESTS))$$' -count=1 -timeout 300s ./internal/control/
	@$(CONTRACT_GO_TEST) api_balancing yugabyte/node-inventory -p 1 -tags schema_verify -run '^($(FOGHORN_INVENTORY_REALYB_TESTS))$$' -count=1 -timeout 1200s ./internal/control/
	@$(CONTRACT_GO_TEST) api_balancing yugabyte/node-presence -p 1 -tags schema_verify -run '^($(FOGHORN_PRESENCE_REALYB_TESTS))$$' -count=1 -timeout 900s ./internal/control/
	@$(CONTRACT_GO_TEST) api_balancing yugabyte/foghorn-query-catalog-a -tags schema_verify -run '$(FOGHORN_QUERY_CATALOG_REALYB_TESTS_A)' -count=1 -timeout 1200s ./internal/database/foghorndb/

verify-yugabyte-foghorn-contracts-b: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) api_balancing yugabyte/ingest-admission-wan -tags schema_verify -run '^TestPublisherAdmissionWAN_RealYugabyte$$' -v -count=1 -timeout 300s ./internal/triggers/
	@$(CONTRACT_GO_TEST) api_balancing yugabyte/foghorn-query-catalog-b -tags schema_verify -run '$(FOGHORN_QUERY_CATALOG_REALYB_TESTS_B)' -count=1 -timeout 1200s ./internal/database/foghorndb/

verify-yugabyte-foghorn-contracts: verify-yugabyte-foghorn-contracts-a verify-yugabyte-foghorn-contracts-b verify-yugabyte-foghorn-authority-contracts verify-yugabyte-foghorn-jobs-contracts

.PHONY: verify-yugabyte-foghorn-jobs-contracts
verify-yugabyte-foghorn-jobs-contracts: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) api_balancing yugabyte/foghorn-jobs -tags schema_verify -run '^($(FOGHORN_JOBS_REALYB_TESTS))$$' -count=1 -timeout 900s ./internal/jobs/

.PHONY: verify-yugabyte-foghorn-authority-contracts
verify-yugabyte-foghorn-authority-contracts: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) api_balancing yugabyte/foghorn-media-authority -tags schema_verify -run '^($(FOGHORN_MEDIA_AUTHORITY_REALYB_TESTS))$$' -count=1 -timeout 600s ./internal/mediaauthority/

verify-yugabyte-service: verify-foghorn-test-selection
	@case "$(SERVICE)" in commodore|purser|navigator|skipper|quartermaster|periscope-metering|foghorn|foghorn-authority|foghorn-jobs|lookout|bosun|network-observer) ;; *) echo "ERROR: SERVICE must be commodore, purser, navigator, skipper, quartermaster, periscope-metering, foghorn, foghorn-authority, foghorn-jobs, lookout, bosun, or network-observer"; exit 2;; esac
	@$(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory -k -j1 verify-yugabyte-$(SERVICE)-contracts $(if $(filter $(SERVICE),$(YUGABYTE_COLOCATED_SERVICES)),verify-yugabyte-distributed-$(SERVICE))

# verify-yugabyte-service as a stage name for verify-affected.
verify-yugabyte-service-%:
	$(MAKE) --no-print-directory verify-yugabyte-service SERVICE=$*

# One database's schema contract groups and its service's contracts, on one shared engine.
verify-yugabyte-database: verify-foghorn-test-selection
	@case "$(DATABASE)" in bosun|commodore|foghorn|lookout|navigator|periscope|purser|quartermaster|skipper) ;; *) echo "ERROR: DATABASE must be bosun, commodore, foghorn, lookout, navigator, periscope, purser, quartermaster, or skipper"; exit 2;; esac
	@$(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory -k -j1 verify-schema-yugabyte-unit-$(DATABASE)-compat verify-schema-yugabyte-unit-$(DATABASE)-completion verify-schema-yugabyte-unit-$(DATABASE)-preflight verify-yugabyte-$(YUGABYTE_DATABASE_SERVICE)-contracts $(if $(filter $(YUGABYTE_DATABASE_SERVICE),$(YUGABYTE_COLOCATED_SERVICES)),verify-yugabyte-distributed-$(YUGABYTE_DATABASE_SERVICE))

YUGABYTE_DATABASE_SERVICE = $(if $(filter periscope,$(DATABASE)),periscope-metering,$(DATABASE))

verify-yugabyte-ha: verify-foghorn-test-selection
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-yugabyte-ha requires a running Docker daemon"; exit 1; }
	@echo "Verifying Yugabyte RF=3 smart-driver distribution, transaction retry, node loss, and recovery (Docker)..."
	@$(CONTRACT_GO_TEST) pkg yugabyte/ha -tags yugabyte_ha -run '$(YUGABYTE_HA_TESTS)' -count=1 -timeout 900s ./database/
	@echo "Verifying that startup capability verification refuses a Yugabyte cluster with advisory locks disabled (Docker)..."
	@$(CONTRACT_GO_TEST) pkg yugabyte/capability-probes -tags schema_verify -run '^TestVerifyPostgresCapabilitiesExecutesProbes_RealYugabyte$$' -count=1 -timeout 600s ./database/

# Measures, on a three-node RF3 cluster, what the Purser admission read costs on a connection whose YSQL backend has not
# loaded its relations' catalog entries against a warm one, in a distributed and a colocated database. A measurement,
# not a contract: it logs WARMTH lines and fails only when the cluster or the query cannot run.
# YB_WARMTH_NETEM_DELAY (e.g. 1ms) adds that one-way delay to every node's egress, YB_WARMTH_TSERVER_FLAGS appends
# comma-separated tserver flags, and YB_WARMTH_ITERATIONS sets the fresh connections per layout (default 12).
measure-yugabyte-connection-warmth:
	@docker info >/dev/null 2>&1 || { echo "ERROR: measure-yugabyte-connection-warmth requires a running Docker daemon"; exit 1; }
	@cd pkg && FRAMEWORKS_YB_WARMTH_NETEM_DELAY='$(YB_WARMTH_NETEM_DELAY)' FRAMEWORKS_YB_WARMTH_TSERVER_FLAGS='$(YB_WARMTH_TSERVER_FLAGS)' FRAMEWORKS_YB_WARMTH_ITERATIONS='$(YB_WARMTH_ITERATIONS)' go test -tags yugabyte_measure -run 'TestYugabyteConnectionWarmthCost' -count=1 -timeout 1200s -v ./database/

verify-schema-clickhouse: verify-foghorn-test-selection
	@docker info >/dev/null 2>&1 || { echo "ERROR: verify-schema-clickhouse requires a running Docker daemon"; exit 1; }
	@echo "Verifying Replicated ClickHouse baseline == baseline + post-floor migrations (Docker)..."
	@FRAMEWORKS_SCHEMA_VERIFY_FROM_TAG='$(SCHEMA_VERIFY_FROM_TAG)' $(CONTRACT_GO_TEST) cli clickhouse/schema -tags schema_verify -run '$(SCHEMA_VERIFY_COMMON_TESTS)|$(SCHEMA_VERIFY_CLICKHOUSE_TESTS)' -count=1 -timeout 1200s ./pkg/provisioner/

verify-feature-registry:
	@echo "Validating docs/platform-features.yaml and checking generated renderers..."
	@cd scripts/registry && go test -count=1 ./...
	@cd scripts/registry && go run . -check
	@echo "✓ Feature registry verified"

# Regenerate the feature-registry artifacts in place (registry.json, feature-matrix.mdx,
# platform-capabilities.mdx, pkg/platformfeatures/registry_gen.go, website_marketing/src/data/status.json).
# Run this after editing docs/platform-features.yaml, then commit.
generate-feature-registry:
	@cd scripts/registry && go run .

# Marketing pricing data (website_marketing/src/data/pricing-catalog.json) is generated from
# Purser's tier catalog. Run generate-pricing-catalog after editing billing_tiers.yaml.
generate-pricing-catalog:
	@cd scripts/pricingcatalog && go run .

verify-pricing-catalog:
	@cd scripts/pricingcatalog && go test -count=1 ./...
	@cd scripts/pricingcatalog && go run . -check

# Typed service configuration. generate-config-reference rewrites the operator configuration
# reference and the CLI config schema from api_*/internal/appconfig; verify-config-annotations
# fails when they are stale, an annotation is invalid, or a migrated command reads the
# environment outside its typed config.
generate-config-reference:
	@cd scripts/configref && go run . -repo ../..

verify-config-annotations:
	@cd scripts/configref && go test -count=1 ./...
	@cd scripts/configref && go run . -check -repo ../..

# Release channels have one classifier, pkg/version.ChannelForTag, shared by the CLI and the
# release workflow (through scripts/release-channel).
verify-release-channels:
	@cd pkg && go test ./version/ -run Channel -count=1
	@cd scripts/release-channel && go test ./... -count=1
	@cd cli && go test ./internal/releases/ -run Channel -count=1

# The release workflow publishes the GitHub release and its assets through scripts/release-assets.
verify-release-assets:
	@cd scripts/release-assets && go test ./... -count=1

# The release workflow links the CI run of the tag's commit through scripts/release-ci-status, and its tests check
# that no release job waits for CI.
verify-release-ci-status:
	@cd scripts/release-ci-status && go test ./... -count=1

# The CI go paths filter lists the files Go code embeds or keeps in testdata; ci-go-filter rewrites those entries
# from go list and verify-ci-go-filter fails when they are out of date. go list sees the files the CLI embeds only
# once they are staged, so both stage them first.
.PHONY: ci-go-filter verify-ci-go-filter test-go-test-failures
ci-go-filter: cli-embed-assets
	@cd scripts/ci-go-filter && go run . -repo ../..

verify-ci-go-filter: cli-embed-assets
	@cd scripts/ci-go-filter && go test ./... -count=1 && go run . -repo ../.. -check

# test-junit prints the output of failed tests through this script.
test-go-test-failures:
	@bash scripts/test_go_test_failures.sh

.PHONY: test-swift-gql-generation
test-swift-gql-generation:
	@bash scripts/test-swift-gql-generation.sh

verify-swift-gql: test-swift-gql-generation
	@./scripts/generate-swift-gql.sh
	@git diff --exit-code -- app_mac/Sources/Gateway/GeneratedQueries.swift || { echo "GeneratedQueries.swift is stale: run make graphql-tray and commit the result"; exit 1; }

# Draft the New/Hardened/Fixes/Build/Docs sections of a release note from conventional commits.
# Usage: make release-notes-draft SINCE=v0.3.4 [NOTES_VERSION=v0.3.5]
release-notes-draft:
	@test -n "$(SINCE)" || { echo "usage: make release-notes-draft SINCE=<previous tag> [NOTES_VERSION=<new tag>]"; exit 2; }
	@cd tools/release-notes && go run . --since "$(SINCE)" --version "$(NOTES_VERSION)" --repo ../..

ci-local:
	@failed=0; \
	$(MAKE) ci-local-go || failed=1; \
	$(MAKE) ci-local-frontend || failed=1; \
	if [ $$failed -eq 1 ]; then exit 1; fi
	@echo "✓ Local CI parity checks passed"

ci-local-go:
	@echo "Running local Go CI checks..."
	@$(MAKE) lint-go
	@$(MAKE) test
	@$(MAKE) build

ci-local-frontend:
	@echo "Running local frontend CI checks..."
	pnpm lint
	pnpm run format:check
	pnpm --filter frameworks-frontend exec svelte-kit sync
	pnpm --filter frameworks-frontend gql:codegen
	pnpm test:coverage
	pnpm --filter frameworks-frontend test:components
	pnpm build

REPORTS_DIR := reports

dead-code-install:
	@echo "Installing Go dead code analysis tools..."
	go install golang.org/x/tools/cmd/deadcode@latest
	go install honnef.co/go/tools/cmd/staticcheck@latest
	go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
	@echo ""
	@echo "✓ Go dead code analysis tools installed"
	@echo "Note: knip must be installed separately (workspace dev dependency)."

dead-code-go:
	@mkdir -p $(REPORTS_DIR)
	@echo "=== Go Dead Code Analysis ==="
	@echo ""
	@echo "--- Running deadcode (unreachable functions) ---"
	@./scripts/deadcode-analysis.sh
	@echo ""
	@echo "--- Running staticcheck U1000 (unused identifiers) ---"
	@for service_dir in $(GO_SERVICES); do \
		service_name=$$(basename $$service_dir); \
		echo "Analyzing $$service_name..."; \
		if ! command -v staticcheck >/dev/null 2>&1; then \
			echo "  WARNING: staticcheck not found; skipping."; \
			echo "# ERROR: staticcheck not found; skipping." > $(REPORTS_DIR)/staticcheck-$$service_name.txt; \
			continue; \
		fi; \
		tmpfile=$$(mktemp); \
		( cd $$service_dir && staticcheck -checks="U1000" ./... > $$tmpfile 2>&1 ); \
		status=$$?; \
		grep -v '\.pb\.go:' $$tmpfile | \
			grep -v '_grpc\.pb\.go:' | \
			grep -v 'graph/generated/' \
			> $(REPORTS_DIR)/staticcheck-$$service_name.txt || true; \
		rm -f $$tmpfile; \
		if [ $$status -gt 1 ]; then \
			echo "  WARNING: staticcheck failed (exit $$status)"; \
			echo "# ERROR: staticcheck failed (exit $$status)" >> $(REPORTS_DIR)/staticcheck-$$service_name.txt; \
		fi; \
		count=$$(wc -l < $(REPORTS_DIR)/staticcheck-$$service_name.txt | tr -d ' '); \
		if [ "$$count" -gt 0 ]; then \
			echo "  Found $$count issues"; \
		else \
			echo "  No issues"; \
		fi; \
	done
	@echo ""
	@echo "Go reports saved to $(REPORTS_DIR)/"

dead-code-ts:
	@mkdir -p $(REPORTS_DIR)
	@echo "=== TypeScript Dead Code Analysis ==="
	@echo ""
	@echo "--- Running knip (comprehensive unused code finder) ---"
	@if ! command -v pnpm >/dev/null 2>&1; then \
		echo "WARNING: pnpm not found; skipping knip." ; \
		echo "# ERROR: pnpm not found; skipping knip." > $(REPORTS_DIR)/knip-report.txt; \
	elif ! pnpm exec knip --version >/dev/null 2>&1; then \
		echo "WARNING: knip not installed; skipping knip." ; \
		echo "# ERROR: knip not installed; skipping knip." > $(REPORTS_DIR)/knip-report.txt; \
	else \
		tmpjson=$$(mktemp); \
		tmptxt=$$(mktemp); \
		pnpm exec knip --config knip.json --reporter json > $$tmpjson 2>&1; \
		status=$$?; \
		cat $$tmpjson > $(REPORTS_DIR)/knip-report.json; \
		pnpm exec knip --config knip.json > $$tmptxt 2>&1 || true; \
		cat $$tmptxt > $(REPORTS_DIR)/knip-report.txt; \
		rm -f $$tmpjson $$tmptxt; \
		if [ $$status -gt 1 ]; then \
			echo "WARNING: knip failed (exit $$status)"; \
			echo "# ERROR: knip failed (exit $$status)" >> $(REPORTS_DIR)/knip-report.txt; \
		fi; \
	fi
	@echo "Report saved to $(REPORTS_DIR)/knip-report.{json,txt}"
	@echo ""
	@echo "--- Summary by category ---"
	@if [ -f $(REPORTS_DIR)/knip-report.json ]; then \
		echo "Unused files:        $$(jq '.files | length' $(REPORTS_DIR)/knip-report.json 2>/dev/null || echo 0)"; \
		echo "Unused dependencies: $$(jq '.dependencies | length' $(REPORTS_DIR)/knip-report.json 2>/dev/null || echo 0)"; \
		echo "Unused exports:      $$(jq '.exports | length' $(REPORTS_DIR)/knip-report.json 2>/dev/null || echo 0)"; \
		echo "Unused types:        $$(jq '.types | length' $(REPORTS_DIR)/knip-report.json 2>/dev/null || echo 0)"; \
	fi

dead-code-report:
	@mkdir -p $(REPORTS_DIR)
	@echo "=== Generating Consolidated Dead Code Report ==="
	@./scripts/consolidate-dead-code-report.sh > $(REPORTS_DIR)/DEAD_CODE_SUMMARY.md
	@echo "Summary report: $(REPORTS_DIR)/DEAD_CODE_SUMMARY.md"

dead-code: dead-code-go dead-code-ts dead-code-report
	@echo ""
	@echo "=== Dead Code Analysis Complete ==="
	@echo "Reports available in $(REPORTS_DIR)/"
	@echo ""
	@echo "Next steps:"
	@echo "  1. Review $(REPORTS_DIR)/DEAD_CODE_SUMMARY.md"
	@echo "  2. Investigate individual reports for details"
	@echo "  3. Create issues/PRs for confirmed dead code removal"

# ---- Ansible (collection-driven provisioning) -----------------------------
# ansible-galaxy-install   resolve collections into a local cache.
# ansible-lint-image       build the CI lint job's toolchain image if it is missing.
# ansible-lint             lint the frameworks.infra collection (in that image).
# ansible-yamllint         yamllint the collection and playbooks (in that image).
# ansible-check            syntax-check every playbook under ansible/playbooks.
# ansible-molecule         run one role's Molecule default scenario.
# provision-hello          end-to-end wiring smoke against localhost.

ANSIBLE_DIR := ansible
ANSIBLE_REQUIREMENTS_REL := requirements.yml
ANSIBLE_CACHE_REL := .cache/collections
ANSIBLE_LOCAL_TEMP := $(CURDIR)/$(ANSIBLE_DIR)/.cache/tmp
ANSIBLE_HOME := $(CURDIR)/$(ANSIBLE_DIR)/.cache/ansible-home
ANSIBLE_ENV := ANSIBLE_LOCAL_TEMP=$(ANSIBLE_LOCAL_TEMP) ANSIBLE_HOME=$(ANSIBLE_HOME)
ANSIBLE_PLAYBOOKS := $(wildcard $(ANSIBLE_DIR)/playbooks/*.yml)
ANSIBLE_COLLECTION_ROOT := $(ANSIBLE_DIR)/collections/ansible_collections/frameworks/infra
ANSIBLE_MOLECULE_IMAGE ?= geerlingguy/docker-ubuntu2404-ansible:latest
ANSIBLE_MOLECULE_ROLES := yugabyte postgres redis clickhouse kafka kafka_mirrormaker caddy nginx compose_stack node_baseline prometheus_stack privateer listmonk mistserver helmsman edge service_bootstrap
ANSIBLE_MOLECULE_ENV := $(ANSIBLE_ENV) \
	ANSIBLE_COLLECTIONS_PATH=$(CURDIR)/$(ANSIBLE_DIR)/collections:$(CURDIR)/$(ANSIBLE_DIR)/.cache/collections \
	ANSIBLE_ROLES_PATH=$(CURDIR)/$(ANSIBLE_DIR)/.cache/roles \
	MOLECULE_NO_LOG=false \
	MOLECULE_DOCKER_IMAGE=$(ANSIBLE_MOLECULE_IMAGE)

# The CI lint job's toolchain as a local image: python:3.12-slim plus
# requirements-ci-lint.txt, installed as CI installs them. The tag is a hash of
# both inputs, so a missing image or a changed input builds a new one.
ANSIBLE_LINT_IMAGE_INPUTS := $(ANSIBLE_DIR)/lint.Dockerfile $(ANSIBLE_DIR)/requirements-ci-lint.txt
ANSIBLE_LINT_IMAGE = frameworks-ansible-lint:$(shell cat $(ANSIBLE_LINT_IMAGE_INPUTS) | git hash-object --stdin | cut -c1-16)
# The repo is mounted at its host path, which carries $(ANSIBLE_DIR)/.cache, so
# ANSIBLE_ENV and the cd into $(ANSIBLE_DIR) work unchanged. The tools run as the
# host uid, with HOME (the ansible-compat cache) under $(ANSIBLE_DIR)/.cache.
ANSIBLE_LINT_HOME := $(CURDIR)/$(ANSIBLE_DIR)/.cache/lint-home
ANSIBLE_LINT_RUN = docker run --rm --init --user "$$(id -u):$$(id -g)" \
	-v "$(CURDIR):$(CURDIR)" -w "$$(/bin/pwd -P)" -e HOME=$(ANSIBLE_LINT_HOME) $(ANSIBLE_LINT_IMAGE)
# Every Ansible tool a target runs, the collection and role install included, runs in that image,
# never with the host's ansible-core, whose version the pinned collections may refuse.
ANSIBLE_RUN = $(ANSIBLE_LINT_RUN)

ansible-lint-image:
	@mkdir -p $(ANSIBLE_DIR)/$(ANSIBLE_CACHE_REL) $(ANSIBLE_DIR)/.cache/roles $(ANSIBLE_LOCAL_TEMP) $(ANSIBLE_HOME) $(ANSIBLE_LINT_HOME)
	@image='$(ANSIBLE_LINT_IMAGE)'; \
	if docker image inspect "$$image" >/dev/null 2>&1; then \
		echo "=== Using $$image ==="; \
	else \
		echo "=== Building $$image ==="; \
		tar -cf - -C $(ANSIBLE_DIR) lint.Dockerfile requirements-ci-lint.txt | docker build -f lint.Dockerfile -t "$$image" -; \
	fi

ansible-galaxy-install: ansible-lint-image
	@echo "=== Installing Ansible collections ==="
	@mkdir -p $(ANSIBLE_DIR)/$(ANSIBLE_CACHE_REL) $(ANSIBLE_DIR)/.cache/roles $(ANSIBLE_LOCAL_TEMP) $(ANSIBLE_HOME)
	$(CURDIR)/scripts/ansible-galaxy-cached.sh $(ANSIBLE_RUN) env $(ANSIBLE_ENV) $(CURDIR)/scripts/ansible-galaxy-deps.sh

ansible-lint: ansible-galaxy-install
	@echo "=== Linting frameworks.infra collection ==="
	cd $(ANSIBLE_DIR) && $(ANSIBLE_RUN) env $(ANSIBLE_ENV) ansible-lint --profile=production \
		collections/ansible_collections/frameworks/infra

ansible-yamllint: ansible-lint-image
	@echo "=== yamllint on ansible tree ==="
	cd $(ANSIBLE_DIR) && $(ANSIBLE_RUN) yamllint -s collections/ansible_collections/frameworks/infra playbooks

ansible-test: ansible-galaxy-install ansible-check ansible-lint ansible-yamllint
	@echo "=== ansible test suite complete ==="

# Syntax check each playbook. ANSIBLE_COLLECTIONS_PATH deliberately not set —
# ansible.cfg [defaults] collections_path already lists the source tree first
# (./collections) followed by the install cache (./.cache/collections), so
# exporting the env var would clobber that ordering and lose the source.
ansible-check: ansible-galaxy-install
	@echo "=== Syntax-checking playbooks ==="
	@for pb in $(ANSIBLE_PLAYBOOKS); do \
		echo "  $$pb"; \
		relpb=$${pb#$(ANSIBLE_DIR)/}; \
		( cd $(ANSIBLE_DIR) && \
		  $(ANSIBLE_ENV) ansible-playbook --syntax-check "$$relpb" \
			-i localhost, -c local \
		) || exit 1; \
	done

ansible-molecule: ansible-molecule-run

# Molecule's dependency step asks Galaxy for community.docker unless the
# collections are already installed, so the run installs them first.
ansible-molecule-run: ansible-galaxy-install ansible-molecule-role

ansible-molecule-role:
ifndef ROLE
	$(error ROLE is required, e.g. make ansible-molecule ROLE=postgres)
endif
	@test -d "$(ANSIBLE_COLLECTION_ROOT)/roles/$(ROLE)/molecule/default" || \
		(echo "No molecule/default scenario for ROLE=$(ROLE)" >&2; exit 1)
	@# The role's released artifact variables, as the CI molecule job exports them; one already set in the
	@# environment is left out, so it wins. The values carry no spaces.
	artifacts="$$(cd $(CURDIR)/cli && go run . molecule-artifacts $(ROLE))" || exit 1; \
	cd $(ANSIBLE_COLLECTION_ROOT)/roles/$(ROLE) && env $$artifacts $(ANSIBLE_MOLECULE_ENV) molecule test -s default

ansible-molecule-all: ansible-galaxy-install
	@for role in $(ANSIBLE_MOLECULE_ROLES); do \
		echo "=== Molecule $$role ==="; \
		$(MAKE) ansible-molecule-role ROLE=$$role || exit 1; \
	done

provision-hello: ansible-galaxy-install
	@echo "=== Running hello-role smoke test ==="
	cd cli && go run ./internal/ansiblesmoke \
		-requirements ../$(ANSIBLE_DIR)/$(ANSIBLE_REQUIREMENTS_REL) \
		-playbook ../$(ANSIBLE_DIR)/playbooks/hello.yml \
		-cache-dir ../$(ANSIBLE_DIR)/$(ANSIBLE_CACHE_REL)

# Regional probes are manually deployable; the coordinator owns the shared inventory.
.PHONY: test-network-observer test-network-prober-install build-bin-network-observer build-bin-network-prober verify-network-observer-db verify-yugabyte-network-observer-contracts
verify-network-observer-db: verify-network-observer-inbox-expansion
	@$(CONTRACT_GO_TEST) api_network_observer postgres/network-observer -tags schema_verify -run 'TestObserverReplayRollbackAndRestart_RealPG|TestObserverReceiptDoesNotWaitForScheduler_RealPG|TestObserverInboxPoisonIsolation_RealPG|TestObserverInboxBulkPreservesBytesAndPartialConflicts_RealPG|TestObserverWorkRefreshesRegionAndGeography_RealPG|TestRegisteredProberRefreshesGeoIP_RealPG|TestObserverMetricsContract_RealPG|TestObserverInboxEvidencePrune_RealPG' -count=1 -timeout 300s ./internal/coordinator/

verify-yugabyte-network-observer-contracts: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) api_network_observer yugabyte/network-observer -tags schema_verify -run 'TestObserverReplayRollbackAndRestart_RealYugabyte|TestObserverInboxPoisonIsolation_RealYugabyte|TestObserverInboxBulkPreservesBytesAndPartialConflicts_RealYugabyte|TestObserverInboxEvidencePrune_RealYugabyte' -count=1 -timeout 300s ./internal/coordinator/

test-network-observer:
	$(call run-go-tests,network-observer,api_network_observer)

.PHONY: verify-network-map-geo
verify-network-map-geo:
	@$(CONTRACT_GO_TEST) api_analytics_query clickhouse/network-map-geo -tags schema_verify -run '^TestOrchestratorGeo(Fallback|HistoryIsolation)_RealClickHouse$$' -count=1 -timeout 300s ./internal/grpc/

.PHONY: test-network-map
test-network-map:
	pnpm --dir website_marketing exec node --test src/lib/orchestratorLocation.test.js

.PHONY: verify-network-observer-metrics
verify-network-observer-metrics:
	@$(CONTRACT_GO_TEST) api_network_observer postgres/network-observer-metrics -tags schema_verify -run '^TestObserverMetricsContract_RealPG$$' -count=1 -timeout 180s ./internal/coordinator/

.PHONY: verify-network-observer-yugabyte
verify-network-observer-yugabyte:
	@$(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory verify-yugabyte-network-observer-contracts

.PHONY: verify-network-observer-inbox-expansion
verify-network-observer-inbox-expansion:
	@$(CONTRACT_GO_TEST) api_network_observer postgres/network-observer-inbox-expansion -tags schema_verify -run '^TestObserverInboxOutputExpansionMakesProgress_RealPG$$' -count=1 -timeout 300s ./internal/coordinator/

.PHONY: verify-network-observer-inbox
verify-network-observer-inbox:
	@$(CONTRACT_GO_TEST) api_network_observer postgres/network-observer-inbox -tags schema_verify -run 'TestObserverReceipt.*_RealPG|TestObserverInbox(Poison|Bulk|Output|EvidencePrune).*_RealPG|TestObserverWork.*_RealPG|TestRegisteredProberRefreshesGeoIP_RealPG|TestObserverMetricsContract_RealPG' -count=1 -timeout 300s ./internal/coordinator/

.PHONY: verify-network-observer-load
verify-network-observer-load:
	@FRAMEWORKS_NETWORK_LOAD_RECORDS=$${FRAMEWORKS_NETWORK_LOAD_RECORDS:-70000} $(CONTRACT_GO_TEST) api_network_observer postgres/network-observer-load -tags schema_verify -run '^TestObserverInboxBacklogLoad_RealPG$$' -v -count=1 -timeout 2100s ./internal/coordinator/
test-network-prober-install: build-bin-network-prober
	./scripts/test-network-prober-install.sh
build-bin-network-observer:
	@mkdir -p bin
	cd api_network_observer && go build $(GO_TAG_FLAGS) $(call component_ldflags,network-observer,api_network_observer) -o ../bin/network-observer ./cmd/network-observer
build-bin-network-prober:
	@mkdir -p bin
	cd api_network_observer && go build $(GO_TAG_FLAGS) $(call component_ldflags,network-prober,api_network_observer) -o ../bin/network-prober ./cmd/network-prober

# Focused real-engine coverage for payment-failure/cancellation fallback.
.PHONY: verify-purser-free-fallback-test-selection
verify-purser-free-fallback-test-selection:
	@./scripts/check-go-test-selection.sh api_billing ./internal/grpc '$(PURSER_FREE_FALLBACK_GRPC_REALPG_TESTS)' '^Test(FreeFallback|MollieCancellation|MollieFallback|ProviderFailureUnderGrant|PaymentFailureMoves|OperatorGrantHolds).*_RealPG$$'
	@./scripts/check-go-test-selection.sh api_billing ./internal/handlers '$(PURSER_FREE_FALLBACK_HANDLERS_REALPG_TESTS)' '^Test(FreeFallback|StripeSubscriptionEnd|PaymentFailureGrace|FailedMollieInstallment|GraceNeverStarts|MollieCancellation|ReplacedMollieFailure).*_RealPG$$'

# Downgrade carried to the provider, its applier and held-downgrade recovery.
# Every downgrade-family test in each package must be listed.
.PHONY: verify-purser-tier-downgrade-test-selection test-purser-tier-downgrade
verify-purser-tier-downgrade-test-selection:
	@./scripts/check-go-test-selection.sh api_billing ./internal/handlers '$(PURSER_TIER_DOWNGRADE_HANDLERS_REALPG_TESTS)' '^Test(TierDowngrade|TierSync|TierMovedDuring|UnconfirmedDowngrade|HeldConfirmedDowngrades|HeldDowngradeRecovery|CancelledStage|CancelledDowngrade|CancelledMollieDowngrade|AppliedFreeDowngrade|AppliedPaidDowngrade|RepeatDowngrade|RepeatMollieDowngrade|FencedStripeEvent|ProviderDisagreement|StripeDeletedEventDuringTheStop|SuspendedMollieSubscription|UpgradeWaitsForAnUnfinishedProviderStep|TenantClosureWritesOffCollectionCarry).*_RealPG$$'
	@./scripts/check-go-test-selection.sh api_billing ./internal/grpc '$(PURSER_TIER_DOWNGRADE_GRPC_REALPG_TESTS)' '^Test(ChangeBillingTierQueues|FreeDowngrade|FreeStop|Repoint|ConfirmedDowngrade|MoveToFreeWrites|TierDowngrade).*_RealPG$$'

test-purser-tier-downgrade:
	@$(CONTRACT_GO_TEST) api_billing postgres/purser-tier-downgrade-provider -tags schema_verify -run '^($(PURSER_TIER_DOWNGRADE_PROVIDER_TESTS))$$' -count=1 -timeout 600s ./internal/handlers/
	@$(CONTRACT_GO_TEST) api_billing postgres/purser-tier-downgrade-apply -tags schema_verify -run '^($(PURSER_TIER_DOWNGRADE_APPLY_TESTS))$$' -count=1 -timeout 600s ./internal/handlers/
	@$(CONTRACT_GO_TEST) api_billing postgres/purser-tier-downgrade-grpc -tags schema_verify -run '^($(PURSER_TIER_DOWNGRADE_GRPC_REALPG_TESTS))$$' -count=1 -timeout 600s ./internal/grpc/

.PHONY: test-purser-free-fallback
test-purser-free-fallback:
	@$(CONTRACT_GO_TEST) api_billing postgres/purser-free-fallback -tags schema_verify -run '$(PURSER_FREE_FALLBACK_GRPC_REALPG_TESTS)' -count=1 -timeout 600s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_billing postgres/purser-free-fallback-provider -tags schema_verify -run '$(PURSER_FREE_FALLBACK_HANDLERS_REALPG_TESTS)' -count=1 -timeout 600s ./internal/handlers/

# Executes an exported Go example in snippet recording-fixture tests.
.PHONY: test-sdk-go-snippet
test-sdk-go-snippet:
	@test -n "$(SDK_SNIPPET_FILE)" || { echo "Set SDK_SNIPPET_FILE"; exit 1; }
	@cd sdk_go && go run "$(SDK_SNIPPET_FILE)"

.PHONY: test-tenant-alias-playback
test-tenant-alias-playback:
	@bash scripts/test-tenant-alias-playback.sh

.PHONY: verify-hosted-alias-ingress
verify-hosted-alias-ingress:
	@./scripts/test-hosted-alias-ingress.sh

.PHONY: verify-datamigrate-schema
verify-datamigrate-schema:
	@$(CONTRACT_GO_TEST) pkg postgres/data-migration-schema -tags schema_verify -run 'TestConcurrentLedgerInitialization_RealPG' -count=1 -timeout 120s ./datamigrate/

.PHONY: verify-datamigrate-schema-engines verify-datamigrate-schema-yugabyte
verify-datamigrate-schema-engines: verify-datamigrate-schema
	@$(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory verify-datamigrate-schema-yugabyte

verify-datamigrate-schema-yugabyte: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) pkg yugabyte/data-migration-schema -tags schema_verify -run 'TestConcurrentLedgerInitialization_RealYugabyte' -count=1 -timeout 120s ./datamigrate/

.PHONY: verify-stream-ingest-api-db
verify-stream-ingest-api-db:
	@$(CONTRACT_GO_TEST) api_balancing postgres/stream-ingest-api -tags schema_verify -run '^(TestStreamLifecycleDomainEvents|TestPullIngestSessions|TestStreamIngestStates)_RealPG$$' -count=1 -timeout 240s ./internal/control/

.PHONY: verify-stream-media-api-db verify-stream-media-api-yugabyte verify-yugabyte-stream-media-api
verify-stream-media-api-db:
	@$(CONTRACT_GO_TEST) api_control postgres/stream-media-api -tags schema_verify -run '^TestStreamMediaCatalog_RealPG$$' -count=1 -timeout 180s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_balancing postgres/saved-chapter-api -tags schema_verify -run '^TestSavedDVRChapterConnection_RealPG$$' -count=1 -timeout 180s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_balancing postgres/recording-capture-watermark -tags schema_verify -run '^TestRecordingCaptureWatermark_RealPG$$' -count=1 -timeout 180s ./internal/jobs/
verify-stream-media-api-yugabyte:
	@$(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory verify-yugabyte-stream-media-api
verify-yugabyte-stream-media-api: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) api_control yugabyte/stream-media-api -tags schema_verify -run '^TestStreamMediaCatalog_RealYugabyte$$' -count=1 -timeout 180s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_balancing yugabyte/saved-chapter-api -tags schema_verify -run '^TestSavedDVRChapterConnection_RealYugabyte$$' -count=1 -timeout 180s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_balancing yugabyte/recording-capture-watermark -tags schema_verify -run '^TestRecordingCaptureWatermark_RealYugabyte$$' -count=1 -timeout 180s ./internal/jobs/

FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestIngestDisconnectFencesPendingPublisher_RealPG|TestPublisherAdmissionEventsCarrySessionIDs_RealPG
FOGHORN_CONTROL_REALYB_TESTS := $(FOGHORN_CONTROL_REALYB_TESTS)|TestIngestDisconnectFencesPendingPublisher_RealYugabyte
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestNodeUpdateStateConditionalSaves_RealPG
FOGHORN_CONTROL_REALYB_TESTS := $(FOGHORN_CONTROL_REALYB_TESTS)|TestNodeUpdateStateConditionalSaves_RealYugabyte
FOGHORN_GRPC_REALPG_TESTS := $(FOGHORN_GRPC_REALPG_TESTS)|TestSavedDVRChapterConnection_RealPG|TestClaimedIngestStopEventIsDurableOnce_RealPG
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestRecordingCaptureWatermark_RealPG
FOGHORN_JOBS_REALYB_TESTS := $(FOGHORN_JOBS_REALYB_TESTS)|TestRecordingCaptureWatermark_RealYugabyte
COMMODORE_ACCOUNT_LIFECYCLE_REALPG_TESTS := $(COMMODORE_ACCOUNT_LIFECYCLE_REALPG_TESTS)|TestIngestStopDurability_RealPG|TestRotateAndEndAtomicity_RealPG

.PHONY: verify-ingest-stop-api-db verify-ingest-stop-api-yugabyte verify-yugabyte-ingest-stop-api
verify-ingest-stop-api-db:
	@$(CONTRACT_GO_TEST) api_control postgres/ingest-stop-api -tags schema_verify -run '^(TestIngestStopDurability|TestRotateAndEndAtomicity)_RealPG$$' -count=1 -timeout 240s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_balancing postgres/ingest-stop-execution -tags schema_verify -run '^(TestIngestDisconnectFencesPendingPublisher|TestPublisherAdmissionEventsCarrySessionIDs)_RealPG$$' -count=1 -timeout 240s ./internal/control/
	@$(CONTRACT_GO_TEST) api_balancing postgres/ingest-stop-events -tags schema_verify -run '^TestClaimedIngestStopEventIsDurableOnce_RealPG$$' -count=1 -timeout 180s ./internal/grpc/
verify-ingest-stop-api-yugabyte:
	@$(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory verify-yugabyte-ingest-stop-api
verify-yugabyte-ingest-stop-api: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) api_control yugabyte/ingest-stop-api -tags schema_verify -run '^(TestIngestStopDurability|TestRotateAndEndAtomicity)_RealYugabyte$$' -count=1 -timeout 240s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_balancing yugabyte/ingest-stop-execution -tags schema_verify -run '^(TestIngestDisconnectFencesPendingPublisher)_RealYugabyte$$' -count=1 -timeout 240s ./internal/control/
	@$(CONTRACT_GO_TEST) api_balancing yugabyte/ingest-stop-events -tags schema_verify -run '^TestClaimedIngestStopEventIsDurableOnce_RealYugabyte$$' -count=1 -timeout 180s ./internal/grpc/

# The Foghorn and Commodore lists above already run the other tests of
# verify-stream-media-api-db and verify-ingest-stop-api-db.
MIGRATION_CONTRACTS += postgres/stream-media-api
MC_postgres/stream-media-api = api_control -tags schema_verify -run '^TestStreamMediaCatalog_RealPG$$' -count=1 -timeout 180s ./internal/grpc/
verify-yugabyte-foghorn-contracts: verify-yugabyte-stream-media-api verify-yugabyte-ingest-stop-api

FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestReviewPublisherDrainRetryBudgetIsTerminal_RealPG|TestReviewPublisherDrainAcknowledgementIsTenantBound_RealPG
FOGHORN_GRPC_REALPG_TESTS := $(FOGHORN_GRPC_REALPG_TESTS)|TestReviewNaturalEndDoesNotEmitPlatformDisconnect_RealPG

FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestReviewRound2LegacyPublisherDrainAcknowledgement_RealPG|TestReviewRound2TeardownAcknowledgementIsTenantBound_RealPG|TestIncompleteOfflineEffectResetsAttemptBudget_RealPG|TestReviewRound2ObsoleteDrainRetryIndexIsAbsent_RealPG

FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestReviewRound2AmbiguousLegacyAcknowledgementIsRefused_RealPG

FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestProcessingMemoryRequirementAndWaiting_RealPG



.PHONY: test-stack-livepeer-memory-probe
test-stack-livepeer-memory-probe:
	python3 scripts/stack/test_livepeer_memory_probe.py

FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestMemoryDeferralSurvivesTenMinutesAndCompletes_RealPG
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestClusterCannotFitLadderFailsJobAndUpload_RealPG|TestProcessingUploadDeadlineAndDeletedArtifactRecovery_RealPG|TestProcessingMemoryMigrationReruns_RealPG|TestAvailabilityDeferralHasNoTimeout_RealPG

FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestProcessingMemoryReportsCannotCrossTenant_RealPG
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestUploadDeadlineUsesElapsedTimeAcrossTimeZones_RealPG
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestPinnedSourceHealthFailureKeepsQueuedJob_RealPG
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestExpiringClipsAndOtherJobsAreClaimedInTurn_RealPG

FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestCompletedProcessingJobClearsRetryReason_RealPG|TestImportUploadCompletedWhenSourceStaged_RealPG|TestProcessingFailureReachesFailed_RealPG|TestFailedUploadKeepsItsStoredFile_RealPG|TestProcessingProgressWatchdogClock_RealPG|TestSourceStallRetriesOutsideRetryBudget_RealPG|TestStoredUploadOutlivesLongSourceStall_RealPG

FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestMemoryDeferralDoesNotExpireAfterFortyMinutes_RealPG

FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestOldestMemoryWaiterHoldsNodeUntilActualAdmission_RealPG|TestProcessingClaimKeepsFIFOAcrossArtifactTypes_RealPG|TestCatalogProjectionQueueReasonsPreservePageAndTenant_RealPG|TestProcessingReservationHistoryPurgePreservesClearFence_RealPG
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestR9ReservationLeavesDisconnectedNode_RealPG|TestR9RevertedJobsDoNotStarveYoungerJob_RealPG|TestR9NodePinnedClipWithGoneSourceTerminates_RealPG|TestR9MemoryWaitKeepsStandingAcrossRoutingReasons_RealPG|TestR9ClusterWaitDoesNotAgeMemoryFairness_RealPG|TestR9EveryJobTypeExpiresWithUnknownCapacity_RealPG|TestR9FreshThumbnailOfOldVODRetainsJobDeadline_RealPG|TestR9ReadyThumbnailRetainsMemoryReservationEligibility_RealPG|TestR9OlderReadyThumbnailBlocksYoungerReservation_RealPG
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestProcessingStartReleasesWaitersWithoutAdmission_RealPG|TestProcessingMemoryRetryClearsPreviousAdmission_RealPG|TestPinnedSourceDisconnectDoesNotFailQueuedClips_RealPG|TestDispatchFailureEmitsOwnQueueReason_RealPG|TestRevertedJobsDoNotStarveYoungerJobDuringCapacityChurn_RealPG|TestCapacityWakeKeepsDispatchBackoffAndWakesCapacityWaits_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestQueueDeferralCannotCrossTenant_RealPG

FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestProcessingAdmissionInvalidatesQueuedCatalogReason_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestAdmissionInfrastructureOutagePreservesRetries_RealPG

COMMODORE_QUERY_CATALOG_REALPG_TESTS := $(COMMODORE_QUERY_CATALOG_REALPG_TESTS)|TestProcessingCatalogFilterIncludesQueuedReason_RealPG

FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestKeptSourceIsCountedOnceWhileProcessing_RealPG

FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestDVRAndThumbnailCutoffsPreserveElapsedTime_RealPG

FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestRetainedOriginalIsBilledAndCountedOnceWhileStillActive_RealPG

FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestThumbnailRecoveryContinuesPastAFailingAttempt_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestThumbnailCleanupCostIsIndependentOfHistory_RealPG|TestThumbnailRecoverySelectionsLeaveDisplacedAttemptsUnread_RealPG|TestManagedStreamListReadsOnlyManagedStreams_RealPG
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestThumbnailCleanupOutrunsLiveVersions_RealPG|TestThumbnailCleanupLogsOnlyRealFailures_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestNodeUpdateStateChainedSaves_RealPG
FOGHORN_CONTROL_REALYB_TESTS := $(FOGHORN_CONTROL_REALYB_TESTS)|TestNodeUpdateStateChainedSaves_RealYugabyte
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestNodeUpdateAttemptStart_RealPG|TestUnmatchedResultIsSavedBeforeAck_RealPG
FOGHORN_CONTROL_REALYB_TESTS := $(FOGHORN_CONTROL_REALYB_TESTS)|TestNodeUpdateAttemptStart_RealYugabyte|TestUnmatchedResultIsSavedBeforeAck_RealYugabyte
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestNodeUpdateResultRetentionKeepsTheNewestOfEachAttempt_RealPG
FOGHORN_QUERY_CATALOG_REALPG_TESTS := $(FOGHORN_QUERY_CATALOG_REALPG_TESTS)|TestRetryFailedNodeUpdate_RealPG
FOGHORN_QUERY_CATALOG_REALYB_TESTS_B := $(FOGHORN_QUERY_CATALOG_REALYB_TESTS_B)|TestRetryFailedNodeUpdate_RealYugabyte
FOGHORN_QUERY_CATALOG_REALYB_TESTS := $(FOGHORN_QUERY_CATALOG_REALYB_TESTS)|TestRetryFailedNodeUpdate_RealYugabyte
FOGHORN_QUERY_CATALOG_REALPG_TESTS := $(FOGHORN_QUERY_CATALOG_REALPG_TESTS)|TestCountOpenNodeUpdatesInCluster_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestNodeModeVersionedWrites_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestChapterFinalizeNodeHoldsJobAfterAttemptEnds_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestChapterFinalizeSlotDemand_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestReplacedCopyDropLedgerAndRelayCaches_RealPG|TestReplacedVersionFanoutIsDurable_RealPG
FOGHORN_CONTROL_REALPG_TESTS := $(FOGHORN_CONTROL_REALPG_TESTS)|TestRecordedRestoreNeverOpensTheRequeue_RealPG|TestSettleRecordsTheRestoresBeforeIt_RealPG|TestPlanOffersTheStoredCopiesOfARestoredChapter_RealPG|TestSegmentRepairRefusesAnErasedAccount_RealPG|TestUnrecordedRestoreListingNamesTheLatestUnrecordedRestore_RealPG|TestNoRestoreIsUnrecordedBeforeARecordedOne_RealPG|TestEdgeRequestExpiryRemovesABoundedBatchOfOldRequests_RealPG
FOGHORN_QUERY_CATALOG_REALPG_TESTS := $(FOGHORN_QUERY_CATALOG_REALPG_TESTS)|TestNotStartedMistRetriesAreBoundedAndSurviveRestart_RealPG
FOGHORN_QUERY_CATALOG_REALYB_TESTS_B := $(FOGHORN_QUERY_CATALOG_REALYB_TESTS_B)|TestNotStartedMistRetriesAreBoundedAndSurviveRestart_RealYugabyte
FOGHORN_QUERY_CATALOG_REALYB_TESTS := $(FOGHORN_QUERY_CATALOG_REALYB_TESTS)|TestNotStartedMistRetriesAreBoundedAndSurviveRestart_RealYugabyte
QUARTERMASTER_EDGE_UPDATES_REALPG_TESTS := TestReleaseTargetShowsAControlCellSwitch_RealPG
QUARTERMASTER_EDGE_UPDATES_REALPG_TESTS := $(QUARTERMASTER_EDGE_UPDATES_REALPG_TESTS)|TestClusterEdgeUpdateHold_RealPG

.PHONY: verify-freeze-retry-db
verify-freeze-retry-db:
	@$(CONTRACT_GO_TEST) api_balancing postgres/freeze-retry -tags schema_verify -run '^Test(FreezeRetryAgesAttemptInsteadOfInventory|DeferredFreezeLetsNewerArtifactsFreeze)_RealPG$$' -count=1 -timeout 180s ./internal/jobs/

FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestFreezeRetryAgesAttemptInsteadOfInventory_RealPG|TestDeferredFreezeLetsNewerArtifactsFreeze_RealPG

.PHONY: verify-operator-credit-reference-db
verify-operator-credit-reference-db:
	@$(CONTRACT_GO_TEST) api_billing postgres/operator-credit-reference -tags schema_verify -run '^Test(OperatorCredit(ReferenceRejectsChangedMoney|BlocksCardRefundOfEarlierInvoice|WaitsForARefundInProgress|RefusesUnknownRefund)|CardRefundBlocksLaterOperatorCredit)_RealPG$$' -count=1 -timeout 180s ./internal/grpc/

PURSER_PRESENTMENT_GRPC_REALPG_TESTS := $(PURSER_PRESENTMENT_GRPC_REALPG_TESTS)|TestOperatorCreditReferenceRejectsChangedMoney_RealPG|TestOperatorCreditBlocksCardRefundOfEarlierInvoice_RealPG|TestCardRefundBlocksLaterOperatorCredit_RealPG|TestOperatorCreditWaitsForARefundInProgress_RealPG|TestOperatorCreditRefusesUnknownRefund_RealPG

.PHONY: verify-funded-free-db
verify-funded-free-db:
	@$(CONTRACT_GO_TEST) api_billing postgres/funded-free -tags schema_verify -run '^TestFundedFree.*_RealPG$$' -count=1 -timeout 180s ./internal/handlers/
PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestFundedFreeActivatesCanonicalPAYG_RealPG

.PHONY: verify-subscription-terms-db
verify-subscription-terms-db:
	@$(CONTRACT_GO_TEST) api_billing postgres/subscription-terms -tags schema_verify -run '^TestSubscriptionLifecycleRepository_RealPG$$' -count=1 -timeout 180s ./internal/grpc/

PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestFundedFreePreservesNonEligibleAccounts_RealPG
.PHONY: test-billing-repair-ui
test-billing-repair-ui:
	pnpm --filter frameworks-frontend test src/lib/components/admin/billing-repair.test.ts

.PHONY: verify-prepaid-preference-db
verify-prepaid-preference-db:
	@$(CONTRACT_GO_TEST) api_billing postgres/prepaid-preference -tags schema_verify -run '^TestExplicitFreeRetainsCreditUntilPAYGOptIn_RealPG$$' -count=1 -timeout 180s ./internal/grpc/
PURSER_PRESENTMENT_GRPC_REALPG_TESTS := $(PURSER_PRESENTMENT_GRPC_REALPG_TESTS)|TestExplicitFreeRetainsCreditUntilPAYGOptIn_RealPG

.PHONY: verify-large-vod-playback
verify-large-vod-playback:
	@$(MAKE) --no-print-directory test-pkg GO_TAG_FLAGS=-tags=media_verify GO_TEST_PACKAGES=./mist GO_TEST_FLAGS='-run TestLargeVODPlayback_RealMist -v -timeout 600s'

PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestFundedFreeMigrationActivatesLegacyCredit_RealPG

.PHONY: verify-invoice-intent-outcome-db
verify-invoice-intent-outcome-db:
	@$(CONTRACT_GO_TEST) api_billing postgres/invoice-intent-outcome -tags schema_verify -run '^Test.*InvoiceIntent.*_RealPG$$' -count=1 -timeout 180s ./internal/handlers/
PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestConfirmedInvoiceIntentCannotReopen_RealPG

PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestInvoiceIntentReconciliationRequiresExactConfirmedEvidence_RealPG
PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestPaymentRetryNeverChargesAnOldPayment_RealPG

PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestFundedFreeExhaustionReturnsEligibleAccount_RealPG|TestFundedFreeExhaustionPreservesIneligibleAccounts_RealPG|TestFundedFreeAllowanceSurvivesFundingCycle_RealPG
PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestInvoiceCheckoutNeverReplacesAnotherPayment_RealPG
PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestWebhookClaimInProgressKeepsInboxItem_RealPG
PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestMollieLookupFailureKeepsNotification_RealPG
PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestStripeTenantLookupFailureKeepsEvent_RealPG|TestStripeInvoicePaidRecordedOnceAcrossImportRetries_RealPG
PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestStripeDisputeCloseReversesOnlyWithdrawnFunds_RealPG
PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestPayNeverReplacesAPaymentTheProviderStillHolds_RealPG|TestLateProviderConfirmationOfAFailedPaymentIsRecorded_RealPG
PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestSuspensionIgnoresABalanceThatWasCreditedSince_RealPG|TestCryptoDepositReactivatesSuspendedTenant_RealPG|TestX402ReconcilerCreditReactivatesSuspendedTenant_RealPG
PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestSecondDisputeAfterReinstatementReversesOnce_RealPG|TestDisputeAfterPartialRefundRecordsRemainder_RealPG|TestStripeTopupDisputeReinstatedRestoresWallet_RealPG
PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestWithdrawnClusterCheckoutNeverActivates_RealPG
PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestStripeTaxedTopupDisputeReinstatedReissuesTheAdvance_RealPG
PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestStripeRefundFailedRestoresInvoicePayment_RealPG|TestStripeRefundFailedBeforeItWasBookedMovesNoMoney_RealPG|TestStripeTaxedTopupRefundFailedReturnsCreditAndAdvance_RealPG|TestStripeRefundFailedReturnsOperatorClawback_RealPG|TestStripeTopupRecordsItsCardAtSettlement_RealPG|TestMollieRefundFailedRestoresInvoicePayment_RealPG
PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestStripeChargeRefundedBooksRefundsFromTheRefundsAPI_RealPG|TestStripeRefundPendingThenSucceededBooksOnce_RealPG|TestStripeRefundFailureBeforeItsSuccessMovesNoMoney_RealPG|TestStripeTopupRefundEventsDebitTheWalletOnce_RealPG|TestStripeTaxedTopupRefundEventBooksOnce_RealPG
PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestStripeTopupCardCommitsWithItsSettlement_RealPG
PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestReturnOperatorCreditClawbacksCancelsEachClawbackOnce_RealPG
PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestFailedRefundHoldsAnAccrualWhoseClawbackRecordedNoStatus_RealPG|TestFailedRefundReturnsAHeldAccrualToHeld_RealPG|TestFailedRefundOfAPaidOutClawbackOwesTheOperatorAgain_RealPG
PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestStripeOperatorInvoiceRefundFailedNamesTheRefundedRecords_RealPG
PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestTierUpgradeAsksTheVATServiceWithoutHoldingTheTenant_RealPG|TestClusterActivationGrantLeavesTheTenantFree_RealPG
PURSER_PRESENTMENT_GRPC_REALPG_TESTS := $(PURSER_PRESENTMENT_GRPC_REALPG_TESTS)|TestUnknownFinalChargeOnFreeKeepsTheAccountUnchanged_RealPG

COMMODORE_ACCOUNT_LIFECYCLE_REALPG_TESTS := $(COMMODORE_ACCOUNT_LIFECYCLE_REALPG_TESTS)|TestTenantFreeEligibility_RealPG
.PHONY: verify-funded-account-policy-db
verify-funded-account-policy-db: verify-funded-free-db
	@$(CONTRACT_GO_TEST) api_control postgres/free-eligibility -tags schema_verify -run '^Test(TenantFreeEligibility|FreeEligibilityOwnerCellsAndPendingCreation)_RealPG$$' -count=1 -timeout 180s ./internal/grpc/

.PHONY: verify-funded-account-policy-yugabyte verify-funded-account-policy-yugabyte-contracts
verify-funded-account-policy-yugabyte:
	@$(YUGABYTE_FIXTURE) $(MAKE) --no-print-directory verify-funded-account-policy-yugabyte-contracts
verify-funded-account-policy-yugabyte-contracts: verify-yugabyte-shared-fixture
	@$(CONTRACT_GO_TEST) api_balancing yugabyte/media-recovery-ownership -tags schema_verify -run '^TestMediaRecoveryExpiryOwnership_RealYugabyte$$' -count=1 -timeout 180s ./internal/jobs/
	@$(CONTRACT_GO_TEST) api_balancing yugabyte/free-footprint-focused -tags schema_verify -run '^TestFreeTierMediaFootprint_RealYugabyte$$' -count=1 -timeout 180s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_control yugabyte/free-eligibility-focused -tags schema_verify -run '^Test(TenantFreeEligibility|FreeEligibilityOwnerCellsAndPendingCreation)_RealYugabyte$$' -count=1 -timeout 180s ./internal/grpc/

.PHONY: verify-free-resource-footprint-db
verify-free-resource-footprint-db:
	@$(CONTRACT_GO_TEST) api_balancing postgres/free-footprint -tags schema_verify -run '^TestFreeTierMediaFootprint_RealPG$$' -count=1 -timeout 180s ./internal/grpc/
FOGHORN_GRPC_REALPG_TESTS := $(FOGHORN_GRPC_REALPG_TESTS)|TestFreeTierMediaFootprint_RealPG
FOGHORN_GRPC_REALPG_TESTS := $(FOGHORN_GRPC_REALPG_TESTS)|TestInspectAsset_RealPG
FOGHORN_GRPC_REALPG_TESTS := $(FOGHORN_GRPC_REALPG_TESTS)|TestTenantMediaExport_RealPG|TestOperatorRetentionGuardsExpiry_RealPG|TestOperatorHealthReadsQueuesAndPressure_RealPG|TestOperatorStorageAuditOnlyEnqueuesProvenOrphans_RealPG|TestOperatorRefinalizeRequiresStoredSourceAndUnclaimedReclaim_RealPG|TestEraseTenantMediaDeletesEveryKind_RealPG
FOGHORN_GRPC_REALPG_TESTS := $(FOGHORN_GRPC_REALPG_TESTS)|TestOperatorRestorePublishesImmutableLargeAsset_RealPG
FOGHORN_GRPC_REALPG_TESTS := $(FOGHORN_GRPC_REALPG_TESTS)|TestRecordsReclaimRemovesOnlyOldObjectsWithoutAnyRecord_RealPG|TestRecordsReclaimKeepsAssetsWithAnyFoghornRecord_RealPG|TestRecordsReclaimKeepsObjectsWhenAnyReadFails_RealPG|TestRecordsReclaimRemovesOnlyTheListedObjects_RealPG
FOGHORN_GRPC_REALPG_TESTS := $(FOGHORN_GRPC_REALPG_TESTS)|TestOperatorStorageAuditRecordsReadsFoghornRows_RealPG|TestUndeleteRecordingWithChapters_RealPG|TestUndeleteRefusals_RealPG|TestUndeleteFailedUpload_RealPG|TestUndeleteChaptersWithoutAHorizon_RealPG|TestUndeleteRefusesAClosedAccount_RealPG|TestInspectDeletedRecording_RealPG
FOGHORN_GRPC_REALPG_TESTS := $(FOGHORN_GRPC_REALPG_TESTS)|TestRestoreCommitIsLaterThanEveryCommittedRestore_RealPG
FOGHORN_GRPC_REALPG_TESTS := $(FOGHORN_GRPC_REALPG_TESTS)|TestOperatorRepairDropsPreviousVersionOnNodes_RealPG|TestOperatorRepairPublishesResizedChapterOverEdgeCopy_RealPG|TestOperatorRepairRefusesWhatEdgesCannotTellApart_RealPG|TestOperatorRepairPublishesRepairedSizeAndDuration_RealPG|TestRepairedMediaFencesPreviousIndexAndCopies_RealPG|TestInspectAssetReportsTheRestoreInEffect_RealPG
FOGHORN_GRPC_REALPG_TESTS := $(FOGHORN_GRPC_REALPG_TESTS)|TestFoghornMalformedIDsStayOutOfPostgres_RealPG
PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestOperatorCryptoDiagnosisReadsDurableStates_RealPG
PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestDepositScanCatchesUpALongGapCheaply_RealPG|TestNativeBalanceCheckPassesFailingAddresses_RealPG|TestDepositScanFindsEveryDepositOnce_RealPG|TestDepositScanStopsReadingBlocksOnceTheBalanceIsExplained_RealPG|TestDepositScanReadsBlocksForADelegatedAccount_RealPG|TestDepositScanPassesBlocksLargerThanABatch_RealPG|TestDepositScanBacksOffWhenRateLimited_RealPG|TestDepositScanCommitsNothingEndpointsDisagreeOn_RealPG|TestDepositScanFollowsTheAgreeingMajority_RealPG|TestDepositScanRewindsAfterAReorg_RealPG|TestDepositScanStartsAtTheHeadAfterAnEarlyFailure_RealPG|TestDepositScanCaughtUpTimeSurvivesARestart_RealPG|TestDepositScanMatchesTheChain_RealPG|TestDepositScanWithManyAddresses_RealPG|TestDepositScanReadsBlocksWhereStateIsNull_RealPG|TestDepositScanDropsAFloorOfAnotherHistory_RealPG|TestDepositRecheckNeverStopsTheScan_RealPG|TestDepositRecheckPassesUnreadableBlocks_RealPG|TestChecksBehindTheScanWaitOnTheirOwn_RealPG|TestDepositRecheckSchedule_RealPG|TestDepositRecheckReadsHeadersInBatches_RealPG|TestDepositRecheckReversesOnlyOnAQuorum_RealPG
PURSER_HANDLERS_REALPG_TESTS := $(PURSER_HANDLERS_REALPG_TESTS)|TestRunningTotalsReadBeforeAnAdoptionAreNotSaved_RealPG|TestLegacyReportIsWrittenAsASet_RealPG
BOSUN_REALPG_TESTS := $(BOSUN_REALPG_TESTS)|TestBosunStalledDeliveriesLeaveRequestsTheirConnections_RealPG|TestWebhookFleetDiagnosis_RealPG|TestOperatorDisablesTenantWebhookEndpoint_RealPG|TestBosunTenantTestLimit_RealPG|TestBosunClaimedURL_RealPG|TestBosunSuspendedTenantBacklogIsSkipped_RealPG

.PHONY: verify-operator-media-catalog
MIGRATION_CONTRACT_SUITES += verify-operator-media-catalog
verify-operator-media-catalog:
	@$(CONTRACT_GO_TEST) api_control postgres/commodore-operator-media-catalog -tags schema_verify -run '^Test(AdminResolveAsset|AdminListTenantMediaCatalog)_RealPG$$' -count=1 -timeout 180s ./internal/grpc/

COMMODORE_ACCOUNT_LIFECYCLE_REALPG_TESTS := $(COMMODORE_ACCOUNT_LIFECYCLE_REALPG_TESTS)|TestFreeEligibilityOwnerCellsAndPendingCreation_RealPG

.PHONY: verify-payment-grace-db
verify-payment-grace-db:
	@$(CONTRACT_GO_TEST) api_billing postgres/payment-grace -tags schema_verify -run '^TestPrepaidPaymentGrace_RealPG$$' -count=1 -timeout 180s ./internal/grpc/
PURSER_PRESENTMENT_GRPC_REALPG_TESTS := $(PURSER_PRESENTMENT_GRPC_REALPG_TESTS)|TestPrepaidPaymentGrace_RealPG

.PHONY: test-payment-grace-ui
test-payment-grace-ui:
	pnpm --filter frameworks-frontend test:components test/components/prepaid-balance-widget.test.ts

.PHONY: verify-media-recovery-db
verify-media-recovery-db:
	@$(CONTRACT_GO_TEST) api_billing postgres/media-recovery -tags schema_verify -run '^TestMediaRecoveryExpiry_RealPG$$' -count=1 -timeout 180s ./internal/grpc/
PURSER_PRESENTMENT_GRPC_REALPG_TESTS := $(PURSER_PRESENTMENT_GRPC_REALPG_TESTS)|TestMediaRecoveryExpiry_RealPG

.PHONY: verify-media-recovery-ownership-db
verify-media-recovery-ownership-db:
	@$(CONTRACT_GO_TEST) api_balancing postgres/media-recovery-ownership -tags schema_verify -run '^TestMediaRecoveryExpiryOwnership_RealPG$$' -count=1 -timeout 180s ./internal/jobs/
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestMediaRecoveryExpiryOwnership_RealPG
FOGHORN_JOBS_REALYB_TESTS := $(FOGHORN_JOBS_REALYB_TESTS)|TestMediaRecoveryExpiryOwnership_RealYugabyte
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestOperatorResetRequeuesFailedChapter_RealPG
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestAdmissionEffectsOfManyPublishersStartTogether_RealPG|TestAdmissionEffectsKeepOrderPerStream_RealPG|TestStoppingReplicaHandsBackAdmissionEffects_RealPG|TestStaleFreezeCleanupRecoversALargeBacklog_RealPG|TestDispatchPassHandlesEveryClaimedJobBesideASlowSource_RealPG
FOGHORN_JOBS_REALPG_TESTS := $(FOGHORN_JOBS_REALPG_TESTS)|TestOrphanedProcessingArtifactsFail_RealPG

PURSER_PRESENTMENT_GRPC_REALPG_TESTS := $(PURSER_PRESENTMENT_GRPC_REALPG_TESTS)|TestPricedAssignmentReview_RealPG|TestFreeCancellationReview_RealPG
PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS := $(PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS)|TestCompletedInvoiceCashRefund_RealPG|TestOperatorRefundAfterMoveToPrepaid_RealPG|TestAutomaticTopupQueueJobCompletes_RealPG|TestAutomaticTopupConsentAndBudget_RealPG|TestAutomaticTopupReplayDecidesAgain_RealPG|TestBaseFeeReplayForgetsTheRolledBackInvoice_RealPG
.PHONY: verify-billing-operator-repair-db
verify-billing-operator-repair-db:
	@$(CONTRACT_GO_TEST) api_billing postgres/billing-operator-reviews -tags schema_verify -run '^Test(PricedAssignmentReview|FreeCancellationReview|PostpaidToPrepaidSwitchInvoicesThePostpaidPhase)_RealPG$$' -count=1 -timeout 600s ./internal/grpc/
	@$(CONTRACT_GO_TEST) api_billing postgres/billing-refund-and-auto-funding -tags schema_verify -run '^Test(CompletedInvoiceCashRefund|OperatorRefundAfterMoveToPrepaid|AutomaticTopupQueueJobCompletes|AutomaticTopupConsentAndBudget|AutomaticTopupReplayDecidesAgain|BaseFeeReplayForgetsTheRolledBackInvoice)_RealPG$$' -count=1 -timeout 600s ./internal/handlers/

# Money stream (v0.3.18) real-database test selections.
PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS := $(PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS)|TestGetAutomaticTopupForTenantWithoutSubscriptionReportsUnavailableState_RealPG
PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS := $(PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS)|TestOldPurserStatementsAreRefusedByTopupFence_RealPG|TestDisableClosesSubmittedAttemptWithoutPayment_RealPG|TestAutomaticTopupFencePrecheckListsInFlightAttempts_RealPG
PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS := $(PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS)|TestAutomaticTopupSubmittedWithoutPaymentStopsAfterDisable_RealPG|TestAutomaticTopupInFlightWhenTenantIsSuspended_RealPG
PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS := $(PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS)|TestSetAutomaticTopupReplayedEnableDoesNotOverrideDisable_RealPG
PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS := $(PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS)|TestResolveHeldAutomaticTopupSettlesOnlyWithProviderEvidence_RealPG
PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS := $(PURSER_PRESENTMENT_HANDLERS_REALPG_TESTS)|TestInvoiceWithoutPaymentAttemptIsChargedByRetryJob_RealPG|TestBaseFeeInvoiceChargeStartsAfterALandedCommit_RealPG|TestPostpaidInvoiceChargeStartsAfterReplay_RealPG
PURSER_GRPC_REALPG_TESTS := $(PURSER_GRPC_REALPG_TESTS)|TestAdminDiagnoseClusterPricingCountsCurrencyChanges_RealPG
PURSER_GRPC_REALPG_TESTS := $(PURSER_GRPC_REALPG_TESTS)|TestAdminListUnsubscribedClusterBillingFindsBillingWithoutAccess_RealPG
PURSER_GRPC_REALPG_TESTS := $(PURSER_GRPC_REALPG_TESTS)|TestPendingTopupReturnsItsCard_RealPG|TestTenantErasureBlockers_RealPG
PURSER_GRPC_REALPG_TESTS := $(PURSER_GRPC_REALPG_TESTS)|TestAdminListPaidTenants_RealPG
PURSER_GRPC_REALPG_TESTS := $(PURSER_GRPC_REALPG_TESTS)|TestX402SettleLimitFollowsTheAcceptedNetwork_RealPG|TestX402RetryFindsTheEarlierSettlement_RealPG|TestX402RetryFindsASettledV1Payment_RealPG
PURSER_GRPC_REALPG_TESTS := $(PURSER_GRPC_REALPG_TESTS)|TestX402RetryReturnsTheFirstResult_RealPG|TestX402NonceIsRefusedToAnythingButARetry_RealPG|TestX402PaymentSentTwiceAtOnce_RealPG|TestX402RetryRunsAPaidMutationOnce_RealPG
PURSER_GRPC_REALPG_TESTS := $(PURSER_GRPC_REALPG_TESTS)|TestSetClusterPricingKeepsOmittedFields_RealPG|TestPriceOnlyEditKeepsClusterCurrency_RealPG|TestPriceOnlyEditDoesNotDebitUSDRatesAsEUR_RealPG
PURSER_GRPC_REALPG_TESTS := $(PURSER_GRPC_REALPG_TESTS)|TestNewConnectionsAlreadyRanTheAdmissionRead_RealPG
PURSER_GRPC_REALPG_TESTS := $(PURSER_GRPC_REALPG_TESTS)|TestClusterCheckoutUsesCurrentBasePrice_RealPG|TestActiveClusterSubscriptionRefusesSecondCheckout_RealPG
PURSER_GRPC_REALPG_TESTS := $(PURSER_GRPC_REALPG_TESTS)|TestTierUpgradePurchaseLeavesTheTenantFree_RealPG|TestTierUpgradePurchaseOutlivesItsProcess_RealPG|TestTierUpgradeBoughtWhileTheAccountClosesIsRefunded_RealPG|TestClusterSubscriptionGrantLeavesTheTenantFree_RealPG|TestPrepaidPaymentNoticeWaitsForAnAddress_RealPG
# Runs in postgres/purser-tier-features, the bootstrap package's list-driven real-PostgreSQL run.
PURSER_TIER_FEATURES_REALPG_TESTS := $(PURSER_TIER_FEATURES_REALPG_TESTS)|TestBootstrapKeepsOwnerEditedPrice_RealPG
PURSER_TIER_FEATURES_REALPG_TESTS := $(PURSER_TIER_FEATURES_REALPG_TESTS)|TestBootstrapKeepsOwnerAccessAndQuotaFields_RealPG
