GO      ?= go
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo devel)
LDFLAGS := -X main.version=$(VERSION)

.PHONY: all build test vet fmt clean

all: vet test build

build:
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/playcue ./cmd/playcue

test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

fmt:
	gofmt -w .

clean:
	rm -rf bin
