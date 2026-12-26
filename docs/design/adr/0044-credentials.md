# 0044. credential：內建類型定義在程式中，整個 inputs 視為機密，擁有者以角色指派表示

- 狀態：已採用
- 日期：2026-12-26

## 脈絡

執行 job、同步 project 與拉取 EE 映像檔都需要憑證（#55）。v0.4 需要 Machine、Source Control、Vault、Container Registry 四種類型，並以 `awx.awx.credential` 模組建立。

AWX 的做法：

- credential type 是資料表，內建類型的定義在程式中，啟動時寫入資料表；也可以自訂類型，以 Jinja2 範本描述注入方式。
- credential 的 `inputs` 是 JSON，機密欄位各自加密。建立時以 `user`、`team`、`organization` 之一指定擁有者。
- 角色的對象有限制：不能把 credential 的角色給組織以外的使用者或團隊。

加密依 ADR 0043，權限依 ADR 0025 與 0029，稽核依 ADR 0033。

## 考慮過的選項

類型的定義：

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A1 | 資料表只有識別與名稱，輸入欄位與注入方式在 Go | 定義與注入的程式在一起，不會不一致；修改欄位不需要 migration | 自訂類型之後要另外存放定義 |
| A2 | 定義全部存在資料表 | 自訂類型與內建類型相同 | 注入仍在程式中，兩邊可能不一致；多副本升級期間會看到不同的定義 |

擁有者：

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| B1 | 只有 `organization` 是欄位，使用者與團隊以角色指派表示 | 同 AWX；權限只有一個來源 | 擁有者要從指派查詢 |
| B2 | 另外存 `user_id`、`team_id` | 查詢簡單 | 與角色指派重複，可能不一致 |

## 決策

採用 A1 與 B1。

**類型**

- `credential_types/` 唯讀，只有四種內建類型；POST、PUT、PATCH、DELETE 回 405（AWX 對內建類型是 403）。自訂類型在需要時另外決定。
- 欄位的名稱、說明與驗證訊息沿用 AWX。必填欄位同 AWX 只在使用時檢查，所以可以先建立不完整的 credential。
- SSH 私鑰的格式錯誤時，訊息不附上內容（AWX 會附上開頭的部分）。

**機密**

- 機密欄位各自加密，綁定 credential 的 id 與欄位名稱。空字串與 `ASK`（啟動時詢問）不是機密，以明文存放。
- API 輸出 `$encrypted$`；寫入 `$encrypted$` 表示保留原本的值，建立時使用則是錯誤。`inputs` 不可篩選或排序。
- 稽核紀錄把整個 `inputs` 視為敏感，只記錄有修改，不記錄哪個欄位。帳號等不是機密的欄位也不輸出。
- `vault_id` 建立後不能修改或移除。AWX 只檢查請求中有 `vault_id` 的情況，省略時會移除。
- 無法解密的值（金鑰遺失）可以用新的值取代；要保留它時回 400。

**擁有者與權限**

- 新增 `view_`、`change_`、`delete_`、`use_`、`add_credential`，以及內建角色 Credential Admin、Credential Use、Organization Credential Admin。Organization Admin 包含全部，Platform Auditor 可以檢視。
- 建立時 `user`、`team`、`organization` 恰好指定一個：
  - `user`：個人的 credential，沒有組織，該使用者得到 Credential Admin。可以替自己，或替有權修改的使用者建立。
  - `team`：屬於團隊的組織，團隊得到 Credential Use。需要 `change_team`。
  - `organization`：需要組織的 `add_credential`。
  - 建立者如果不能管理建立的 credential（例如只是團隊的管理者），另外得到 Credential Admin。
- 看不到的使用者、團隊、組織與不存在的回應相同。
- 角色的對象必須是 credential 的組織的成員或團隊；superuser 不受限制，另一個例外是上述的建立者：團隊的管理者即使不是組織的成員，也能管理自己建立的 credential。個人的 credential 只有 superuser 能分享給其他使用者，不能指派給團隊。
- 移到其他組織需要新組織的 `add_credential`；改為沒有組織只有 superuser 可以。
- PUT 沒有送出 `organization` 或 `inputs` 時保留原本的值。DRF 會套用預設值，也就是移出組織並清空機密，這通常不是呼叫者要的。

**注入**

- `Service.Resolve` 解密並填入預設值與啟動時提供的值，不檢查權限；呼叫端要在啟動 job 時檢查 `use_credential`。
- Machine 與 Vault 轉成 ansible 的參數、`env/ssh_key` 與密碼提示的回應。值以 `--name=value` 傳遞，開頭是 `-` 時不會被當作其他參數。Source Control 與 Container Registry 由 git checkout（#58）與執行器（#56）直接使用。
- 持有明文的型別不輸出內容，避免意外寫入 log。

## 後果

- 依 ADR 0027，要修改使用者必須涵蓋他所有的權限。使用者有個人的 credential 之後，組織的管理者就不能再修改這個使用者（包括重設密碼），只有 superuser 可以。依 ADR 0029，組織的管理者也不能把這個使用者加入組織。這避免以重設密碼取得別人的個人 credential。
- 內建角色使用了三個新的名稱；已有同名的自訂角色時 `migrate` 會失敗並列出它們，要先改名。
- 刪除使用者時會清除 credential 的 `created_by`／`modified_by`，與同時修改這個 credential 的請求可能 deadlock，與團隊、組織相同，在 #88 一起處理。
- 刪除使用者不會刪除他個人的 credential，之後只有 superuser 看得到（同 AWX）。刪除組織會刪除組織的 credential，並逐一留下稽核紀錄。
- 把 credential 移到其他組織時，原本的角色指派保留，原組織中得到指派的人仍有權限。
- 目前不提供 `copy`、`access_list`、`object_roles`、`input_sources`（外部機密系統）與 `test`，`awx.awx.credential` 的 `copy_from` 因此不能使用。能存取 credential 的使用者以 `role_user_access/` 查詢（ADR 0031）。
- 之後新增的內建類型要同時加入 migration 與 `credential.builtins`；升級期間舊版本的副本不認得新的類型，輸出時仍會遮蔽密文。
- 之後的資源（project、job template）參照 credential 時，要在交易中檢查 `use_credential`。
