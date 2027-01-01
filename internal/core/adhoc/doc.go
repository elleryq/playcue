// Package adhoc 實作 ad hoc command：不經過 job template，在 inventory 的 host 上執行一個 module（ADR 0055）。
//
// 建立之後不能修改。權限由呼叫端檢查，並在 Hold 鎖住使用的物件之後重新檢查。
//
// 鎖的順序是金鑰的登記、組織、credential、execution environment、inventory、工作，同 jobtemplate。
package adhoc
