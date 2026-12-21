# 0035. 同一列中只有一組欄位的關聯可以當作外鍵排序

- 狀態：已採用
- 日期：2026-12-21

## 脈絡

[ADR 0034](0034-list-query-large-tables.md) 以 `query.Relation.Embedded` 宣告同一列中當作關聯資源的幾組欄位，並規定欄位本身不可有 `Column`，所以不能依它排序。當時的用途是稽核紀錄的物件與關聯物件，有兩組欄位，本來就不能當作外鍵。

稽核紀錄的操作者（controller API 的 `actor`、gateway API 的 `created_by`）也在同一列（`actor_id`、`actor_username`），但只有一組。它有 `Column`（`actor_id`），所以：

- `actor=` 與 `actor__isnull` 可以直接比較 `actor_id`。
- `order_by=actor`、`order_by=actor__username` 是 AWX 可以使用的排序，測試中也有。

0034 的規則不允許這種寫法，所以操作者仍以 self-join 的 `EXISTS` 篩選，排序則用純量子查詢。`actor_username` 也沒有索引（#82）。以 100 萬筆紀錄量測：

| 查詢 | 時間 |
| --- | --- |
| COUNT `actor__username=`（符合 5,000 筆） | 61 ms |
| COUNT `actor__username=`（符合 7 筆） | 72 ms |
| `order_by=actor__username` 第 2 頁 | 2,576 ms |

只去掉 self-join、不加索引時，planner 仍循序掃描，COUNT 約 55～75 ms；只加索引、保留 self-join 時，COUNT 約 9～43 ms。

## 考慮過的選項

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | 維持 self-join，只加 `actor_username` 的索引 | 不改 `query` | COUNT 仍要 9～43 ms；排序仍是純量子查詢 |
| B | 只有一組、而且一定存在（沒有 `Where`）的 `Embedded` 可以有 `Column`，排序時直接使用對應的欄位 | 與外鍵相同，可以比較 id 與排序；條件與排序都直接使用欄位的索引 | 放寬 0034 的規則 |
| C | 同 B，但允許有 `Where`，排序時以 `CASE WHEN <Where> THEN <欄位> END` 表示 | 適用範圍較大 | `actor=5` 以 `Column` 比較、不看 `Where`，`actor__id=5` 卻受 `Where` 限制，宣告不當時兩者結果不同；目前沒有需要的地方 |
| D | 在 `actor_username` 之外另建操作者的 Schema，以 `Column` 直接比較帳號 | 不用關聯 | 篩選的欄位名稱（`actor__username`）與 AWX 不同 |

## 決策

採用 B，並為 `activity_stream.actor_username` 加上 btree 索引。

- `Embedded.Where` 可以是空字串，表示這一組一定存在；條件不加上 `TRUE AND`。
- 欄位有 `Column` 時，`Embedded` 只能有一組且 `Where` 是空字串。`Schema.Check` 檢查這個規則，`orderExpr` 遇到其他情況時 panic。
- 經過這種關聯排序時（`order_by=actor__username`），直接使用對應的運算式（`actor_username`），不用純量子查詢。
- 0034 的其他規則不變：有多組時欄位不可有 `Column`，關聯資源的欄位不可再有關聯。
- 語意與 self-join 的 `EXISTS` 相同：self-join 一定找到同一列且只有一列，所以篩選（含 `not__`、`isnull`）與排序的結果都不變。

## 後果

- 100 萬筆紀錄時，`actor__username=` 的 COUNT 降到 0.6 ms 以下，`order_by=actor__username` 降到約 10 ms。
- `iexact`、`icontains`、`regex` 等以 `UPPER(...::text)` 或 `::text` 比較，用不到 btree 索引，仍要掃描（`icontains` 約 113 ms）。之後有需要時再評估 trigram 索引。
- migration 的 `CREATE INDEX` 沒有使用 `CONCURRENTLY`，建立索引期間寫不進稽核紀錄，依 [ADR 0033](0033-activity-stream.md) 變更也會失敗。目前還沒有發行版，資料量小；之後在大量資料上新增索引時，要評估 goose 的 `NO TRANSACTION` 與 `CREATE INDEX CONCURRENTLY`。
- 新增在同一列、只有一組的關聯時，可以用 `Embedded` 宣告並保留排序。
