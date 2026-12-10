GOPATH_BIN := $(shell go env GOPATH)/bin
export PATH := $(GOPATH_BIN):$(PATH)
GOLANGCI_LINT := $(shell PATH="$(GOPATH_BIN):$$PATH" command -v golangci-lint || echo "$(GOPATH_BIN)/golangci-lint")
SQLC := $(shell PATH="$(GOPATH_BIN):$$PATH" command -v sqlc || echo "$(GOPATH_BIN)/sqlc")

.PHONY: all build build-ui ensure-ui release test test-ui-smoke test-e2e-docker test-e2e-ecosystem vet lint sqlc clean

all: build test lint

build-ui:
	cd web && pnpm install --frozen-lockfile && pnpm build

ensure-ui:
	@test -f internal/webui/dist/index.html || $(MAKE) build-ui

build: ensure-ui
	CGO_ENABLED=0 go build ./...
	@mkdir -p bin && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/telecine ./cmd/telecine

release: build-ui
	mkdir -p bin/release
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o bin/release/telecine-linux-amd64 ./cmd/telecine
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o bin/release/telecine-linux-arm64 ./cmd/telecine
	CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o bin/release/telecine-darwin-amd64 ./cmd/telecine
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o bin/release/telecine-darwin-arm64 ./cmd/telecine

test: ensure-ui
	go test -race ./...

test-ui-smoke: ensure-ui
	TELECINE_UI_SMOKE=1 go test -v -count=1 ./internal/webui/...

test-e2e-docker:
	TELECINE_DOCKER_E2E=1 go test -v -count=1 -race -run TestDockerE2E ./internal/scheduler/...

test-e2e-ecosystem:
	TELECINE_DOCKER_E2E=1 go test -v -count=1 -race -run TestDockerEcosystem ./internal/api/v3/...
	TELECINE_DOCKER_E2E=1 go test -v -count=1 -race -run TestDockerE2E ./internal/api/sonarr/...

vet:
	go vet ./...

lint:
	$(GOLANGCI_LINT) run ./...

sqlc:
	$(SQLC) generate

clean:
	rm -rf bin/ telecine
