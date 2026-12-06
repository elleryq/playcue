// Package runner 以 Go 實作 ansible-runner 串流模式的送出端（transmit）與
// 結果解析端（process），見 ADR 0006。執行節點上執行的仍是原版的
// `ansible-runner worker`。
//
// 格式以上游 ansible-runner 的 ansible_runner/streaming.py 與
// ansible_runner/utils/streaming.py 為準。串流是逐行的 JSON，只有 zip
// 內容例外：
//
//	送出：{"kwargs": {...}}\n
//	      {"zipfile": N}\n<base64 的 zip，沒有換行>
//	      {"eof": true}\n
//	回傳：{"status": "starting", ...}\n、event、{"status": "successful", ...}\n
//	      {"zipfile": N}\n<base64 的 artifacts zip>
//	      {"eof": true}\n
//
// N 是 zip 原始的位元組數，base64 文字的長度是 ceil(N/3)*4。
package runner
