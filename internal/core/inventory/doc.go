// Package inventory 是 inventory、host 與 group（ADR 0045）：讀寫、變數的驗證，以及產生給 ansible 的 inventory。
//
// host 與 group 不是 RBAC 的物件，權限來自所屬的 inventory。它們的寫入都經過 Edit：先鎖住 inventory，讓同一個
// inventory 的寫入依序執行，名稱與循環的檢查才不會與其他寫入衝突。
//
// 目前只有靜態的 inventory。
package inventory
