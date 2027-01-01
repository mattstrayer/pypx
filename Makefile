# pypx task runner — canonical dev/test/lint commands for api/, web/, goopy/.
# Web targets run node 26 and pnpm 12 through mise with a mise home kept in this
# checkout (scripts/web-tool.sh); without mise, run `make PNPM=pnpm <target>`.
WEB_TOOL := "$(CURDIR)/scripts/web-tool.sh"
PNPM ?= $(WEB_TOOL) pnpm

.PHONY: help install dev dev-api dev-web test test-api test-web test-web-built test-uptime test-cache-purge test-release test-pr-lint test-goopy bench-goopy lint typecheck gentypes fmt web-tools

help: ## List available targets
	@grep -E '^[a-z-]+:.*##' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "%-12s %s\n", $$1, $$2}'

install: ## Install web dependencies
	cd web && $(PNPM) install

dev: ## Run API (:8080) and web dev server (:3000) together
	$(MAKE) -j2 dev-api dev-web

dev-api: ## Run Go API on :8080
	cd api && go run ./cmd/server

dev-web: ## Run Nuxt dev server on :3000 (proxies /api/* to :8080)
	cd web && $(PNPM) run dev

test: test-api test-goopy test-web ## Run all test suites

test-api: ## Go API tests with the race detector
	cd api && go test -race ./...

test-goopy: ## goopy tests with the race detector (-short skips the scheduled ecosystem suite)
	cd goopy && go test -race -short -timeout 20m ./...

test-web: ## Web unit tests (vitest)
	cd web && $(PNPM) run test

test-web-built: ## Build the web app, then check HTTP responses and hydration in Chromium
	cd web && $(PNPM) run test:e2e:install && $(PNPM) run build:e2e && $(PNPM) run test:e2e

test-uptime: ## Check scripts/check-uptime.sh against a local server (no network)
	bash scripts/check-uptime.test.sh

test-cache-purge: ## Check Cloudflare cache purge selection and requests locally
	python3 -B scripts/test_purge_cloudflare_cache.py

test-release: ## Run deploy/release.sh against the production compose file with stand-in images (needs Docker, about 10 minutes)
	bash deploy/test-release.sh

test-pr-lint: ## Edit open pull request PR=<number> twice and check its PR Lint runs pass (needs gh; after changing pr-lint.yml)
	bash scripts/check-pr-lint-edits.sh "$(PR)"

bench-goopy: ## Extract the heavy wheels that size goopy's memory limits (downloads from PyPI)
	cd goopy && GOMEMLIMIT=300MiB go test -run '^$$' -bench HeavyWheels -benchtime 1x -benchmem -timeout 25m ./internal/benchmark/

lint: ## go vet (api, goopy) + oxlint (web)
	cd api && go vet ./...
	cd goopy && go vet ./...
	cd web && $(PNPM) run lint

typecheck: ## Web typecheck (nuxi typecheck)
	cd web && $(PNPM) run typecheck

web-tools: ## Print the node and pnpm versions web targets run (fetches any missing into .tools/mise)
	cd web && $(WEB_TOOL) node --version && $(PNPM) --version

check-fonts: ## Verify brand fonts survive the web build (run after `cd web && pnpm build`)
	node scripts/check-fonts-bundled.mjs

gentypes: ## Regenerate web/app/types/api.gen.ts + api/internal/handler/openapi.gen.json
	cd api && go run ./cmd/gentypes -out ../web/app/types/api.gen.ts -openapi internal/handler/openapi.gen.json

fmt: ## Format web sources (oxfmt)
	cd web && $(PNPM) run fmt
