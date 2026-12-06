# 0021. 內嵌 receptor 套件作為 mesh 節點

- 狀態：已採用
- 日期：2026-12-06

## 脈絡

[0005](0005-executors-receptor-and-kubernetes.md) 決定 receptor mesh 執行器先試做 1A：引入 [receptor](https://github.com/ansible/receptor) 的 Go 套件，讓控制平面本身成為 mesh 上的節點。PoC 不順利時，改用 1B：在同一個映像檔中另外執行 receptor，透過 control socket 送出工作。需要確認兩件事：receptor 的套件能不能當函式庫使用，以及它帶進來多少相依套件。

PoC 在 `test/poc/receptor/`，是獨立的 Go module，不影響主 module。使用的版本與環境如下：

- receptor v1.6.11（Go module 與社群映像檔 `quay.io/ansible/receptor` 同版本）。
- 控制平面以 `pkg/netceptor`、`pkg/backends`、`pkg/workceptor` 組成節點，經由 hop 連到執行節點。
- 執行節點是社群 receptor 映像檔加上 ansible-core，以 work-command 執行 `ansible-runner worker`。
- 工作內容由 `internal/runner.Transmit` 產生，結果交給 `internal/runner.Process` 解析。

### 功能驗證結果

| 項目 | 結果 |
| --- | --- |
| 透過 hop 送到執行節點 | 成功；控制平面只連 hop，由 mesh 路由到 exec |
| mTLS | mesh 連線與送出工作的連線都用 mTLS。送出工作時憑證檢查 receptor node ID；不用 TLS 時被執行節點拒絕 |
| 工作簽章 | 以 RSA 金鑰簽章（JWT）。沒有簽章或金鑰不符時，執行節點拒絕 |
| 執行中斷線 | 停掉 hop 10 秒，job 在執行節點上繼續執行；連線恢復後結果補齊 |
| 控制平面重新啟動後接續 | 以同一個 node ID 與 data dir 重新建立節點，可以從頭重讀結果並等到結束 |
| 取消 | worker 回報 `canceled`，結果串流完整，有 eof |
| Release | 本機與執行節點上的 unit 都清除 |
| 結果格式 | 與直接執行 `ansible-runner worker` 相同，`runner.Process` 不需修改 |

### 當函式庫使用的觀察

- 上游 README 列出 netceptor 與 workceptor 可以當函式庫使用，套件內附 `example/`。
- 設定都可以用程式傳入，不需要 receptor 的 YAML 或命令列：TLS 設定用 `*tls.Config`，主機名稱或 node ID 的檢查由 `GetClientTLSConfig` 加上。
- 有幾處全域狀態，但都能在 `worker` 啟動時設定一次：
  - log 等級與輸出函式是全域的（`logger.SetGlobalLogLevel`、`logger.RegisterLogger`）。可以用 `RegisterLogger` 把輸出轉給 slog。
  - workceptor 的部分錯誤路徑直接使用全域的 `workceptor.MainInstance`，沒有設定時會 nil pointer panic。
  - 多個套件在 `init()` 向 receptor 的命令列框架（`ghjm/cmdline`）註冊設定型別。
- unit 的狀態以檔案存在 data dir：`stdin` 是送出的完整內容，含注入的憑證，權限 0600，release 時刪除；`stdout` 是從執行節點複製回來的結果，`status` 是狀態。重新啟動後掃描 data dir，繼續監看還沒結束的 unit。
- 第一次連不上執行節點時，`StartUnit` 回傳 `workceptor.ErrPending`，並在背景重試。這不是失敗，unit 的狀態才是準確的。
- remote unit 的 release 是非同步的。行程在 release 完成前結束時，下次啟動會繼續完成。
- 同一個 node ID 很快重新連上時，hop 上的舊連線還沒過期，路由最多等了約 10 秒才建立。
- receptor 沒有對 Go API 承諾相容性。以 v1.5.7 到 v1.6.11 為例：
  - PoC 用到的函式簽名都沒有改變，包括 `netceptor.New`、TLS 設定、`backends.NewTCPDialer`、`AddBackend`、`workceptor.New`、`AllocateRemoteUnit`、`StartUnit`、`GetResults`、`UnitStatus`、`CancelUnit`、`ReleaseUnit`。
  - 但其他公開的函式與方法有被移除或改簽名的，例如 `PacketConn.Cancel`、`KubeAPIWrapper` 的參數從 `*kubernetes.Clientset` 改為 `kubernetes.Interface`。
  - `workceptor.New` 的 data dir 傳空字串時，原本預設用暫存目錄，現在改為回傳錯誤。

### 相依套件與大小

以 `go build -ldflags='-s -w'` 比較：

| 組合 | build 中的 module 數 | 執行檔 |
| --- | --- | --- |
| 目前的 playcue | 13 | 14 MB |
| 只有 client-go（Kubernetes 執行器本來就需要） | 43 | 34 MB |
| PoC（receptor 套件 + `internal/runner`） | 67 | 48 MB |

`pkg/workceptor` 與 Kubernetes work type 在同一個套件，所以一定會帶進 client-go。不算 client-go，receptor 另外帶進約 22 個 module，主要是：

- quic-go（UDP backend）
- viper 與它的設定格式套件（hcl、toml、ini、properties 等）
- fsnotify
- golang-jwt
- highwayhash

執行檔約多 14 MB。

## 考慮過的選項

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| 1A | 內嵌 receptor 套件 | PoC 驗證全部需求可行；不多一個行程；設定由 playcue 統一管理（旗標、環境變數、設定檔）；log 進 slog；可直接取得 unit 狀態，不必解析 control socket 的文字回應 | 多約 22 個 module、14 MB；有全域狀態；Go API 沒有相容性承諾，升級時可能要改程式；client-go 版本與 Kubernetes 執行器綁在一起 |
| 1B | 同映像檔另外執行 receptor，透過 control socket 送出工作 | 與 AWX 相同，耦合最低；不受 receptor Go API 變動影響 | 映像檔不再只有一個執行檔（目前是 `scratch`）；要管理兩個行程的啟動、健康檢查與設定；receptor 的設定檔與 playcue 的設定分開；control socket 的回應要解析 |

## 決策

採用 1A，內嵌 receptor 套件。

PoC 已經驗證 0005 列出的需求：hop、mTLS、工作簽章、斷線後續讀結果。套件的介面足以當函式庫使用。主要代價是相依套件與執行檔大小，但其中最大的 client-go 本來就是 Kubernetes 執行器的相依。改用 1B 也有成本：映像檔不再是單一執行檔，部署與設定都會變複雜。整體來看，1A 較划算。

使用時的限制：

- 只有 `internal/executor/receptor` 可以 import receptor 的套件，其他套件只看到 [0005](0005-executors-receptor-and-kubernetes.md) 的執行器介面。
- receptor 的全域設定（log 等級、`RegisterLogger`、`workceptor.MainInstance`）在 `worker` 啟動時設定一次。同一個行程只有一個 mesh 節點。
- receptor 的版本固定在 `go.mod`。升級時要重跑 `test/poc/receptor` 的情境，之後改由執行器的整合測試涵蓋。
- data dir 內的 `stdin` 含有憑證。data dir 權限要限制，job 結束後要 release。

## 後果

- 主 module 會加入 receptor 與 client-go 等相依套件，執行檔約 50 MB。映像檔仍然只有單一執行檔。
- `worker` 需要以下設定：mesh 的 node ID、peer、TLS 憑證、簽章金鑰、data dir。這些設定依 [0016](0016-startup-configuration.md) 提供。
- data dir 放在本機磁碟時，副本重新啟動後無法接續 job，與 [0008](0008-process-roles.md) 的「副本失效時 job 失敗」一致。若要讓重新啟動的副本接續 job，node ID 要固定，data dir 也要持久化（例如 Kubernetes 的 StatefulSet）。PoC 已確認這種做法可行，留待之後的改進。
- Kubernetes 執行器的 client-go 版本，會受 receptor 要求的最低版本影響。兩者不相容時，要等 receptor 更新或暫時固定版本。
- 若之後 receptor 的 Go API 變動頻繁、相依套件造成安全更新負擔，或出現無法解決的版本衝突，就重新評估 1B。兩者對外的協定相同，執行器介面不需改變。
