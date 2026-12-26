// Package snapshot 儲存 project 快照（ADR 0007、0046）：不可變的目錄內容，由 project 同步產生，執行 job 時送到
// 執行節點。
//
// Store 是共用的儲存，Postgres 是它的實作；Cache 是每個副本在本機磁碟的讀取快取。
//
// 快照的內容（檔名、symlink）來自使用者的 repo，不可信任：解開與讀取都經過 os.Root，symlink 不會被跟隨到目錄之外。
package snapshot
