.DEFAULT_GOAL := build

BIN := bin/refault
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X github.com/kyleseneker/refault/internal/cli.Version=$(VERSION)
CONTAINER ?= $(shell command -v docker || command -v podman)
IMAGE ?= refault:dev
# The platform of the nodes, such as linux/amd64
PLATFORM ?= linux/$(shell go env GOARCH)
# Any Linux image with a shell will do. The test binary is static.
TEST_IMAGE ?= docker.io/library/alpine:3
# What lets a container without privileges change its own cgroup. Docker has it from version 28, and not when rootless.
WRITABLE_CGROUP = $(if $(findstring podman,$(shell $(CONTAINER) --version)),--systemd=always,--security-opt writable-cgroups=true)

# renovate: datasource=go depName=golang.org/x/vuln
GOVULNCHECK_VERSION := v1.11.0
# renovate: datasource=go depName=github.com/rhysd/actionlint
ACTIONLINT_VERSION := v1.7.12

.PHONY: help build test cover lint lint-files vuln check test-kernel image manifest clean

help: ## Show targets
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-12s %s\n", $$1, $$2}'

build: ## Build the binary
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/refault

test: ## Run the unit tests
	go test -race ./...

cover: ## Fail unless the unit tests cover every statement
	go test -coverprofile=cover.out ./...
	@go tool cover -func=cover.out | awk '!/100.0%/ {print; bad=1} END {exit bad}'

lint: ## Run golangci-lint, for Linux too
	golangci-lint run ./...
	GOOS=linux golangci-lint run ./...

lint-files: ## Lint the workflows and scripts
	go run github.com/rhysd/actionlint/cmd/actionlint@$(ACTIONLINT_VERSION)
	shellcheck .github/*.sh

vuln: ## Look for known vulnerabilities in what refault uses
	go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

check: lint cover ## Lint and cover

test-kernel: ## Measure workloads of known need on the kernel that runs your containers
	CGO_ENABLED=0 GOOS=linux go test -c -o bin/knownneed.test ./internal/knownneed
	$(CONTAINER) run --rm -i --network none --memory 6g $(WRITABLE_CGROUP) -e REFAULT_KERNEL=1 -e TMPDIR=/work -v /work \
		$(TEST_IMAGE) sh -c 'cat > /root/t && chmod +x /root/t && exec /root/t -test.v -test.parallel 8' < bin/knownneed.test

image: ## Build the container image
	CGO_ENABLED=0 GOOS=linux GOARCH=$(notdir $(PLATFORM)) go build -trimpath -ldflags "$(LDFLAGS)" -o bin/$(PLATFORM)/refault ./cmd/refault
	$(CONTAINER) build --platform $(PLATFORM) -t $(IMAGE) -f Dockerfile bin

manifest: ## Write the manifest for IMAGE to bin/refault.yaml
	@mkdir -p bin
	sed -e '1s/ Build and push the image first.*//' -e 's|image: refault:dev|image: $(IMAGE)|' deploy/refault.yaml > bin/refault.yaml

clean: ## Remove build output
	rm -rf bin cover.out dist
