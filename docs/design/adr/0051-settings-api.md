# 0051. 設定的端點兩套 API 共用，沒有送出的設定不變，拒絕不存在的名稱，每個改變的設定各有一筆稽核紀錄

- 狀態：已採用
- 日期：2026-12-27

## 脈絡

執行期設定存在 PostgreSQL（ADR 0016），目前只能直接修改資料庫。要提供 API（#64），並讓 `awx.awx.settings` 與 `ansible.platform.settings` 模組可以使用。

AWX 的做法：

- `settings/` 列出分類，`settings/<分類>/` 是該分類所有設定組成的物件。`all` 是全部，`changed` 是修改過的。
- superuser 可以修改，System Auditor 可以讀取。
- PUT 沒有送出的設定改為預設值，PATCH 不變。
- 不存在的名稱與唯讀的設定會被忽略，回應仍是 200。

兩個模組都先讀取 `settings/all/`，都相同時不送出請求。有不同時，`awx.awx` 以 PATCH 送出指定的全部設定，`ansible.platform` 以 PUT 只送出不同的設定。

## 考慮過的選項

PUT 沒有送出的設定：

| 選項 | 優點 | 缺點 |
| --- | --- | --- |
| 改為預設值（AWX） | 符合 PUT 的語意 | `ansible.platform.settings` 修改一個設定，會把其他的都改回預設值 |
| 不變 | 兩個模組都能使用，也不會意外放寬安全設定 | 與 AWX 不同 |

不存在的名稱：

| 選項 | 優點 | 缺點 |
| --- | --- | --- |
| 忽略（AWX） | 可以直接使用 AWX 的設定檔 | 拼錯的安全設定看起來有生效 |
| 回 400 | 立即發現 | 送出 Playcue 沒有的設定會失敗 |

## 決策

**端點**

- controller API 與 gateway API 都提供 `settings/` 與 `settings/<分類>/`，內容相同：同一個註冊表，名稱沿用 AWX。gateway 不使用上游自己的名稱（例如 `gateway_access_token_expiration`）。
- 權限同 AWX：superuser 可以修改，Platform Auditor 只能讀取，其他人的 `settings/` 是空的列表，分類是 403。
- PUT 與 PATCH 相同，沒有送出的設定不變。
- 不存在或不屬於這個分類的名稱回 400，任何一個設定不合格時全部不修改。唯讀的設定（`INSTALL_UUID`）會被忽略，讓 GET 的內容可以原樣送回。
- `DEFAULT_EXECUTION_ENVIRONMENT` 必須是存在的 execution environment 的 id，否則回 400。之後刪除它時設定不變，使用它的工作會失敗並說明原因（ADR 0050）。
- 與 GET 的內容相同的設定不變，也不檢查：較新的版本寫入的內容，或資料庫中不合格的值，不會擋住其他設定的修改。
- 不合格的值不會改用預設值的設定（`NoFallback`，例如保留天數），GET 顯示資料庫中原本的值，不顯示預設值。否則原樣送回時會寫入最寬鬆的預設值。
- DELETE 讓分類中的設定回到預設值，同 AWX；`all` 與 `changed` 是全部的設定。
- 型別的轉換同 DRF，例如整數可以是字串。
- 加密的設定輸出 `$encrypted$`，寫入這個值表示不變（ADR 0043）。

**寫入**

- 與目前的值相同的設定不寫入；改為預設值與恢復預設值相同，都刪除資料列。資料庫中因此只有與預設值不同的設定。
- 在一個交易中先鎖住操作者並重新檢查權限，再鎖住設定。修改設定的交易以 advisory lock 依序執行：沒有修改過的設定沒有資料列可以鎖。

**稽核**

- 每個改變的設定各有一筆紀錄，物件類型是 `setting`，名稱是設定的名稱。操作一律是 `update`，`changes` 是 `{設定名稱: [舊, 新]}`，恢復預設值時新的值是預設值。AWX 第一次修改是 `create`，恢復預設值是 `delete`，看不出原本或之後生效的值；它的 `changes` 以 `value` 為 key。
- 加密的設定在紀錄中是 `$encrypted$`，不寫入值。
- 只有 superuser 與 Platform Auditor 看得到（ADR 0033）。

## 後果

- 設定立即生效，不必重新啟動。
- 明確設定成與預設值相同的值不會保存，之後的版本改變預設值時會跟著改變。
- 從 AWX 匯出的設定要先移除 Playcue 沒有的項目才能匯入，包括物件中的 key：`OAUTH2_PROVIDER` 只接受 `ACCESS_TOKEN_EXPIRE_SECONDS`。
- `DELETE settings/all/` 會一次恢復全部的設定，包括保留天數：原本設為較長的保留天數時，恢復後較舊的稽核紀錄會被刪除。
- `ansible.platform.settings` 文件中的設定名稱多數不能使用，要改用 AWX 的名稱。
- 不提供 AWX 的 `settings/logging/test/` 與每個使用者的設定（`user` 分類）。

## 參考資料

- [AWX 的 settings 端點](https://github.com/ansible/awx/blob/24.6.1/awx/conf/views.py)
- [awx.awx.settings 模組](https://github.com/ansible/awx/blob/24.6.1/awx_collection/plugins/modules/settings.py)
