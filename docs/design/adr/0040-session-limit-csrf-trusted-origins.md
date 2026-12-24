# 0040. session 數上限與 CSRF 信任來源沿用 AWX 的執行期設定

- 狀態：已採用
- 日期：2026-12-25

## 脈絡

ADR 0024 的「後果」列出兩項 session 相關、當時沒有實作的功能（#36）：

- 同一個使用者同時有效的 session 數上限。AWX 的執行期設定 `SESSIONS_PER_USER`（整數，最小 -1，-1 表示不限制）在 session 儲存後，依建立時間由新到舊保留前 N 個沒有過期的 session，刪除其他沒有過期的 session；過期的不計算。值為 0 時沒有特別處理，新的 session 也會被刪除。
- `http.CrossOriginProtection` 在瀏覽器送出 `Sec-Fetch-Site: same-origin` 時直接通過；`same-site`、`cross-site` 的請求，以及沒有 `Sec-Fetch-Site` 但 `Origin` 與 `Host` 不一致的請求（例如舊的客戶端經過改寫 `Host` 的反向代理）被拒絕。UI 放在另一個子網域時，session 的寫入請求因此無法使用。AWX 以執行期設定 `CSRF_TRUSTED_ORIGINS`（字串的列表，預設空的，分類 System）讓 Django 信任這些來源；寫入時檢查每個值都有 scheme。Django 4 另外支援 `https://*.example.com` 的子網域萬用字元。

控制平面是多副本（ADR 0002），執行期設定存在資料庫，沒有快取。

## 考慮過的選項

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | 兩者都是執行期設定，名稱、範圍、說明沿用 AWX | 與 AWX 相同，設定的 API 完成後可以由 API 修改，所有副本立即生效 | 信任來源設錯時，session 的寫入請求被拒絕（Basic、token 不受影響）；每個 session 寫入請求多讀一次設定 |
| B | 信任來源是啟動設定（旗標、環境變數） | 不會從 API 改壞；不必在請求中讀取 | 與 AWX 的設定位置不同，修改要重新啟動 |

## 決策

採用 A。

- `SESSIONS_PER_USER`：預設 -1。登入時在建立 session 的同一個交易中（刪除舊 cookie 的 session 之後），依 AWX 的規則刪除超過上限的 session；0 也同 AWX，新的 session 一起被刪除。有上限時以 `FOR NO KEY UPDATE` 鎖住使用者（沒有上限時與原本相同是 `FOR SHARE`），同一個使用者的登入依序執行，刪除時看得到之前的登入建立的 session；剛建立的 session 一律當作最新的（`created` 是交易開始的時間）。AWX 的 signal 不是原子的，並行登入時可能超過上限。被刪除的 session 不記稽核紀錄（與修改密碼時刪除 session 相同）。Basic、token 不建立 session，不受影響。
- `CSRF_TRUSTED_ORIGINS`：預設空的。`auth.CSRF` 先以沒有信任來源的 `http.CrossOriginProtection` 檢查（session 請求、登入、POST 登出），不通過時才讀取設定、加入信任來源後再檢查一次；讀取失敗時回 500，不視為 CSRF 失敗。信任的來源可以送出帶 cookie 的跨來源寫入請求（cookie 是 `SameSite=Lax`，實際上是 same-site 的請求）。
- 寫入 `CSRF_TRUSTED_ORIGINS` 時，沒有 scheme 的值以 AWX 的訊息拒絕；另外拒絕 `CrossOriginProtection` 不接受的格式（路徑等）、萬用字元、大寫與寫出預設 port 的值（它與 Django 一樣逐字比對瀏覽器送出的 `Origin`，這些值永遠不會符合）。資料庫中不合格的值（例如之後的版本放寬了格式，或直接寫入資料表）略過，每個值只記一次 warning。

## 後果

- 目前還沒有設定的 API（scope.md 的 `settings`），要直接寫入 `settings` 表，這時不經過寫入時的檢查。設定的 API 完成後，管理者以 Basic 或 token 修改，不必重新部署。
- 與 AWX 不同：不支援子網域萬用字元，每個來源要分別列出。
- 只有沒通過基本檢查的寫入請求才查詢設定。
- 有 session 數上限時，同一個使用者的登入互相等待，也與以他為 actor 的寫入（`FOR SHARE`）互相等待，時間很短。
- 與 AWX 不同：刪除超過上限的 session 時沒有送出 `limit_reached` 的通知（還沒有 websocket）。
- `SESSIONS_PER_USER` 為 0 時無法以 session 登入（登入回應成功，但 cookie 已經無效），與 AWX 相同。
