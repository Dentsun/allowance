SHELL := bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help

# Tool versions (ADR 0012). CI installs the same ones with `make tools`.
SQLC_VERSION          := v1.31.1
GOOSE_VERSION         := v3.30.2
OAPI_CODEGEN_VERSION  := v2.9.0
GOLANGCI_LINT_VERSION := 2.15.0

BIN := $(CURDIR)/bin
export PATH := $(BIN):$(PATH)

COMPOSE := docker compose -f deploy/compose/compose.yml

RACE ?=

.PHONY: help tools gen check-gen lint test test-contracts test-int test-e2e up down

help:
	@echo "targets: tools gen check-gen lint test test-contracts test-int test-e2e up down"

# sqlc and goose need Go 1.26 or newer, so go install must be allowed to download it.
tools:
	GOBIN="$(BIN)" GOTOOLCHAIN=auto go install github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION)
	GOBIN="$(BIN)" GOTOOLCHAIN=auto go install github.com/pressly/goose/v3/cmd/goose@$(GOOSE_VERSION)
	GOBIN="$(BIN)" GOTOOLCHAIN=auto go install github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@$(OAPI_CODEGEN_VERSION)
	bash scripts/install-golangci-lint.sh $(GOLANGCI_LINT_VERSION) "$(BIN)"

gen:
	sqlc generate
	oapi-codegen -config internal/api/oapi-codegen.yaml internal/api/openapi.yaml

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

up:
	@status=0; $(COMPOSE) up -d --wait --build || status=$$?; $(COMPOSE) logs --no-log-prefix --tail 1 token-deploy; exit $$status

# -v removes the data volume, so the next `make up` starts with an empty database.
down:
	$(COMPOSE) down -v
