SHELL := /bin/bash
GO ?= go
GOVULNCHECK ?= $(GO) run golang.org/x/vuln/cmd/govulncheck@latest
GITLEAKS ?= gitleaks
BIN_DIR := bin
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
DEV_DATA_DIR ?= $(CURDIR)/.dev-data
LISTEN_ADDR ?= 127.0.0.1:8080

.PHONY: help build build-dummy dev dev-dummy dummy-image test-unit test-e2e test-e2e-container test-iso test-real-games test-discord-live tidy fmt vet vulncheck gitleaks sec-check clean

help:
	@echo "realmkeep targets:"
	@echo "  make test-unit         Run fast unit tests with race detector"
	@echo "  make test-e2e          Build dummy-game and run Tier 2 E2E test suite"
	@echo "  make test-e2e-container Run Ubuntu 24.04 systemd container E2E + optional Ansible idempotency check"
	@echo "  make test-iso          Run Tier 3 Ubuntu Autoinstall QEMU/KVM ISO E2E harness"
	@echo "  make test-real-games   Run Tier 5 real-game container smoke tests (REALMKEEP_SMOKE_GAMES)"
	@echo "  make test-discord-live Run live Discord dev-guild integration test (loads .env.local)"
	@echo "  make dev              Run realmkeep daemon locally against $(DEV_DATA_DIR)"
	@echo "  make dev-dummy        Run dummy-game simulator locally on :8212"
	@echo "  make build            Build $(BIN_DIR)/realmkeep and $(BIN_DIR)/dummy-game"
	@echo "  make dummy-image      Build realmkeep/dummy-game:dev container image"
	@echo "  make vet              Run go vet across all packages"
	@echo "  make vulncheck        Run govulncheck across all packages"
	@echo "  make gitleaks         Scan repository and git history for secrets with gitleaks"
	@echo "  make sec-check        Run vulncheck and gitleaks security checks"
	@echo "  make fmt              Format Go source files"
	@echo "  make clean            Remove build outputs and local dev data"

build:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags="-s -w -X main.version=$(VERSION)" -o $(BIN_DIR)/realmkeep ./cmd/realmkeep
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags="-s -w -X main.version=$(VERSION)" -o $(BIN_DIR)/realmkeep-usb ./cmd/realmkeep-usb
	CGO_ENABLED=0 $(GO) build -trimpath -o $(BIN_DIR)/dummy-game ./dev/dummy-game

build-dummy:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags="-s -w" -o $(BIN_DIR)/dummy-game ./dev/dummy-game

dev:
	@mkdir -p $(DEV_DATA_DIR)
	REALMKEEP_DEV=1 REALMKEEP_DATA_DIR=$(DEV_DATA_DIR) REALMKEEP_LISTEN_ADDR=$(LISTEN_ADDR) \
		$(GO) run ./cmd/realmkeep serve --dev --data-dir $(DEV_DATA_DIR) --db $(DEV_DATA_DIR)/realmkeep.db --listen $(LISTEN_ADDR)

dev-dummy:
	@mkdir -p $(DEV_DATA_DIR)/dummy-game
	SIM_DATA_DIR=$(DEV_DATA_DIR)/dummy-game SIM_HTTP_PORT=8212 FAKE_RAM_MB=32 \
		$(GO) run ./dev/dummy-game

dummy-image:
	docker build -f dev/dummy-game/Dockerfile -t realmkeep/dummy-game:dev .

test-unit:
	$(GO) test -race -count=1 ./...

test-e2e: build-dummy
	$(GO) test -race -count=1 -tags=e2e ./e2e/...

test-e2e-container:
	bash dev/e2e-host/run.sh

test-iso: build
	bash dev/qemu/test-iso.sh

test-real-games:
	$(GO) test -v -count=1 -timeout=20m -tags=realgames ./e2e/...

test-discord-live:
	$(GO) test -v -count=1 -timeout=3m -tags=discordlive ./internal/discord/...

tidy:
	$(GO) mod tidy

fmt:
	$(GO) fmt ./...

vet:
	$(GO) vet -tags=e2e ./...

vulncheck:
	$(GOVULNCHECK) ./...

gitleaks:
	@if command -v $(GITLEAKS) >/dev/null 2>&1; then \
		$(GITLEAKS) detect --source . --no-banner --redact; \
	else \
		$(GO) run github.com/zricethezav/gitleaks/v8@latest detect --source . --no-banner --redact; \
	fi

sec-check: vulncheck gitleaks

clean:
	rm -rf $(BIN_DIR) $(DEV_DATA_DIR)
