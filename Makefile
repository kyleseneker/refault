.DEFAULT_GOAL := build

BIN := bin/inseam
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X github.com/kyleseneker/inseam/internal/cli.Version=$(VERSION)
PODMAN ?= podman
IMAGE ?= inseam:dev
# Any Linux image with a shell will do. The test binary is static.
TEST_IMAGE ?= docker.io/library/alpine:edge

.PHONY: help build test cover lint check test-kernel image clean

help: ## Show targets
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-12s %s\n", $$1, $$2}'

build: ## Build the binary
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/inseam

test: ## Run the unit tests
	go test -race ./...

cover: ## Fail unless the unit tests cover every statement
	go test -coverprofile=cover.out ./...
	@go tool cover -func=cover.out | awk '!/100.0%/ {print; bad=1} END {exit bad}'

lint: ## Run golangci-lint, for Linux too
	golangci-lint run ./...
	GOOS=linux golangci-lint run ./...

check: lint cover ## Lint and cover

test-kernel: ## Measure workloads of known need on Podman's kernel, in a container without privileges
	CGO_ENABLED=0 GOOS=linux go test -c -o bin/knownneed.test ./internal/knownneed
	$(PODMAN) run --rm --network none --memory 6g --systemd=always -e INSEAM_KERNEL=1 -e TMPDIR=/work -v /work \
		-v "$(CURDIR)/bin:/test:ro" $(TEST_IMAGE) \
		sh -c 'cp /test/knownneed.test /root/ && exec /root/knownneed.test -test.v -test.parallel 9'

image: ## Build the container image
	$(PODMAN) build -t $(IMAGE) --build-arg VERSION=$(VERSION) -f Containerfile .

clean: ## Remove build output
	rm -rf bin cover.out
