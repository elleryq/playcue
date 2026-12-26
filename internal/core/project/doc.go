// Package project 處理 project。
//
// Fetcher 以 go-git 取得 git 的原始碼（ADR 0046）：控制平面的映像檔沒有 git，也不執行 git 的 hook 與 filter。
// 結果由 internal/snapshot 存成快照。
package project
