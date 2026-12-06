SHELL := bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help

# Tool versions (ADR 0012). CI installs the same ones with `make tools`.
SQLC_VERSION          := v1.31.1
GOOSE_VERSION         := v3.30.2
OAPI_CODEGEN_VERSION  := v2.9.0
GOLANGCI_LINT_VERSION := 2.15.0
# Newest templ that still declares go 1.25 (ADR 0020). Keep it equal to the github.com/a-h/templ line in go.mod.
TEMPL_VERSION         := v0.3.1020

BIN := $(CURDIR)/bin
export PATH := $(BIN):$(PATH)

# Extra Compose files layered on the base one, for example deploy/compose/compose.shop3.yml (Shop3 from ../shop3).
# Give the same value to make down. COMPOSE is recursive so that a target can set COMPOSE_EXTRA for its prerequisites.
COMPOSE_EXTRA ?=
COMPOSE = docker compose -f deploy/compose/compose.yml $(addprefix -f ,$(COMPOSE_EXTRA))

RACE ?=

.PHONY: help tools gen check-gen lint test test-contracts test-int test-e2e test-e2e-shop3 up down demo

help:
	@echo "targets: tools gen check-gen lint test test-contracts test-int test-e2e test-e2e-shop3 up down demo"

# sqlc and goose need Go 1.26 or newer, so go install must be allowed to download it.
tools:
	GOBIN="$(BIN)" GOTOOLCHAIN=auto go install github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION)
	GOBIN="$(BIN)" GOTOOLCHAIN=auto go install github.com/pressly/goose/v3/cmd/goose@$(GOOSE_VERSION)
	GOBIN="$(BIN)" GOTOOLCHAIN=auto go install github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@$(OAPI_CODEGEN_VERSION)
	GOBIN="$(BIN)" GOTOOLCHAIN=auto go install github.com/a-h/templ/cmd/templ@$(TEMPL_VERSION)
	bash scripts/install-golangci-lint.sh $(GOLANGCI_LINT_VERSION) "$(BIN)"

gen:
	sqlc generate
	oapi-codegen -config internal/api/oapi-codegen.yaml internal/api/openapi.yaml
	templ generate -path internal/web

# Meant for a clean tree (CI runs it on a fresh checkout): any uncommitted change counts as drift.
check-gen: gen
	@if [ -n "$$(git status --porcelain)" ]; then \
		echo "check-gen: the working tree differs after make gen, run make gen and commit:"; \
		git status --porcelain; exit 1; \
	fi

lint:
	golangci-lint run ./...

# -race needs cgo, so it is off by default and on in CI: RACE=1 make test
test:
	go test $(if $(filter 1,$(RACE)),-race) ./...

# forge-std is a submodule (ADR 0013); this rule checks it out on a fresh clone.
contracts/lib/forge-std/src/Test.sol:
	git submodule update --init contracts/lib/forge-std

# The tests run in an image, not on a bind mount: no path conversion on Windows, no root-owned files on Linux.
test-contracts: contracts/lib/forge-std/src/Test.sol
	docker build --target test -t allowance-contracts-test -f deploy/compose/contracts.Dockerfile .
	docker run --rm allowance-contracts-test

test-int: test-contracts
	go test -tags integration -count=1 ./...

test-e2e: up
	go test -tags e2e -count=1 ./test/e2e/...

# The scenarios that need Shop3 next to the gateway (ADR 0031): the stack comes up with the Shop3 override and the fake
# issuer, which the gateway reaches through its real Drizzle adapter (ADR 0037). Run
# make down COMPOSE_EXTRA="deploy/compose/compose.shop3.yml deploy/compose/compose.fake-issuer.yml" afterwards.
test-e2e-shop3: COMPOSE_EXTRA := deploy/compose/compose.shop3.yml deploy/compose/compose.fake-issuer.yml
test-e2e-shop3: up
	go test -tags "e2e shop3" -count=1 -run TestScenario_ ./test/e2e/...

up:
	@status=0; $(COMPOSE) up -d --wait --build || status=$$?; $(COMPOSE) logs --no-log-prefix --tail 1 token-deploy; exit $$status

# Runs scenario B4 against the stack from `make up`: the agent pays the sample seller three times and is declined
# on the fourth when its wallet runs out. The stack stays up for a look around; `make down` stops it. Needs only Go
# and Docker: the generated page code is committed, so there is no `make tools` or `make gen` first.
demo: up
	go run ./cmd/runner --brain=script --scenario=scenarios/b4.yaml

# -v removes the data volume, so the next `make up` starts with an empty database.
down:
	$(COMPOSE) down -v
