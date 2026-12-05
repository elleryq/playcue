// Package store 負責 PostgreSQL 存取、migration 與事件分割表。
//
// 連線使用 pgx v5 的 pgxpool（見 ADR 0013）；migration 使用 goose，SQL 檔
// 放在 migrations/ 並 embed 進執行檔（見 ADR 0014）。
package store
