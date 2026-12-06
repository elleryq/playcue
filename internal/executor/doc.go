// Package executor 定義執行器介面：把 ansible-runner 的工作送到執行端
// （receptor mesh 上的執行節點，或 Kubernetes pod），並取回結果（見 ADR 0005）。
//
// 控制平面本身不執行 EE（見 ADR 0004）。各實作在子套件中：
//
//   - receptor：內嵌 receptor 套件，送到 mesh 上的執行節點。
//   - kubernetes：每個 job 建立一個 EE pod。
//   - executortest：直接在本機執行 `ansible-runner worker`，只用於測試。
//
// 執行器只負責搬運：Submit 以 runner.Transmit 送出工作，Work.Results 回傳
// worker 原始的輸出串流，由呼叫端以 runner.Process 解析。
package executor
