# Guild Hall monorepo entry points (Dev Plan §22.1 rule 4).
# Targets that a later WP fills are no-ops that exit 0 until then; each says which WP owns it.
SHELL := /bin/bash
GO_DIR := backend
# Works with or without an activated mise shell.
GOLANGCI := $(shell command -v golangci-lint 2>/dev/null || echo mise exec -- golangci-lint)
BUF := $(shell command -v buf 2>/dev/null || echo mise exec -- buf)

HUB_CONFIG ?= /Users/guildhall/GuildHall/config/guildd.yaml

.PHONY: gen lint test contracts-check conformance hub-check tidy

gen: ## WP-009 (buf), WP-011 (tokens), WP-012 (i18n)
	@if [ -f contracts/buf.gen.yaml ]; then (cd contracts && $(BUF) generate) && contracts/gen/fix-swift-keywords.sh; else echo "gen: contracts not generated yet (WP-008/WP-009)"; fi
	cd design/gen && go run .
	cd i18n/gen && go run . generate --root ../..

lint:
	cd $(GO_DIR) && go vet ./...
	cd $(GO_DIR) && $(GOLANGCI) run ./...
	@if [ -f contracts/buf.yaml ]; then cd contracts && $(BUF) lint; fi
	cd design/gen && go vet ./...
	cd design/gen && go run ./lint
	cd i18n/gen && go vet ./... && go run . lint --root ../..

test:
	cd $(GO_DIR) && go test -race ./...
	cd design/gen && go test -race ./...
	cd i18n/gen && go test -race ./...

contracts-check: ## WP-008: buf lint plus the coverage check of contracts/coverage/required.txt
	cd contracts && $(BUF) lint
	cd contracts/coverage && BUF="$(BUF)" go test -count=1 ./...

conformance: ## WP-010: regenerate conformance fixtures deterministically and run Go reducer tests
	@if [ ! -d $(GO_DIR)/gen/guildhall/v1 ]; then $(MAKE) gen; fi
	tools/conformance-gen --out contracts/conformance
	cd $(GO_DIR) && go test -race ./internal/stream/reducers/... ./cmd/conformance-gen/...

hub-check: ## WP-018: run guildctl verify (live hub when HUB_CONFIG exists, else offline self-check)
	@if [ -f "$(HUB_CONFIG)" ]; then \
		cd $(GO_DIR) && go run ./cmd/guildctl verify --config "$(HUB_CONFIG)"; \
	else \
		cd $(GO_DIR) && go run ./cmd/guildctl verify --offline --root "$(CURDIR)" --templates "$(CURDIR)/ops/launchd"; \
	fi

tidy: gen ## generated code imports connect and protobuf, so tidy needs it
	cd $(GO_DIR) && go mod tidy
