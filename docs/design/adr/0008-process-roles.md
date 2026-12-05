# 0008. 行程角色：api、worker、all

- 狀態：已採用
- 日期：2026-12-05

## 脈絡

單一執行檔（見 [0002](0002-single-binary-postgresql-only.md)）需要承擔的職責：

- HTTP API 與 websocket。
- 排程：依 schedule 建立 job、相依處理、指派節點。同一時間只能有一個副本在做。
- job 控制：transmit／process 與事件寫入。
- receptor mesh 節點。
- 定期維護：清理、健康檢查。

企業部署需要多副本與高可用，但規模目標是最多 500 台受管主機。

## 考慮過的選項

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| P1 | 只有一種角色，每個副本什麼都做 | 最簡單 | API 與 job 控制無法分開擴展；大量事件寫入會影響 API 回應 |
| P2 | `api`、`worker`、`all` 三種 | 可以分開擴展；mesh 節點只在 worker，身分單純 | 部署設定多一種選擇 |
| P3 | 更細的角色，例如 api、scheduler、controller、events、mesh 各自獨立 | 擴展最有彈性 | 對這個規模過度設計，又回到原版的複雜度 |

## 決策

採用 P2：

| 角色 | 職責 |
| --- | --- |
| `api` | HTTP API（controller API、gateway API 相容層）與 websocket |
| `worker` | 排程、job 控制、receptor mesh 節點、定期維護 |
| `all`（預設） | 兩者的全部職責，給小型部署與開發使用 |

- 只能有一個在做的工作，以 PostgreSQL advisory lock 從 `worker` 副本中選出負責者。
- websocket 訊息透過 PostgreSQL `NOTIFY` 送到所有 `api` 副本。
- 控制某個 job 的 `worker` 副本失效時，沿用 AWX 的做法，把它控制中的 job 標為失敗。

## 後果

- `api` 與 `worker` 可以各自調整副本數。
- 副本失效時，執行中的 job 會失敗，需要重新執行。原因是工作由該副本的 receptor 節點送出，結果串流也綁在它身上。接手執行中的 job 列為之後的改進。
