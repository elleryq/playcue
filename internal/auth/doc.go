// Package auth 提供可串接的驗證器（見 ADR 0024）：Basic、personal access token
// （Bearer，ADR 0032）與 session。之後的 OAuth2 bearer token 也使用 token 的驗證器。
//
// 每個驗證器有三種結果：沒有這種憑證（交給下一個）、驗證成功、憑證錯誤
// （回傳 *Error，不再嘗試其他驗證器）。[Chain] 依序嘗試；API 層把結果以
// [NewContext] 放進 request 的 context，endpoint 再依 [FromContext] 決定是否放行。
//
// session 存在 PostgreSQL（[Sessions]），cookie 是隨機 token，資料庫只存它的
// SHA-256。以 session 驗證的寫入請求以 http.CrossOriginProtection 檢查 CSRF；
// Basic 與 token 不檢查。
//
// token 存在 tokens 表（[Tokens]），同樣只存 SHA-256。它的 scope 限制可以使用的 HTTP 方法
// （[Identity.Allows]），由 endpoint 套件檢查。
package auth
