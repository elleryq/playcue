# 0021. 內嵌 receptor 套件作為 mesh 節點

- 狀態：已採用
- 日期：2026-12-06

## 脈絡

[0005](0005-executors-receptor-and-kubernetes.md) 決定 receptor mesh 執行器先試做 1A：引入 [receptor](https://github.com/ansible/receptor) 的 Go 套件，讓控制平面本身成為 mesh 上的節點。PoC 不順利時，改用 1B：在同一個映像檔中另外執行 receptor，透過 control socket 送出工作。需要確認兩件事：receptor 的套件能不能當函式庫使用，以及它帶進來多少相依套件。

PoC 在 `test/poc/receptor/`，是獨立的 Go module，不影響主 module。使用的版本與環境如下：

- receptor v1.6.11，Go module 與社群映像檔 `quay.io/ansible/receptor:v1.6.11` 同版本。
- 控制平面以 `pkg/netceptor`、`pkg/backends`、`pkg/workceptor` 組成節點，經由 hop 連到執行節點。
- 執行節點是社群 receptor 映像檔加上 ansible-core，以 work-command 執行 `ansible-runner worker`。
- 工作內容由 `internal/runner.Transmit` 產生，結果交給 `internal/runner.Process` 解析。

### 功能驗證結果

| 項目 | 結果 |
| --- | --- |
| 透過 hop 送到執行節點 | 成功；控制平面只連 hop，由 mesh 路由到 exec |
| mTLS | mesh 連線與送出工作的連線都用 mTLS。送出工作時，憑證檢查 receptor node ID；不用 TLS 時被執行節點拒絕 |
| 工作簽章 | 以 RSA 金鑰簽章（JWT）。沒有簽章或金鑰不符時，執行節點拒絕 |
| 執行中斷線 | 停掉 hop 10 秒，job 在執行節點上繼續執行；連線恢復後結果補齊 |
| 控制平面重新啟動後接續 | 以同一個 node ID 與 data dir 重新建立節點，可以從頭重讀結果並等到結束 |
| 取消 | 這次測試中 worker 回報 `canceled`，結果串流有 eof。但執行節點在 SIGINT 逾時後會送 SIGKILL，因此不保證有 eof，要以 unit 的狀態為準 |
| Release | 等本機的 unit 目錄刪除後才結束行程，本機與執行節點上都沒有殘留 |
| 結果格式 | 與直接執行 `ansible-runner worker` 相同，`runner.Process` 不需修改 |

以 `-race` 建置的 PoC 跑完以上情境，沒有偵測到 data race。

### 當函式庫使用的觀察

**介面與設定**

- 上游 README 列出 netceptor 與 workceptor 可以當函式庫使用，套件內附 `example/`。
- 設定都可以用程式傳入，不需要 receptor 的 YAML 或命令列。TLS 設定用 `*tls.Config`，主機名稱或 node ID 的檢查由 `GetClientTLSConfig` 加上。

**全域狀態**

- log 等級與輸出函式是全域的（`logger.SetGlobalLogLevel`、`logger.RegisterLogger`）。可以用 `RegisterLogger` 把輸出轉給 slog，但訊息由 receptor 格式化，沒有結構化的屬性。
- workceptor 的部分錯誤路徑直接使用全域的 `workceptor.MainInstance`，沒有設定時會 nil pointer panic。
- 多個套件在 `init()` 向 receptor 的命令列框架（`ghjm/cmdline`）註冊設定型別。
- 因為有全域狀態，同一個行程只能有一個 mesh 節點。整合測試要建立多個節點時，必須分開行程。

**初始化順序**

`workceptor.New` 會掃描 data dir，並在背景接續還沒結束的 unit；其中還沒完成的 release 或 cancel 需要簽章。因此順序必須是：

1. `workceptor.New`。
2. 設定 `SigningKey` 與 `MainInstance`。
3. `AddBackend` 連上 mesh。

背景接續的 unit 要有路由才會動作，所以只要照這個順序就不會讀到未設定的值。

`workceptor.New` 讀取 status 檔失敗時，錯誤路徑會用到 `MainInstance`，這時它還是 nil。這是上游的限制，receptor 本身的初始化順序也一樣。

**unit 的檔案與非同步行為**

- unit 的狀態以檔案存在 `<data dir>/<node ID>/<unit ID>/`，換了 node ID 就找不到舊的 unit。
  - `stdin`：送出的完整內容，含注入的憑證。
  - `stdout`：從執行節點複製回來的結果。
  - `status`：狀態。
- 第一次連不上執行節點時，`StartUnit`、`CancelUnit`、`ReleaseUnit` 都回傳 `workceptor.ErrPending`，並在背景重試。這不是失敗，unit 的狀態才是準確的。
- remote unit 的 release 是非同步的：執行節點上的 unit 釋放後，才在背景刪除本機目錄。
  - 行程在這之前結束時，`stdin` 會留在磁碟上。
  - 只有以同一個 data dir 重新啟動時，才會繼續完成。
- `GetResults` 只在 unit 為 Succeeded 或 Failed 且讀完 stdout 時才關閉 channel。Canceled 不算結束，呼叫端要自己取消 ctx，否則上游讀檔的 goroutine 與 fd 會一直留著。
- `AllocateRemoteUnit` 的 ttl 為空字串時不會過期。執行節點一直連不上時，unit 會一直 pending，`stdin` 也一直留著。

**node ID**

- 經由同一個 hop 時，第二個同 ID 的節點會被拒絕（`rejected connection ... node ID we are already connected to`），直到第一個離線才連得上。PoC 中，同一個 node ID 重新啟動時，hop 上的舊連線還沒逾時，路由等了 10 到 30 秒。
- 依上游原始碼（`pkg/netceptor`），同 ID 的節點經由不同的 peer 連進 mesh 時，較舊的節點偵測到重複後會自行 `Shutdown`。行程本身仍然存活。

**API 相容性**

receptor 沒有對 Go API 承諾相容性。以 v1.5.7 到 v1.6.11 為例：

- PoC 用到的函式簽名都沒有改變，包括 `netceptor.New`、TLS 設定、`backends.NewTCPDialer`、`AddBackend`、`workceptor.New`、`AllocateRemoteUnit`、`StartUnit`、`GetResults`、`UnitStatus`、`CancelUnit`、`ReleaseUnit`。
- 其他公開的函式與方法有被移除或改簽名的，例如 `PacketConn.Cancel`，以及 `KubeAPIWrapper` 的參數從 `*kubernetes.Clientset` 改為 `kubernetes.Interface`。
- `workceptor.New` 的 data dir 傳空字串時，原本預設用暫存目錄，現在改為回傳錯誤。

### 相依套件與大小

以目前的 playcue（`cmd/playcue`）為基準，依序加入套件後，以 `go build -ldflags='-s -w'` 建置：

| 組合 | build 中的 module 數 | 執行檔 |
| --- | --- | --- |
| 目前的 playcue | 13 | 14 MB |
| 加上 client-go v0.31.3（Kubernetes 執行器本來就需要） | 53 | 39 MB |
| 再加上 receptor v1.6.11 | 76 | 54 MB |

`pkg/workceptor` 與 Kubernetes work type 在同一個套件，所以一定會帶進 client-go。不算 client-go，receptor 另外帶進 23 個 module，執行檔多約 14.5 MB。主要的套件：

- quic-go（UDP backend）
- viper 與它的設定格式套件（hcl、toml、ini、properties 等）
- fsnotify
- golang-jwt
- highwayhash

viper 只是 receptor 的傳遞相依，playcue 的設定仍以 kong 處理（[0017](0017-cli-kong.md)）。

## 考慮過的選項

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| 1A | 內嵌 receptor 套件 | PoC 驗證全部需求可行；不多一個行程；設定由 playcue 統一管理（旗標、環境變數、設定檔）；log 進 slog；可直接取得 unit 狀態，playcue 本身不需要解析 control socket 的文字回應 | 多 23 個 module、約 14.5 MB；有全域狀態與初始化順序的限制；Go API 沒有相容性承諾，升級時可能要改程式；client-go 的升級受 receptor 能否編譯限制 |
| 1B | 同映像檔另外執行 receptor，透過 control socket 送出工作 | 與 AWX 相同，耦合最低；不受 receptor Go API 變動影響 | 映像檔不再只有一個執行檔（目前是 `scratch`）；要管理兩個行程的啟動、健康檢查與設定；receptor 的設定檔與 playcue 的設定分開；control socket 的回應要解析 |

## 決策

採用 1A，內嵌 receptor 套件。

PoC 已經驗證 0005 列出的需求：hop、mTLS、工作簽章、斷線後續讀結果。套件的介面足以當函式庫使用。主要代價是相依套件與執行檔大小，但其中最大的 client-go 本來就是 Kubernetes 執行器的相依。改用 1B 也有成本：映像檔不再是單一執行檔，部署與設定都會變複雜。整體來看，1A 較划算。

使用時的限制：

**套件邊界與版本**

- 只有 `internal/executor/receptor` 可以 import receptor 的套件，其他套件只看到 [0005](0005-executors-receptor-and-kubernetes.md) 的執行器介面。
- receptor 的版本固定在 `go.mod`。升級時要重跑 `test/poc/receptor` 的情境，之後改由執行器的整合測試涵蓋。

**初始化與全域狀態**

- receptor 的全域設定在 `worker` 啟動時設定一次。同一個行程只有一個 mesh 節點。
- 初始化依上述順序：`workceptor.New` → `SigningKey`、`MainInstance` → `AddBackend`。
- mesh 節點使用 `worker` 生命週期的 ctx，不可使用單一 job 或請求的 ctx。
- log 以 `RegisterLogger` 轉給 `serve` 建立的 logger，並加上固定屬性，例如 `component=receptor`。這是 [0018](0018-logging-slog.md)「logger 由參數傳入」的例外：hook 是全域的，訊息也沒有結構化屬性。

**node ID 與 mesh 節點**

- 每個 `worker` 副本的 node ID 必須在 mesh 上唯一。
  - 預設沿用 `--node-name`，也就是 hostname。
  - 每個副本要有一張含自己 node ID 的憑證。
- 執行器要監看 `NetceptorDone()`。mesh 節點自行關閉時（例如 node ID 重複），要讓 `worker` 結束或 readiness 失敗，不可只有行程存活。

**送出工作與清理**

- 送出工作一定要使用 work TLS 並簽章，不提供關閉的設定。
  - `stdin` 含有注入的憑證。沒有 work TLS 時，mesh 的 TLS 只保護每一段連線，hop 讀得到明文。
  - receptor 只在參數有 `secret_*` 時拒絕非 TLS，不檢查 `stdin`。
- `StartUnit`、`CancelUnit`、`ReleaseUnit` 回傳 `ErrPending` 時視為已受理，以 unit 的狀態為準。
- data dir 權限為 0700，只有 playcue 的 UID 能讀。
- job 結束後要 release，並等本機的 unit 目錄刪除。優雅關閉時要等待進行中的 release。
- 讀取結果時每次使用自己的 ctx，結束時取消。
- 正式實作要設定 ttl，或由 scheduler 控制送出的逾時，避免執行節點一直連不上時 unit 無限期 pending。上游在 ttl 大於簽章有效期（`SigningExpiration`，預設 5 分鐘）時會發出警告，兩者要一起設定。

## 後果

**執行檔與設定**

- 主 module 會加入 receptor 與 client-go 等相依套件，執行檔約 54 MB。映像檔仍然只有單一執行檔。
- `worker` 需要以下設定：mesh 的 node ID、peer、TLS 憑證、簽章金鑰、data dir。這些設定依 [0016](0016-startup-configuration.md) 提供。

**副本重新啟動與失效**

- 要讓重新啟動的副本接續 job，node ID 必須固定，data dir 也要持久化，例如 Kubernetes 的 StatefulSet 搭配 PVC。PoC 已確認這種做法可行。
  - Deployment 的 pod 名稱每次重建都會改變，hostname 當 node ID 時接不上舊的 unit。
  - 在接續做好之前，維持 [0008](0008-process-roles.md) 的做法：副本失效時，把它控制中的 job 標為失敗。
- 已知缺口：副本失效後，remote unit 仍在執行節點上繼續執行，playbook 仍在改受管主機，資料庫卻已標為失敗。
  - data dir 是持久的：`workceptor.New` 會自動接續這些 unit，與資料庫的狀態不一致。`worker` 啟動時要比對資料庫，取消並 release 不屬於執行中 job 的 unit。
  - data dir 遺失：執行節點上的 unit 沒有人取消或 release，要另外設計清除的機制，例如依 unit 的建立者與存活時間，在執行節點上取消並 release。
  - 這兩點在實作 receptor 執行器時另寫 ADR 決定。

**升級風險**

- Kubernetes 執行器升級 client-go 時，receptor 的 `pkg/workceptor` 必須能以該版本編譯。不能編譯時，要等 receptor 更新，或暫緩升級 client-go。
- 若之後 receptor 的 Go API 變動頻繁、相依套件造成安全更新負擔，或出現無法解決的版本衝突，就重新評估 1B。兩者對外的協定相同，執行器介面不需改變。
