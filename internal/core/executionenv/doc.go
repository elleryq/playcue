// Package executionenv 是 execution environment（執行 ansible 的容器映像檔，ADR 0050）：讀寫、決定工作使用哪一個，
// 以及組成 ansible-runner 的容器參數。控制平面不執行也不拉取映像檔（ADR 0004），由執行節點的 podman 處理。
package executionenv
