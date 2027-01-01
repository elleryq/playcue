// Package jobtemplate 實作 job template 與 job（ADR 0053）。
//
// 啟動 job 時複製 job template 的設定，加上啟動時提供的值（Prompts），之後修改 job template 不影響它。權限由呼叫端
// 檢查，並在 Lock 或 Prepare 鎖住物件之後重新檢查。
//
// 鎖的順序是金鑰的登記、組織、credential、execution environment、project、inventory、job template、工作。
package jobtemplate
