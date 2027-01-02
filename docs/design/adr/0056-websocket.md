# 0056. websocket：NOTIFY 只送工作的變更，各 api 副本從資料庫讀取事件，只送給看得到工作的連線

- 狀態：已採用
- 日期：2027-01-02

## 脈絡

AWX 以 websocket 即時送出工作的狀態與事件，UI 用它更新畫面（#65）。Playcue 的 `api` 是多副本、沒有 Redis（ADR 0002、0008），執行工作的 `worker` 與客戶端連線的 `api` 通常不是同一個行程。需要決定訊息如何送到各副本、誰可以收到，以及如何驗證連線。

AWX 24.6.1 的協定：

- 路徑以 `websocket/` 結尾。沒有驗證的連線在交握時回 403。連線後伺服器先送 `{"accept": true, "user": <id>}`。
- 客戶端送出 `{"groups": {"jobs": ["status_changed"], "job_events": [12]}, "xrftoken": "..."}`，每次都取代全部的訂閱。伺服器回覆 `groups_current`、`groups_left`、`groups_joined`，名稱是 `<群組>-<值>`。
- `xrftoken` 要與 `csrftoken` cookie 相同，否則回 `{"error": "access denied to channel"}`。
- 只有 `job_events`、`ad_hoc_command_events` 與 `workflow_events` 在訂閱時檢查能不能看到該工作。`jobs` 群組的狀態變更（工作的 id、類型與狀態）送給所有已登入的使用者。
- 連線建立之後不再檢查 session 與權限。

已知的使用者：

- AWX 的 UI，以及 awxkit 的 `WSClient`（測試用的函式庫）。
- `awx` CLI 的 `--monitor` **不使用** websocket，它定期讀取 REST API 的事件；`awx.awx` 的 `job_wait` 等模組也是。#65 原本以 CLI 的 monitor 為目標，這一點不成立。

限制：

- `NOTIFY` 的 payload 小於 8000 位元組，單一事件的輸出可能更大；含有 `NOTIFY` 的交易在 commit 時依序執行，事件要一批通知一次（ADR 0042）。
- Playcue 不發 `csrftoken` cookie，以 `http.CrossOriginProtection` 檢查寫入請求（ADR 0024）。websocket 的交握是 GET，這個檢查一律放行；瀏覽器也不以 CORS 限制 websocket，但會帶 cookie 與 `Origin`。

## 考慮過的選項

事件如何送到客戶端：

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A1 | `NOTIFY` 只送「工作 N 有新的事件」，有人訂閱該工作的副本才從資料庫讀取 | 沒有大小限制；通知遺漏時可以從上次的位置補上；沒有人訂閱時幾乎沒有成本 | 每批事件、每個有訂閱者的副本多一次查詢 |
| A2 | 內容放進 `NOTIFY`，太大時只送識別資料 | 小的事件不必讀取資料庫 | 兩種路徑；每個事件一個通知，commit 依序執行會拖慢事件的寫入；斷線時遺漏 |
| A3 | `worker` 直接連到各個 `api` 副本 | 不經過資料庫 | 副本之間要互相發現與驗證 |

誰送出狀態變更的通知：

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| B1 | `unified_jobs` 的 trigger，在狀態改變時送出 | 涵蓋所有的寫入，包括一次修改多筆的（worker 失聯、相依的工作失敗） | 行為不在 Go 程式中，要看 migration 才知道 |
| B2 | `job` 套件的每個寫入方法自行送出 | 看程式就知道 | 約十個地方，新增時容易遺漏，而且不會有錯誤 |

狀態變更送給誰：

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| C1 | 只送給看得到該工作的使用者 | 與 REST API 的可見範圍一致 | 每個變更要查詢權限 |
| C2 | 同 AWX，送給所有已登入的使用者 | 不必查詢 | 看得到其他組織有哪些工作在執行與結果 |

## 決策

採用 A1、B1、C1。協定的訊息格式同 AWX。

**路徑與驗證**

- `/api/controller/v2/websocket/`、`/api/v2/websocket/`、`/api/websocket/` 與 `/websocket/`。
- 使用既有的驗證器鏈：session、Basic、token 都可以，`read` 的 token 也可以。沒有憑證時在交握回 401（AWX 是 403）。
- 以 session 驗證時，交握要通過與寫入請求相同的來源檢查（含 `CSRF_TRUSTED_ORIGINS`），否則回 403。沒有這個檢查時，其他網站可以用使用者的 cookie 建立連線並讀取輸出。`xrftoken` 接受但不使用。
- websocket 不延長 session 的閒置逾時。
- 每分鐘重新確認憑證仍然有效，以及仍看得到訂閱的工作。憑證失效時關閉連線，看不到的工作取消訂閱。AWX 沒有這項檢查。

**訂閱的群組**

| 群組 | 值 | 內容 |
| --- | --- | --- |
| `jobs` | `status_changed` | 工作的狀態改變，只送看得到的工作 |
| `jobs` | `summary` | 執行過的工作結束、事件都已寫入，帶 `final_counter` |
| `job_events`、`ad_hoc_command_events`、`project_update_events` | 工作的 id | 該工作的事件，訂閱時檢查看不看得到 |

- 看不到與不存在的工作都回 AWX 的 `access denied to channel ...`，不影響同一個請求的其他群組。
- 其他名稱（`schedules`、`control`、`workflow_events` 等）可以訂閱，但目前不會有訊息，客戶端不必為 Playcue 修改。對應的功能加入時再送出。
- 訂閱之後才開始送出新的事件，同 AWX；之前的由 REST API 讀取，以 `counter` 銜接。

**送出**

- 狀態的 trigger 與 `job.SaveEvents` 使用同一個 channel，同一個工作的事件因此先於結束的狀態。payload 是工作的 id 與新的狀態，或表示有新的事件；每批事件一個通知。
- ADR 0042 規定 payload 只放識別資料。狀態是例外：等副本讀取時可能已經又改變，客戶端會漏掉中間的狀態。其他欄位仍從資料庫讀取。
- 每個副本記下每個訂閱中的工作送到哪個 `counter`，收到通知或 `Resync` 時讀取之後的事件，重新連線後不會遺漏事件。一個工作的事件由控制它的 worker 依序寫入，所以以 `counter` 接續是正確的。狀態的通知在副本與資料庫斷線期間會遺漏，客戶端要以 REST API 為準，同 AWX。
- 事件的內容已在寫入前遮蔽機密（ADR 0049），與 REST API 相同。

**資源限制**

- 來不及接收的連線（等待送出的超過 8 MiB，或單一寫入超過 10 秒）直接關閉，不拖慢其他連線，客戶端可以重新連線。
- 客戶端的訊息最多 64 KiB，一個連線最多訂閱 1,000 個工作，每個使用者在一個副本最多 100 個連線。
- 每 30 秒 ping 一次，沒有回應時關閉。停止副本時以 1001 關閉所有連線；`http.Server.Shutdown` 不處理 websocket，要另外關閉。

**套件**：`github.com/coder/websocket`（ISC 授權，沒有其他相依）。方法都接受 `context`，可以同時寫入，並能透過 `Unwrap` 使用現有包裝過的 `ResponseWriter`。`gorilla/websocket` 已是 receptor 的間接相依，但不支援 `Unwrap`，同時寫入也要自行處理。

**與 AWX 不同的地方**

- 狀態變更只送給看得到工作的人；`project_update_events` 也檢查權限。
- 要求取消執行中的工作時，不會立即送出 `canceled`，實際結束才送出；這段期間 REST API 的狀態也還是 `running`。
- 沒有 `limit_reached` 訊息：登入數超過上限而失效的 session，它的連線在一分鐘內關閉。
- 沒有設定 `UI_LIVE_UPDATES_ENABLED`。

## 後果

- 目前沒有必須使用它的客戶端，所以實作不在 v0.4，延到 v0.5。UI 排在更後面的階段，在那之前以自動測試確認協定。
- 每個 `api` 副本多一條專用的資料庫連線（`LISTEN`）。
- 事件約 1 秒分批寫入，客戶端看到的延遲也約 1 秒。
- 每個狀態改變都要查詢有訂閱的使用者看不看得到。連線很多時可以改為合併查詢或短暫快取。
- 前面有反向代理時要允許 websocket 的 `Upgrade`，閒置逾時要超過 30 秒。
- 使用者失去權限後，最多一分鐘內仍會收到已訂閱的工作的事件。
- 新增工作類型時，狀態由 trigger 涵蓋；事件的群組要另外加入。
