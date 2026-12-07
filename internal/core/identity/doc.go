// Package identity 處理使用者、組織與團隊：資料的存取、領域規則的驗證，
// 以及本地密碼的設定與驗證（雜湊見子套件 password 與 ADR 0023）。
//
// 本套件不依賴 API 的形狀，controller API、gateway API 與 CLI 共用。
// 列表查詢以 internal/query 組成（[UserSchema]、[OrganizationSchema]、
// [TeamSchema] 是可以篩選與排序的欄位）；驗證錯誤是 *core.ValidationError，
// 物件不存在是 core.ErrNotFound。
//
// 組織與團隊的成員關係不在這裡，由 RBAC 的角色指派表示。
package identity
