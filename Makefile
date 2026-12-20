GO      ?= go
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo devel)
LDFLAGS := -X main.version=$(VERSION)

# 版本需與 .gitlab-ci.yml 的 lint 映像檔一致。已安裝時可用
# make lint GOLANGCI_LINT=golangci-lint 改用本機的執行檔。
GOLANGCI_LINT_VERSION := v2.15.0
GOLANGCI_LINT ?= $(GO) run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

# sqlc 版本需與 .gitlab-ci.yml 的 SQLC_VERSION、SQLC_SHA256 一致；需要 cgo，第一次建置較久。
SQLC_VERSION := v1.31.1
SQLC ?= $(GO) run github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION)

# 本機測試用的 PostgreSQL（podman 或 docker）。
CONTAINER    ?= $(shell command -v podman 2>/dev/null || command -v docker 2>/dev/null)
TEST_DB_NAME ?= playcue-test-db
TEST_DB_PORT ?= 55432
TEST_DB_URL  := postgres://playcue:playcue@localhost:$(TEST_DB_PORT)/playcue_test?sslmode=disable

IMAGE ?= playcue:$(VERSION)

.PHONY: all build test vet lint fmt sqlc sqlc-check image clean test-db-up test-db-down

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

# 修改 internal/store/migrations 或 internal/store/queries 後執行。
sqlc:
	$(SQLC) generate

# 確認產生的程式碼與 SQL 一致。
sqlc-check:
	$(SQLC) diff

# 以 podman 或 docker 建置容器映像檔。
image:
	$(CONTAINER) build -f deploy/container/Containerfile --build-arg VERSION=$(VERSION) -t $(IMAGE) .

clean:
	rm -rf bin

# 啟動測試用 PostgreSQL，之後以 PLAYCUE_TEST_DATABASE_URL 執行測試。
test-db-up:
	@$(CONTAINER) container inspect $(TEST_DB_NAME) >/dev/null 2>&1 || \
		$(CONTAINER) run -d --name $(TEST_DB_NAME) -p 127.0.0.1:$(TEST_DB_PORT):5432 \
			-e POSTGRES_DB=playcue_test -e POSTGRES_USER=playcue -e POSTGRES_PASSWORD=playcue \
			--tmpfs /var/lib/postgresql/data postgres:17 >/dev/null
	@# 初始化期間的暫時伺服器只聽 unix socket，用 TCP 檢查才代表真正就緒。
	@until $(CONTAINER) exec $(TEST_DB_NAME) pg_isready -q -h 127.0.0.1 -U playcue -d playcue_test; do sleep 1; done
	@echo 'export PLAYCUE_TEST_DATABASE_URL="$(TEST_DB_URL)"'

test-db-down:
	-$(CONTAINER) rm -f $(TEST_DB_NAME)
