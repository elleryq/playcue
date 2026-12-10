# 0026. gateway API 的身分端點：沿用 django-ansible-base 的表示與權限檢查

- 狀態：已採用
- 日期：2026-12-10

## 脈絡

[ADR 0003](0003-api-compatibility-scope.md) 決定提供 gateway API（`/api/gateway/v1/`）的身分端點：`users`、`organizations`、`teams`、`me`、`session`、`logout`。平台閘道沒有開源版本，只能依公開的資料設計：

- **django-ansible-base（DAB，Apache-2.0）**：
  - 平台閘道的使用者、組織、團隊建立在 DAB 的模型與 serializer 上。`CommonModelSerializer` 定義了共同的欄位：`id`、`url`、`related`、`summary_fields`、`created`、`created_by`、`modified`、`modified_by`。
  - API 的權限類別是 `AnsibleBaseObjectPermissions`、`AnsibleBaseUserPermissions`，關聯物件的檢查是 `RelatedAccessMixin`，政策是 `can_change_user`。
  - OPTIONS 使用 DRF 的 `SimpleMetadata`（DAB 的 `CleanTextMetadata`）。
- **`ansible.platform` collection（GPL-3.0）**：
  - 使用者模組讀寫 `username`、`email`、`first_name`、`last_name`、`password`、`is_superuser`。
  - `is_platform_auditor` 是唯讀的計算欄位，實際以 Platform Auditor 的角色指派設定。
  - 組織成員關係也以角色指派設定。
  - 組織與團隊模組讀寫 `name`、`description`，團隊另有 `organization`（id）。
  - 查詢以 `?or__id=N&or__name=N` 與 named URL 進行。
- **AAP 的 Web UI（[ansible/ansible-ui](https://github.com/ansible/ansible-ui)，Apache-2.0）**：
  - 平台的介面定義與測試資料列出使用者、組織、團隊的欄位與 `related` 的 key。
  - UI 使用的端點：
    - `me/`：分頁的列表，只有目前的使用者。
    - `session/`：
      - GET 回 `{"expires_in_seconds": N}`，UI 每 10 秒輪詢。
      - POST 延長 session。
    - `login/`：先 GET（要 2xx），再以表單 POST `username`、`password`，2xx 或轉址都算成功。
    - `logout/`：POST。

公開的資料沒有完整的欄位清單與 OpenAPI 規格；平台閘道的規格只能從各 AAP 環境的 `/api/gateway/v1/docs/schema/` 取得。

## 考慮過的選項

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | 以實際 AAP 環境的回應為準 | 欄位最準確 | 需要可以存取的環境；結果難以公開驗證 |
| B | 以 DAB 的 serializer 與權限類別為基礎，欄位以 collection 與 UI 實際使用的為準，無法確認的部分記錄下來 | 依據都是公開的原始碼；權限語意與平台閘道相同（同一套函式庫） | 少數欄位（例如 `summary_fields` 的內容）可能與實際不同 |

## 決策

採用 B。

### 範圍

- `/api/gateway/v1/` 根路徑（匿名）。
- `users/`、`organizations/`、`teams/`：列表、建立、詳細頁、修改（PUT、PATCH）、刪除。
- `organizations/<id>/teams/`：只能 GET。團隊屬於組織，不是角色指派。
- `me/`、`session/`、`login/`、`logout/`。
- 成員子端點（`organizations/<id>/users/`、`admins/`，`teams/<id>/users/`、`admins/`）實際上是角色指派，與 RBAC API（#23）一起實作。稽核在 #25 接上。

### 表示

欄位順序依 DAB 的 `CommonModelSerializer`：`id`、`url`、`related`、`summary_fields`、`created`、`created_by`、`modified`、`modified_by`，之後是各資源的欄位。

| 資源 | 資源的欄位 |
| --- | --- |
| user | `username`、`email`、`first_name`、`last_name`、`last_login`、`password`（只寫）、`is_superuser`、`is_platform_auditor`（唯讀）、`managed`（唯讀，一律 false） |
| organization | `name`、`description`、`managed`（唯讀，一律 false） |
| team | `name`、`organization`、`description` |

- `created_by`、`modified_by` 是使用者 id；`summary_fields` 中有相同 key 的使用者摘要（`id`、`username`、`first_name`、`last_name`，DAB 的 `user_summary_fields`），為 null 時省略。團隊另有 `organization`（`id`、`name`）。
- `related` 只列出已經提供的端點，key 依字母排序（DAB 的 `related_fields`）：`created_by`、`modified_by`；組織另有 `teams`；團隊另有 `organization`。成員子端點、`activity_stream` 等到對應的功能實作時再加入。
- 沒有實作 DAB 的 resource registry，`summary_fields` 不輸出 `resource`（`ansible_id`）。
- `is_platform_auditor`：使用者有 Platform Auditor 的全域指派。輸入時忽略（唯讀），與 collection 的用法相同。

### 權限

依 DAB 的權限類別，以 [ADR 0025](0025-rbac-evaluation-in-sql.md) 的 `rbac` 計算：

- **可見範圍**：
  - 組織：`view_organization`。
  - 團隊：`VisibleTeams`。
  - 使用者：`VisibleUsers`。
  - 看不到的物件在所有路徑都是 404。
- **物件的操作**：
  - 修改需要 `change_*`，刪除需要 `delete_*`。沒有權限但看得到時回 403，看不到時回 404（`AnsibleBaseObjectPermissions.has_object_permission`）。
  - 使用者的修改與刪除以 `CanChangeUser` 判斷；刪除自己時回 403 `You can't delete yourself`。
- **修改使用者的範圍比 DAB 嚴格**：
  - DAB 的 `can_change_user` 只要求組織管理者管理 target 所屬的每個組織，不看 target 的其他權限。組織管理者可以重設這種使用者的密碼並以他登入，取得 target 在組織以外的權限（例如 Platform Auditor 能看到所有物件，或其他組織的 Team Admin）。
  - Playcue 的 `CanChangeUser` 另外要求 actor 的管理範圍涵蓋 target 所有的權限：
    - target 有全域指派時，只有 superuser 能修改，比照 superuser。
    - target 的每個有效指派（自己的與所屬團隊的）都要在 actor 有 `change_<type>` 的物件上。例如 target 是其他組織的團隊成員時，組織管理者不能修改。
  - 這個限制套用在修改（含密碼）、刪除，以及 `email`、`username` 的檢查。修改自己不受影響。
- **建立**：
  - 組織：全域的 `add_organization`。
  - 使用者：`CanAddUser`。
  - 團隊：在請求的組織上有 `add_team`；修改團隊的組織時，新的組織也要有 `add_team`。沒有權限時回 403 `{"organization": ["You do not have permission to use this object."]}`（`RelatedAccessMixin`）。
- **使用者欄位的限制**：
  - 非 superuser 把 `is_superuser` 設為 true 時回 403。
  - 修改 `email`、`username` 時，以 `can_self_edit=False` 的 `CanChangeUser` 判斷（DAB 的 `EmailAdminOnlyMixin`、`UsernameAdminOnlyMixin`；`ALLOW_USER_*_SELF_EDIT` 為預設的 false）。所以一般使用者不能改自己的 email 與帳號，但可以改姓名與密碼。
- **修改密碼**：刪除該使用者其他的 session（ADR 0024「尚未實作」的一項）；修改自己的密碼時保留目前的 session（同 Django 的 `update_session_auth_hash`）。
- 建立者的權限（DAB 的 `give_creator_permissions`）沿用 ADR 0025 的說明，目前不需要。

### OPTIONS

依 DRF 的 `SimpleMetadata`，與 controller API（AWX 的 metadata）不同：

- 輸出的 key 依序為 `name`、`description`、`renders`、`parses`、`actions`。
- `actions` 只有 `POST`（列表）或 `PUT`（詳細頁），而且使用者有權限時才列出：
  - `POST` 依 DAB 的 `abstract_create_permission` 判斷：
    - 組織：全域的 `add_organization`。
    - 團隊：在任一個組織上有 `add_team`。
    - 使用者：`CanAddUser`。
  - `PUT` 依物件的修改權限判斷。
- 欄位資訊的 key 是 `type`、`required`、`read_only`、`label`、`help_text`、`max_length`。唯讀欄位也列出（`read_only: true`）。
- `renders` 與 `parses` 只有 `application/json`。Playcue 沒有 browsable API。

### me、session、login、logout

- **`me/`**：
  - 需要驗證。
  - 回分頁的列表，只有目前的使用者（AWX 的 `/api/v2/me/` 與 UI 的用法）。
- **`session/`**：只適用於 session 驗證，其他驗證方式回 404。
  - GET 回 `{"expires_in_seconds": N}`，不延長 session。UI 每 10 秒輪詢，若因此延長，閒置逾時就永遠不會發生；驗證器鏈因此提供「這個請求不延長」的判斷。
  - POST 延長 session、重送 cookie，回應內容與 GET 相同。
- **`login/`、`logout/`**：
  - 與 `/api/login/`、`/api/logout/` 是同一套處理（ADR 0024）。
  - 差異：gateway 的 GET `login/` 回 200 `{}`，因為 UI 登入前會先 GET。
  - 失敗時的 `WWW-Authenticate` 為 `Session`。

### 根路徑

`/api/gateway/v1/` 匿名，回已提供端點的名稱與 URL，key 依字母排序。

## 後果

- 權限的語意與平台閘道相同，collection 與 UI 的預期（403／404 的區分、OPTIONS 的 actions）可以沿用。
- 修改使用者的範圍比 DAB 嚴格，平台閘道上組織管理者做得到的部分操作（例如重設 Platform Auditor 或跨組織使用者的密碼）在 Playcue 會回 403，要由 superuser 處理。
- 新增 gateway 的資源時，表示與權限都沿用這裡的做法；`related` 隨端點增加。
- 無法以公開資料確認、可能與實際不同的部分，以 collection 的整合測試確認，有差異時再調整：
  - `summary_fields` 的完整內容。
  - `me/` 的匿名行為。
  - `session/` 在非 session 驗證時的回應。
  - logout 的回應。
- controller API 的同名資源（`/api/v2/users/` 等）是同一份資料的另一種表示，之後另外實作，共用 `core` 與 `rbac`。
