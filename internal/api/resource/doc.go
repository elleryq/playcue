// Package resource 提供資源端點共用的 HTTP 層：列表（分頁、篩選、排序、搜尋）、
// 詳細頁（以 id 或 named URL 查詢）、建立、更新、刪除，以及關聯子端點
// （列出、associate、disassociate）。行為比照 DRF 的 generic view 與 AWX 的
// ListCreateAPIView、RetrieveUpdateDestroyAPIView、SubListCreateAttachDetachAPIView。
//
// controller API 與 gateway API 共用這個套件，差異（每頁筆數、非欄位錯誤的 key 等）
// 由 API 設定。資源只需提供以 query.Query 查詢的 List／Count，以及把資料轉成 API
// 表示的 Render；詳細頁、named URL 與子端點都透過同一個 List 查詢，之後加入 RBAC
// 的可見範圍時只需要在一個地方處理。
//
// 見 ADR 0022。
package resource
