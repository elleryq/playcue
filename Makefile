GO      ?= go
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo devel)
LDFLAGS := -X main.version=$(VERSION)

# 版本需與 .gitlab-ci.yml 的 lint 映像檔一致。已安裝時可用
# make lint GOLANGCI_LINT=golangci-lint 改用本機的執行檔。
GOLANGCI_LINT_VERSION := v2.15.0
GOLANGCI_LINT ?= $(GO) run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

.PHONY: all build test vet lint fmt clean

all: lint test build

build:
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/playcue ./cmd/playcue

test:
	$(GO) test -race ./...

vet:
	$(GO) vet ./...

lint:
	$(GOLANGCI_LINT) run

fmt:
	$(GOLANGCI_LINT) fmt

clean:
	rm -rf bin
