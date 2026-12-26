// Package job 處理 job、project update 與 ad hoc command 共用的欄位與狀態轉換（ADR 0047）。
//
// 狀態依序為 new → pending → waiting → running → successful／failed／error／canceled，與 AWX 相同。寫入狀態一律經過
// 這個套件：建立與取消由 API 呼叫，pending → waiting 由 internal/scheduler，之後由 internal/jobcontrol。
package job
