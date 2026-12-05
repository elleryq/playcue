# 0013. PostgreSQL 存取：pgx、sqlc 與自寫的 filter 組裝

- 狀態：已採用
- 日期：2026-12-05

## 脈絡

Playcue 只依賴 PostgreSQL（見 [0002](0002-single-binary-postgresql-only.md)），因此會用到一般 `database/sql` 驅動程式支援不完整的功能：

- `LISTEN`／`NOTIFY`：背景工作派送與 websocket 廣播。
- advisory lock：選出負責者（見 [0008](0008-process-roles.md)）。
- `COPY`：批次寫入 job event。
- large object：project 快照（見 [0007](0007-project-sync-and-snapshots.md)）。

另外，AWX API 的列表端點支援豐富的查詢參數：欄位 lookup（`name__icontains`、`created__gt`）、跨關聯過濾（`inventory__name=`）、`or__`、`not__`、`search`、`order_by`。這些參數必須依每個資源的欄位白名單解析，才能避免任意欄位或關聯被查詢。

## 考慮過的選項

驅動程式採用 [pgx](https://github.com/jackc/pgx) v5，它直接支援上述所有功能。驅動程式之上的選項：

| 選項 | 優點 | 缺點 |
| --- | --- | --- |
| A：pgx + [sqlc](https://github.com/sqlc-dev/sqlc) + 自寫的 filter 組裝 | 固定查詢以 SQL 撰寫，由 sqlc 產生有型別的 Go 程式碼 | sqlc 不擅長動態查詢，列表過濾要自己組 |
| B：pgx + query builder（例如 squirrel） | 動態查詢方便 | 固定查詢也要手寫結果的對應 |
| C：ORM（ent、bun、gorm） | CRUD 快 | AWX 的 filter 語意仍要自行轉換；schema 綁在 ORM 的模型上 |

## 決策

採用 A：

- 驅動程式與連線池使用 pgx v5（`pgxpool`），不經過 `database/sql`。
- 固定查詢（單筆讀寫、狀態轉換、排程等）以 SQL 撰寫，由 sqlc 產生程式碼。
- 列表端點的過濾、排序、搜尋，由自寫的元件把 AWX 的查詢參數依欄位白名單轉成參數化的 SQL。
- `LISTEN`／`NOTIFY`、advisory lock、`COPY`、large object 直接使用 pgx 的 API。

## 後果

- 產生的程式碼要納入版本控制，CI 檢查是否與 SQL 一致。
- filter 組裝元件是 API 相容的核心之一，需要完整的測試，並以 AWX 的行為為準。
- RBAC 的可見範圍過濾要能與 filter 組裝結合（在同一個查詢中套用）。
