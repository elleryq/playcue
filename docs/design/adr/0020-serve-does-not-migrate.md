# 0020. serve 不自動執行 migration

- 狀態：已採用
- 日期：2026-12-05

## 脈絡

[0014](0014-migrations-goose.md) 決定以 goose 執行 migration，並把「是否在 `serve` 啟動時自動執行 migration」留到實作 `store` 時決定。

相關的前提：

- `api` 與 `worker` 可以各自有多個副本（見 [0008](0008-process-roles.md)），升級時新舊版本的副本可能同時存在。
- migration 需要 DDL 權限；一般執行時只需要讀寫資料的權限。
- Kubernetes 上可以用 init container 或 Job 執行 `playcue migrate`；compose 可以用一次性的 service。

## 考慮過的選項

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | `serve` 啟動時自動執行 migration | 部署步驟最少 | 每個副本都要有 DDL 權限；升級時無法先確認 migration 再換版；多副本同時啟動要排隊等 lock |
| B | `serve` 不執行 migration，啟動時檢查 schema，有未套用的 migration 就拒絕啟動 | migration 是明確的部署步驟；`serve` 可以用權限較小的帳號；schema 不符時立即發現 | 部署時多一個步驟 |
| C | 同 B，另外提供旗標讓 `serve` 自動執行 | 小型部署方便 | 多一種行為要測試與說明；目前沒有需求 |

## 決策

採用 B：

- `playcue migrate` 是唯一會修改 schema 的指令，以 advisory lock 確保同一時間只有一個行程在執行。
- `playcue serve` 連上資料庫後檢查 schema，有未套用的 migration 時，以錯誤結束並提示執行 `playcue migrate`。
- goose 需要 `database/sql`，migration 時以 pgx 的 `stdlib.OpenDBFromPool` 借用同一個連線池；其他存取仍依 [0013](0013-postgresql-access.md) 直接使用 pgx。

## 後果

- 部署文件、compose 範例與 Helm chart 都要在 `serve` 之前執行 `playcue migrate`（compose 用一次性 service，Kubernetes 用 Job 或 init container）。
- 升級時，新版本的 `serve` 在 migration 完成前無法啟動；舊版本的副本要能在新 schema 上繼續運作，因此 migration 需要保持向後相容（例如先新增欄位，下一個版本再移除舊欄位）。
- 之後若小型部署確實需要，可再新增 ADR 加入選項 C。
