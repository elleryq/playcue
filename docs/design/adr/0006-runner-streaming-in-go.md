# 0006. ansible-runner 的 transmit／process 以 Go 實作

- 狀態：已採用
- 日期：2026-12-05

## 脈絡

AWX 透過 ansible-runner 的串流模式把工作送到執行節點：控制端以 `transmit` 打包，執行節點以 `ansible-runner worker` 執行，控制端再以 `process` 解析結果。

依上游 ansible-runner 的實作（`ansible_runner/streaming.py`、`ansible_runner/utils/streaming.py`），串流是逐行的 JSON：

| 方向 | 內容 |
| --- | --- |
| 送出 | `{"kwargs": {…}}`，接著 `{"zipfile": <位元組數>}` 與 base64 編碼的 zip（private data dir），最後 `{"eof": true}` |
| 回傳 | status（`{"status": …}`）、event（含 `counter`、`uuid`、`stdout` 等）、artifacts（`{"zipfile": …}` 加 base64 zip），最後 `{"eof": true}` |

## 考慮過的選項

| 選項 | 優點 | 缺點 |
| --- | --- | --- |
| 2A：以 Go 實作 transmit 與 process | 控制平面不需要 Python；格式單純 | 要自行追蹤上游格式的變動 |
| 2B：控制平面映像檔內附 Python 版 ansible-runner | 格式保證一致 | 映像檔變大；控制平面要管理 Python 行程 |

## 決策

採用 2A。執行節點與 Kubernetes pod 中仍是原版的 `ansible-runner worker`，EE 不需任何修改。

## 後果

- 主要工作量不在串流格式，而在 `kwargs` 與 private data dir 的內容：inventory、extra vars、憑證注入、環境變數、`ansible-playbook` 參數。這些以 AWX 的 `awx/main/tasks/jobs.py`（例如 `build_args`、`build_env`）為參考，不論選哪個選項都必須以 Go 實作。
- 執行節點上的 ansible-runner 版本以 `ansible-runner worker --worker-info` 檢查。
- 以實際的 `ansible-runner worker` 做相容測試，及早發現格式差異。
