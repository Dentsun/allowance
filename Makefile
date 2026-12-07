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

# Per test binary. Go's default is 10m, the same as the agent shell's cap, so a hang was cut off before Go could print where it hung.
TEST_TIMEOUT ?= 5m

# The full check (ADR 0038) runs Drizzle and Pour from DRIZZLE_DIR as its own Compose project, through its own make.
# Compose reads SHOP3_DIR from the environment, relative to deploy/compose; from a git worktree give both as absolute paths.
DRIZZLE_DIR ?= ../drizzle-and-pour
DRIZZLE_STACKS := postgres kafka temporal obs chain services
SMOKE_EXTRA := deploy/compose/compose.shop3.yml deploy/compose/compose.smoke.yml
# With its extension on Windows, where os/exec needs one.
DRIZZLECTL = $(BIN)/drizzlectl$(shell go env GOEXE)
SMOKE_ENV = ALLOWANCE_DRIZZLE_URL=http://127.0.0.1:8090 DRIZZLECTL="$(DRIZZLECTL)"

.PHONY: help tools gen check-gen lint test test-contracts test-int test-e2e test-e2e-shop3 test-e2e-hosted test-ui test-ui-headed up down demo smoke smoke-down smoke-testnet

help:
	@echo "targets: tools gen check-gen lint test test-contracts test-int test-e2e test-e2e-shop3 test-e2e-hosted test-ui test-ui-headed up down demo smoke smoke-down smoke-testnet"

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
	go test -timeout $(TEST_TIMEOUT) $(if $(filter 1,$(RACE)),-race) ./...

# forge-std is a submodule (ADR 0013); this rule checks it out on a fresh clone.
contracts/lib/forge-std/src/Test.sol:
	git submodule update --init contracts/lib/forge-std

# The tests run in an image, not on a bind mount: no path conversion on Windows, no root-owned files on Linux.
test-contracts: contracts/lib/forge-std/src/Test.sol
	docker build --target test -t allowance-contracts-test -f deploy/compose/contracts.Dockerfile .
	docker run --rm allowance-contracts-test

test-int: test-contracts
	go test -timeout $(TEST_TIMEOUT) -tags integration -count=1 ./...

test-e2e: up
	go test -tags e2e -count=1 ./test/e2e/...

# The scenarios that need Shop3 next to the gateway (ADR 0031): the stack comes up with the Shop3 override and the fake
# issuer, which the gateway reaches through its real Drizzle adapter (ADR 0037). Run
# make down COMPOSE_EXTRA="deploy/compose/compose.shop3.yml deploy/compose/compose.fake-issuer.yml" afterwards.
test-e2e-shop3: COMPOSE_EXTRA := deploy/compose/compose.shop3.yml deploy/compose/compose.fake-issuer.yml
test-e2e-shop3: up
	go test -tags "e2e shop3" -count=1 -run TestScenario_ ./test/e2e/...

# The hosted rehearsal (ADR 0053): the stack comes up with the hosted override, so the faucet is on and the gateway has no
# model key, and the hosted tests run, which mint only the faucet pool. Run
# make down COMPOSE_EXTRA=deploy/compose/compose.hosted.yml afterwards.
test-e2e-hosted: COMPOSE_EXTRA := deploy/compose/compose.hosted.yml
test-e2e-hosted: up
	go test -tags "e2e hosted" -count=1 -timeout 15m -run 'TestHosted_|TestScenario_Demo_' ./test/e2e/...

# The browser tests of the pages (ADR 0054) are a client of a running stack: make up first, make down afterwards. The
# browser is never installed from here; Chromium for the pinned Playwright is put on the machine by hand. --config
# is needed because npx --prefix leaves the working directory at the repo root, where no config is found.
test-ui:
	npx --prefix e2e/ui playwright test --config e2e/ui/playwright.config.ts $(UI_ARGS)

test-ui-headed:
	PW_HEADED=1 npx --prefix e2e/ui playwright test --config e2e/ui/playwright.config.ts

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

# The issuer suite and the card scenarios against the real stacks: Drizzle and Pour's services with its own Anvil,
# MockUSDC and trace store, Shop3 on network-sim, this gateway, and this repo's Anvil and MockUSDC (ADRs 0031, 0038 and
# 0044). Drizzle's certs target writes the dev CA for its treasury-to-signer mutual TLS, in Drizzle's own checkout.
# Drizzle's chain comes up first, because its treasury exits at boot when no token is deployed; treasury is then
# topped up on Drizzle's chain so the day closes can pay. Drizzle's ledger checks its invariants every 5 seconds here.
# The page tests run last against this gateway, without those tagged @fake-issuer, whose hooks only the fake serves.
# The stacks stay up until make smoke-down, given the same DRIZZLE_DIR and SHOP3_DIR. Never run it
# while another Drizzle stack or Drizzle's Docker suite runs: they share its project name and host ports. A database
# left by any Drizzle checkout keeps that checkout's migrations, which DRIZZLE_DIR's services may not match, so smoke
# refuses to start on one rather than delete what may be another run's data.
smoke:
	@test -f "$(DRIZZLE_DIR)/deploy/compose/compose.services.yml" || { echo "smoke: no Drizzle services stack in $(DRIZZLE_DIR); set DRIZZLE_DIR"; exit 1; }
	@grep -qs SHOP3_ACQUIRER_URL "$${SHOP3_DIR:-../shop3}/internal/config/config.go" || { echo "smoke: no Shop3 with the network-sim acquirer in $${SHOP3_DIR:-../shop3}; set SHOP3_DIR"; exit 1; }
	@! docker volume inspect drizzle-and-pour_pgdata >/dev/null 2>&1 || { echo "smoke: a Drizzle and Pour database already exists (volume drizzle-and-pour_pgdata); stop that stack first, with make smoke-down or Drizzle's make down"; exit 1; }
	@grep -qs '^certs:' "$(DRIZZLE_DIR)"/Makefile "$(DRIZZLE_DIR)"/make/*.mk || { echo "smoke: Drizzle in $(DRIZZLE_DIR) has no certs target, which writes the dev CA its treasury and signer need for mutual TLS; set DRIZZLE_DIR to a checkout that has it"; exit 1; }
	GOTOOLCHAIN=local go -C "$(DRIZZLE_DIR)" build -o "$(DRIZZLECTL)" ./apps/drizzlectl/cmd/drizzlectl
	docker network inspect allowance-smoke >/dev/null 2>&1 || docker network create allowance-smoke
	GOTOOLCHAIN=local $(MAKE) -C "$(DRIZZLE_DIR)" certs
	$(MAKE) -C "$(DRIZZLE_DIR)" up STACKS=chain
	DRIZZLE_LEDGER_INVARIANT_INTERVAL=5s $(MAKE) -C "$(DRIZZLE_DIR)" up STACKS="$(DRIZZLE_STACKS)"
	"$(DRIZZLECTL)" treasury topup --amount 500.00
	@for service in accounts-api network-sim otel-collector; do \
		id=$$(docker ps -q --filter label=com.docker.compose.project=drizzle-and-pour --filter label=com.docker.compose.service=$$service); \
		if [ -z "$$id" ]; then echo "smoke: Drizzle's $$service is not running"; exit 1; fi; \
		case " $$(docker network inspect -f '{{range .Containers}}{{.Name}} {{end}}' allowance-smoke)" in \
			*" drizzle-and-pour-$$service-"*) ;; \
			*) docker network connect --alias $$service allowance-smoke $$id ;; \
		esac; \
	done
	$(MAKE) up COMPOSE_EXTRA="$(SMOKE_EXTRA)"
	"$(DRIZZLECTL)" scenario approved-tap
	$(SMOKE_ENV) go test -tags smoke -count=1 ./internal/issuer/drizzle/
	$(SMOKE_ENV) go test -tags "e2e shop3 smoke" -count=1 -timeout 30m -v -run 'TestScenario_B(1[0-9]|2[01])_' ./test/e2e/ 2>&1 | \
		grep -E '^(--- (PASS|FAIL)|PASS|FAIL|ok|panic)|_test.go:'
	ALLOWANCE_UI_URL=http://127.0.0.1:8081 $(MAKE) test-ui UI_ARGS="--grep-invert @fake-issuer"

# Every step runs even when one fails, so a half-started smoke is still taken down.
smoke-down:
	-$(MAKE) down COMPOSE_EXTRA="$(SMOKE_EXTRA)"
	-$(MAKE) -C "$(DRIZZLE_DIR)" down STACKS="$(DRIZZLE_STACKS)"
	-docker network rm allowance-smoke

# By hand only, never in CI or test-e2e (ADR 0011): the gateway on a public testnet, where the agent buys one NFT from
# Shop3's testnet deployment with real testnet USDC. The values come from the shell: export them from your git-ignored
# local env file (see env.example). The guards name a missing variable and never print a value. Take the stack down
# with make down COMPOSE_EXTRA=deploy/compose/compose.testnet.yml, after withdrawing the testnet USDC: down deletes the
# database volume, and the sealed wallet keys with it.
smoke-testnet:
	@for v in ALLOWANCE_CHAIN_RPC_URL ALLOWANCE_CHAIN_ID ALLOWANCE_TOKEN_ADDRESS ALLOWANCE_TESTNET_SHOP_URL ALLOWANCE_TESTNET_NFT ALLOWANCE_TESTNET_AGENT_KEY; do \
		if [ -z "$${!v:-}" ]; then echo "smoke-testnet: set $$v"; exit 1; fi; \
	done
	@if [ "$$ALLOWANCE_CHAIN_ID" = 31337 ]; then echo "smoke-testnet: ALLOWANCE_CHAIN_ID is the local Anvil's; set the testnet's"; exit 1; fi
	$(MAKE) up COMPOSE_EXTRA=deploy/compose/compose.testnet.yml
	go test -tags "e2e testnet" -count=1 -v -run TestTestnet_ ./test/e2e/
