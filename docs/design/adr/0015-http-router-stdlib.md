# 0015. HTTP router：標準函式庫 ServeMux

- 狀態：已採用
- 日期：2026-12-05

## 脈絡

HTTP 層需要：

- controller API 的 `/api/v2/` 與 `/api/controller/v2/` 指向同一組 handler（見 [0003](0003-api-compatibility-scope.md)）。
- gateway API 的 `/api/gateway/v1/`。
- AWX 風格的 URL：一律以 `/` 結尾，含資源 id 與巢狀資源（例如 `/api/v2/job_templates/{id}/launch/`）。
- 驗證、RBAC、log、復原等 middleware。

Go 1.22 起，`net/http.ServeMux` 支援以 method 與路徑變數比對（例如 `GET /api/v2/users/{id}/`）。

## 考慮過的選項

| 選項 | 優點 | 缺點 |
| --- | --- | --- |
| 標準函式庫 `net/http.ServeMux` | 沒有額外相依；功能足夠 | middleware 與 route group 要自己串 |
| [chi](https://github.com/go-chi/chi) | 與標準函式庫相容；有 route group 與現成 middleware | 多一個相依 |
| echo、gin | 功能多 | 有自己的 context 型別，會滲透到所有 handler |

## 決策

採用標準函式庫 `net/http.ServeMux`，handler 一律使用標準的 `http.Handler`／`http.HandlerFunc`，middleware 以 `func(http.Handler) http.Handler` 串接。

## 後果

- 兩個 controller API 前綴以同一個註冊函式掛載兩次。
- handler 寫法與 chi 相容，若之後需要更多 routing 功能，可換成 chi 而不需改寫 handler。
