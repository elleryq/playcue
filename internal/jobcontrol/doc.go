// Package jobcontrol 在 worker 行程中執行指派給它的工作（ADR 0047）：準備內容、以執行器送出、解析結果、處理取消，
// 並寫入最後的狀態。各類型的內容由 Handler 提供。Sweeper 由負責者執行，清除失效的 worker 留在執行節點上的工作
// （ADR 0048）。
package jobcontrol
