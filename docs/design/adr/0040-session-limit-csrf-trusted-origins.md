# 0040. session 數上限與 CSRF 信任來源沿用 AWX 的執行期設定

- 狀態：已採用
- 日期：2026-12-25

## 脈絡

ADR 0024 的「後果」列出兩項 session 相關、當時沒有實作的功能（#36）：

- 同一個使用者同時有效的 session 數上限。AWX 的執行期設定 `SESSIONS_PER_USER`（整數，最小 -1，-1 表示不限制）在 session 儲存後，依建立時間由新到舊保留前 N 個沒有過期的 session，刪除其他沒有過期的 session；過期的不計算。值為 0 時沒有特別處理，新的 session 也會被刪除。
- 反向代理改寫 `Host` 時，`Origin` 與 `Host` 不一致，`http.CrossOriginProtection` 拒絕 session 的寫入請求。AWX 以執行期設定 `CSRF_TRUSTED_ORIGINS`（字串的列表，預設空的，分類 System）讓 Django 信任這些來源；寫入時檢查每個值都有 scheme。Django 4 另外支援 `https://*.example.com` 的子網域萬用字元。

控制平面是多副本（ADR 0002），執行期設定存在資料庫，沒有快取。

## 考慮過的選項

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | 兩者都是執行期設定，名稱、範圍、說明沿用 AWX | 與 AWX 相同，可以由 API 修改，所有副本立即生效 | 信任來源設錯時，session 的寫入請求被拒絕（Basic、token 不受影響）；每個 session 寫入請求多讀一次設定 |
| B | 信任來源是啟動設定（旗標、環境變數） | 不會從 API 改壞；不必在請求中讀取 | 與 AWX 的設定位置不同，修改要重新啟動 |

## 決策

採用 A。

- `SESSIONS_PER_USER`：預設 -1。登入時在建立 session 的同一個交易中（刪除舊 cookie 的 session 之後），依 AWX 的規則刪除超過上限的 session；0 也同 AWX，新的 session 一起被刪除。被刪除的 session 不記稽核紀錄（與修改密碼時刪除 session 相同）。Basic、token 不建立 session，不受影響。
- `CSRF_TRUSTED_ORIGINS`：預設空的。`auth.CSRF` 在每個不安全方法的 session 請求（以及登入、POST 登出）讀取設定，加入 `http.CrossOriginProtection` 的信任來源後檢查；GET、HEAD、OPTIONS 不檢查也不讀取。讀取失敗時回 500，不視為 CSRF 失敗。
- 寫入 `CSRF_TRUSTED_ORIGINS` 時，沒有 scheme 的值以 AWX 的訊息拒絕；另外拒絕 `CrossOriginProtection` 不接受的格式（路徑等）與萬用字元（它只比對完全相同的來源，萬用字元永遠不會符合）。資料庫中不合格的值（例如之後的版本放寬了格式）略過並記 warning。

## 後果

- 部署在改寫 `Host` 的反向代理之後時，管理者以 Basic 或 token 設定 `CSRF_TRUSTED_ORIGINS`，不必重新部署。
- 與 AWX 不同：不支援子網域萬用字元，每個來源要分別列出。
- 每個 session 的寫入請求多一次設定的查詢；之後加入設定的快取時一併改善。
- `SESSIONS_PER_USER` 為 0 時無法以 session 登入（登入回應成功，但 cookie 已經無效），與 AWX 相同。
