// Package query 把列表端點的查詢參數（篩選、搜尋、排序、type）依資源的欄位白名單
// 轉成參數化的 PostgreSQL 查詢（ADR 0013、0022）。
//
// 語意以 django-ansible-base 的 FieldLookupBackend、OrderByBackend、
// TypeFilterBackend 與 DRF 的 SearchFilter 為準；AWX 與平台閘道的列表端點都使用
// 這幾個 filter backend。
//
// 資源以 Schema 描述可以篩選與排序的欄位，不在 Schema 中的欄位一律拒絕。
// SQL 片段中以 {t} 代表目前資源的資料表別名、{r} 代表關聯資源的別名，
// 實際的別名在組 SQL 時才決定，所以同一個 Schema 可以出現在巢狀的關聯中。
//
// 這個套件只組 SQL 與參數，不執行查詢；執行由 store.List／store.Count 負責。
package query
