# 0014. Migration：goose

- 狀態：已採用
- 日期：2026-12-05

## 脈絡

資料庫 schema 需要版本化的 migration。Playcue 以單一執行檔部署，並且可能有多個副本同時啟動（見 [0008](0008-process-roles.md)），migration 必須：

- 隨執行檔一起發佈，不需要另外安裝工具。
- 多副本同時執行時不會衝突。
- 能被 sqlc 當成 schema 來源（見 [0013](0013-postgresql-access.md)）。

## 考慮過的選項

| 選項 | 優點 | 缺點 |
| --- | --- | --- |
| [goose](https://github.com/pressly/goose) | SQL 檔可 embed 進執行檔；支援以 PostgreSQL advisory lock 避免同時執行；sqlc 可直接讀取 | — |
| golang-migrate | 使用普遍 | 當函式庫使用時介面較粗；多副本的鎖要自行處理 |
| Atlas | 宣告式 schema 與差異比對 | 部分功能為商業版；工具較重 |
| tern | 與 pgx 同作者 | 功能較少 |

## 決策

採用 goose：

- migration 以 SQL 撰寫，放在 `internal/store/migrations/`，以 `embed` 打包進執行檔。
- 由 `playcue migrate` 子指令執行，並以 PostgreSQL advisory lock 確保同一時間只有一個行程在執行。
- sqlc 以同一組 migration 檔作為 schema 來源。

## 後果

- job event 的時間分割表在執行期依需要建立與清理，不走 migration。
- 是否在 `serve` 啟動時自動執行 migration，於實作 `store` 時決定；Kubernetes 上也可以用 init container 或 Job 執行 `playcue migrate`。
