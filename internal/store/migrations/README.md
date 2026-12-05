# Migrations

以 [goose](https://github.com/pressly/goose) 管理的 SQL migration，會 embed 進 `playcue` 執行檔，由 `playcue migrate` 套用（見 ADR 0014）。

- 檔名：`NNNNN_描述.sql`，例如 `00001_create_users.sql`，編號依序遞增。
- 每個檔案包含 `-- +goose Up` 與 `-- +goose Down` 兩段。
- 已合併到 `main` 的 migration 不再修改；需要變更時新增 migration。
- sqlc 以這個目錄作為 schema 來源（見 ADR 0013）。
