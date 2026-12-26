// Package credential 處理 credential、credential type 與注入邏輯（ADR 0044）。
//
// 機密欄位以 internal/secret 加密後存放（ADR 0043）。明文只在驗證時與 Resolve 的結果中，不可記錄，
// 也不可放進錯誤訊息。
package credential
