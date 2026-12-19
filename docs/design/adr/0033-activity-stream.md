# 0033. 稽核：在寫入的交易中明確記錄，一份紀錄以兩套 API 的格式輸出

- 狀態：已採用
- 日期：2026-12-16

## 脈絡

[scope.md](../scope.md) 要求所有資源變更都有紀錄，並以組織隔離。v0.3 先接上使用者、組織、團隊、token、角色與角色指派，之後的資源（credential、inventory 等）沿用同一套機制。登入與登出也要記錄。

公開的上游有兩種格式：

| | AWX（Apache-2.0） | django-ansible-base（DAB，Apache-2.0） |
| --- | --- | --- |
| 端點 | `activity_stream/`，各物件另有 `activity_stream/` 子端點 | `activitystream/`，物件的 `related` 連到帶篩選的列表 |
| 物件 | `object1`、`object2` 是類型名稱，以每種類型一個多對多關聯連到物件 | `content_type`、`object_id`，另有 `related_*` |
| `changes` | 建立與刪除是 `{欄位: 值}`，修改是 `{欄位: [舊, 新]}` | `added_fields`、`changed_fields`、`removed_fields` |
| 操作 | `create`、`update`、`delete`、`associate`、`disassociate` | 相同 |
| 操作者 | `actor`，另存一份帳號與姓名，使用者刪除後仍可顯示 | `created_by` |
| 物件刪除後 | 與物件的關聯消失，一般使用者看不到，摘要也沒有名稱 | 保留類型與 id |
| 敏感欄位 | `hidden` | `$encrypted$` |
| 角色指派 | `associate`、`disassociate` | 只寫 log，不寫入 activity stream |
| 開關與清理 | 可以用 `ACTIVITY_STREAM_ENABLED` 關閉；清理指令預設刪除 90 天前的紀錄 | 沒有清理 |

兩者都以 Django 的 signal 自動記錄。Playcue 沒有 ORM，需要自行決定在哪裡記錄。

## 考慮過的選項

在哪裡記錄：

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | `core` 與 `auth` 的寫入方法在同一個交易中明確寫入 | CLI 與兩套 API 都會記錄；欄位、遮蔽與操作的意義由程式決定 | 新增寫入方法時可能忘記 |
| B | 資料庫 trigger | 不會遺漏，包含 cascade | 操作者要經由 session 變數傳入；看不出「撤銷角色」這類意義；敏感欄位的處理分散到 SQL |
| C | 在 HTTP 層依請求記錄 | 容易加上 | CLI 與背景工作沒有紀錄；不在同一個交易中 |

如何處理登入與登出：

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | 視為 `session` 的 `create` 與 `delete` | 操作仍是上游的五種，客戶端不受影響 | 要以類型篩選才找得到登入 |
| B | 新增 `login`、`logout` 兩種操作 | 意義直接 | 上游的 `operation` 是固定的選項，客戶端可能不認得 |
| C | 只寫 log，同目前的做法 | 不必修改 | 不符合需求：log 與稽核紀錄是分開的（[ADR 0018](0018-logging-slog.md)） |

## 決策

兩者都採用 A。

### 記錄的方式

- `internal/audit` 提供寫入紀錄的函式，只接受交易。變更與紀錄在同一個交易中：變更失敗時沒有紀錄，**紀錄寫入失敗時變更也失敗**。
- 修改與刪除要先鎖住資料列、讀出舊值，才能記下正確的差異。鎖的順序沿用物件、使用者、角色（[ADR 0031](0031-role-access-and-gateway-members.md)）。刪除組織時先鎖組織，再依 id 的順序鎖它的團隊。
- 沒有實際改變任何欄位時不記錄。`created`、`modified`、`created_by`、`modified_by`、`last_login`、`last_used`，以及以相同密碼重新雜湊，都不算改變。
- 為了避免遺漏，由測試列出所有會寫入資料的 API 端點，逐一確認產生了紀錄；不需要記錄的端點要明確列為例外。
- 不提供關閉的設定。AWX 的 `ACTIVITY_STREAM_ENABLED` 不支援。

### 資料表

只有一個 `activity_stream` 資料表，內容與 API 的格式無關：

| 內容 | 說明 |
| --- | --- |
| 時間、操作 | 操作是上游的五種 |
| 操作者 | 使用者的 id，以及當時的帳號與姓名；系統（例如 CLI）是 NULL |
| 節點 | 處理請求的 `--node-name`，對應 AWX 的 `action_node` |
| 物件、關聯物件 | 各有類型、id 與當時的名稱 |
| 關聯 | 指派角色時是角色的 id 與名稱 |
| 組織 | 物件當時所屬的組織，可以有多個，用於可見範圍 |
| 所屬的使用者 | 紀錄是關於哪個使用者：使用者本身、被指派角色的使用者、token 的擁有者、登入或登出的使用者；其他是 NULL。用於可見範圍 |
| `changes` | JSONB，`{欄位: 值}` 或 `{欄位: [舊, 新]}`，值保留原本的型別 |

- **操作者與物件都不設外鍵**。設外鍵並在刪除時改為 NULL 的話，刪除一個使用者要更新他所有的紀錄，也會與其他交易互相等待（#48 的同類問題）。id 由資料庫產生，不會重複使用，所以不會連到別的物件。
- 紀錄寫入後不修改，API 也不提供修改與刪除。能直接寫入資料庫的人仍可以竄改，這裡不處理。

### 記錄的內容

| 變更 | 操作 | 物件 | 關聯物件 |
| --- | --- | --- | --- |
| 使用者、組織、團隊、token、角色的建立、修改、刪除 | `create`、`update`、`delete` | 該物件 | 無 |
| 指派、撤銷角色 | `associate`、`disassociate` | 使用者或團隊 | 角色所在的物件；全域角色時是角色本身 |
| 登入、登出 | `create`、`delete` | `session`，沒有 id | 無 |

- **指派角色**不論經由成員子端點、RBAC API 或 `is_system_auditor`，紀錄都相同。重複指派與撤銷不存在的指派沒有改變任何資料，不記錄。
- **cascade 刪除**：刪除組織時，它的團隊各有一筆 `delete`。隨著使用者、組織、團隊或角色一起刪除的指派、token 與 session 不個別記錄，由該物件的 `delete` 推得。
- **重設密碼時撤銷的 token** 各有一筆 `delete`；一起刪除的 session 不記錄。
- **登入**在 `changes` 的 `remote_addr` 記錄來源位址，與 log 相同；經過反向代理時是代理的位址。它不是敏感欄位，不遮蔽，看得到的人只有使用者自己、superuser 與 Platform Auditor（見「可見範圍」）。登入失敗只寫 log，否則沒有帳號的人也能不斷增加資料。Basic 與 token 的每次驗證、session 過期與到期清理都不記錄。
- **敏感欄位**（密碼、token 的值，以及之後加密的欄位）不寫入資料表，連雜湊也不寫。密碼等可以修改的欄位只記下「有修改」，controller API 輸出 `hidden`，gateway API 輸出 `$encrypted$`，各同上游；token 的值不能修改，不列在 `changes` 中。哪些欄位是敏感欄位與資源的欄位定義在一起，沒有宣告要記錄的欄位一律不記錄。

### 可見範圍

superuser 與 Platform Auditor 看得到全部。其他人看得到符合任一條件的紀錄：

- **自己的紀錄**：紀錄「所屬的使用者」是自己，包含自己的資料、token、登入與登出，以及指派給自己或撤銷的角色。不以操作者判斷：superuser 撤銷別人的 token 時，擁有者也要看得到。
- **組織**：對紀錄中的任一個組織有 `change_organization`。
- **其他有組織的物件**：對物件有 `view_<type>`，例如團隊。指派角色的紀錄看的是角色所在的物件；除了被指派的使用者自己（上一項），看得到被指派的使用者或團隊並不足夠。
- **使用者**：對他所屬的任一個組織有 `change_organization`。只適用於使用者本身的建立、修改與刪除，不包含他的 token、登入與登出。

角色（role definition）的紀錄只有 superuser 與 Platform Auditor 看得到。

與 AWX 不同的地方：

- **刪除的物件**：組織的管理者仍看得到自己組織中已刪除團隊的紀錄。AWX 只有 superuser 與 auditor 看得到。組織本身刪除後，只剩 superuser 與 Platform Auditor 看得到。
- **其他組織的指派**：使用者同時屬於組織 A 與 B 時，A 的管理者看不到他在 B 的角色指派。AWX 看得到。
- **移動的團隊**：移動的紀錄同時屬於兩個組織。新組織的管理者看得到團隊目前的名稱與移動後的紀錄；移動前的紀錄因為他對團隊有 `view_team`，也看得到。

### 端點

全部只有 GET。

| 路徑 | API | 說明 |
| --- | --- | --- |
| `activity_stream/`、`activity_stream/<id>/` | controller | 同 AWX 的欄位與 `changes` 格式，預設依 id 由舊到新 |
| `users/<id>/activity_stream/`，`organizations/`、`teams/` 相同 | controller | 與該物件有關的紀錄；同樣套用可見範圍 |
| `activitystream/`、`activitystream/<id>/` | gateway | 同 DAB 的欄位與 `changes` 格式，預設由新到舊 |

- 使用者、組織、團隊的 `related` 加上 `activity_stream`。gateway API 連到帶 `content_type`、`object_id` 的列表，同 DAB。
- gateway 的 `content_type` 是 slug（`shared.team`），不是 DAB 的數字 id，與 [ADR 0030](0030-rbac-api.md) 一致。
- **物件刪除後**：`summary_fields` 一律使用紀錄當時的名稱，不論物件是否還在；`related` 只列出還存在的物件。AWX 使用目前的名稱，刪除後就沒有摘要。操作者刪除後，`summary_fields.actor` 的 id 是 null，同 AWX。
- **篩選**：時間、操作、物件的類型與 id、操作者。操作者只能用 id 與帳號篩選，避免猜出看不到的 email（#73 的問題）。`search` 搜尋 `changes` 的文字，同 AWX。DAB 以 `changes__added_fields__<欄位>` 篩選 JSON 內容的做法先不支援，回 400。

### 保留與清理

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | 由設定決定保留天數，worker 分批刪除 | 不需要另外維護 | 預設值會刪除資料 |
| B | 永久保留，由管理者自行清理 | 不會意外刪除 | 資料表持續成長 |
| C | 依月份分割資料表，刪除整個分割 | 刪除大量資料很快 | 要在執行期建立分割；以 500 台主機的規模不需要 |

採用 A。

- 設定為 `ACTIVITY_STREAM_RETENTION_DAYS`，預設 365 天，0 表示永久保留。
- 資料庫中的值不合格時不刪除任何資料，並記錄錯誤，不改用預設值。
- worker 定期分批刪除，以 advisory lock 確保同一時間只有一個副本執行；負責者選舉（#53）完成後改由負責者執行。

## 後果

- 每個寫入多一次 INSERT，刪除也多了讀取與鎖住資料列。現在沒有使用交易的寫入（建立與刪除組織、團隊，建立 session 等）都要改成在交易中執行。
- 稽核資料表無法寫入時，所有變更與登入都會失敗。這是刻意的：寧可拒絕變更，也不留下沒有紀錄的變更。
- 預設會刪除一年前的紀錄。法規要求保留更久時，要在上線前修改設定或另外匯出。
- 使用者刪除後，他的帳號與姓名仍留在紀錄中，直到超過保留天數；設為永久保留時就沒有期限。目前不提供從紀錄中移除個人資料的功能，有法規要求時要設定保留天數，或另外決定做法。
- 紀錄的 id 依寫入順序產生，不是依交易完成的順序。以「id 大於上次的值」匯出時可能漏掉較晚完成的交易，之後提供匯出功能時要處理。
- 新增資源時，要宣告記錄的欄位與敏感欄位、決定所屬的組織，並加入上述的端點測試。
- 大量變更的來源（例如 inventory 同步）是否逐筆記錄，在加入該功能時決定。job 的執行結果不屬於稽核紀錄，只記錄啟動與取消。
- 修改設定的紀錄由 #64 加入，屬於只有 superuser 與 Platform Auditor 看得到的紀錄。
