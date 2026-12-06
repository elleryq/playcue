// Package receptor 以內嵌的 receptor 套件執行 job（見 ADR 0005、0021）。
//
// 控制平面本身是 receptor mesh 上的一個節點（Start 建立的 Node），以 mTLS
// 連到 hop 或執行節點；Node.Executor 回傳把工作送到某個執行節點的執行器。
// 執行節點以 work-command 執行原版的 `ansible-runner worker`，可以直接使用
// 社群的 receptor 映像檔。
//
// 只有這個套件可以 import receptor 的套件。receptor 有全域狀態（log hook、
// workceptor.MainInstance），因此同一個行程同時只能有一個 Node。
//
// 使用上的限制見 ADR 0021「使用時的限制」，主要有：
//
//   - 送出工作一定使用 work TLS 並簽章，不提供關閉的設定。
//   - 每個節點的 node ID 在 mesh 上必須唯一；Node.Done 關閉而 Node.Err 為
//     ErrNodeStopped 時（例如 node ID 重複），呼叫端要讓 worker 結束或
//     readiness 失敗。
//   - job 結束後要 Release，並等本機的 unit 目錄刪除；Node.Close 等待進行中
//     的 Release。
package receptor
