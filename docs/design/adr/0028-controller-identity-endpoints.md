# 0028. controller API 的身分端點：表示與請求的處理依 AWX，權限與 gateway 相同

- 狀態：已採用
- 日期：2026-12-12

## 脈絡

[ADR 0003](0003-api-compatibility-scope.md) 決定身分資源同時出現在 controller API（`/api/v2/`，也接受 `/api/controller/v2/`）與 gateway API，兩者是同一份資料的兩種表示。[ADR 0026](0026-gateway-identity-endpoints.md) 已經以 django-ansible-base（DAB）為基礎完成 gateway 的身分端點，權限以 [ADR 0025](0025-rbac-evaluation-in-sql.md)、[ADR 0027](0027-change-user-permission-coverage.md) 的 `rbac` 計算。

controller API 的依據是 AWX（Apache-2.0）的公開原始碼：

- **表示**：`awx/api/serializers.py` 的 `UserSerializer`、`OrganizationSerializer`、`TeamSerializer`。共同欄位為 `id`、`type`、`url`、`related`、`summary_fields`、`created`、`modified`（`BaseSerializer`）。`related` 與 `summary_fields` 是有順序的物件，不依字母排序。
- **權限**：`awx/main/access.py` 的 `UserAccess`、`OrganizationAccess`、`TeamAccess`，以及 `awx/api/permissions.py` 的 `ModelAccessPermission`、`UserPermission`。
  - 權限在欄位驗證之前，以請求的原始內容檢查（DRF 的 `check_permissions`）。
  - 修改使用者時，`UserDetail.update_filter` 在欄位驗證之前，以原始內容比對只有特定使用者能改的欄位。
  - 部分規則與 DAB 不同。例如 POST `users/` 只有 superuser 能用，組織管理者要透過 `organizations/<id>/users/` 建立使用者；非 superuser 不能把團隊移到其他組織。
- **關聯子端點**：`awx/api/generics.py` 的 `SubListAPIView`、`SubListCreateAttachDetachAPIView`。組織與團隊的成員子端點對應到角色指派，associate 的權限是 `RoleAccess.can_attach`。
- **`awx.awx` collection（GPL-3.0，只參考行為）**：
  - `user` 模組讀寫 `username`、`first_name`、`last_name`、`email`、`is_superuser`、`is_system_auditor`、`password`。指定 `organization` 時以 POST `organizations/<id>/users/` 建立使用者。
  - `organization` 模組讀寫 `name`、`description`、`default_environment`、`custom_virtualenv`、`max_hosts`，只送出有指定的欄位。
  - `team` 模組讀寫 `name`、`description`、`organization`。

同一份資料有兩套 API。如果權限規則不同，使用者就能從比較寬鬆的那一套繞過另一套的限制。例如 DAB 規定只有管理者能改 `email`，AWX 則允許使用者修改自己的 `email`。

## 考慮過的選項

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | 照搬 AWX 的 access 規則，與 gateway 分開實作 | 行為最接近 AWX | 同一份資料有兩套權限，從較寬鬆的 API 可以繞過另一套；兩套規則要分別維護 |
| B | 表示、錯誤訊息與檢查順序依 AWX；能不能做由 gateway 的 `rbac` 判斷；AWX 比 gateway 嚴格的限制另外加上 | 兩套 API 的權限一致，修改使用者的保護（ADR 0027）同時適用 | 少數操作與 AWX 的結果不同（見下） |
| C | controller API 直接使用 gateway 的表示 | 實作最少 | `awx.awx` 與 `awx` CLI 依賴 AWX 的欄位與行為，無法使用 |

## 決策

採用 B。

### 範圍

這一階段提供：

- `/api/v2/` 根路徑（匿名），只列出已提供的端點，順序同 AWX：`ping`、`me`、`organizations`、`users`、`teams`。
- `users/`、`organizations/`、`teams/`：列表、建立、詳細頁、修改（PUT、PATCH）、刪除；named URL 同 AWX（使用者為 `username`，組織為 `name`，團隊為 `name++組織名稱`）。
- `me/`：分頁的列表，只有目前的使用者。
- 唯讀的關聯子端點（只有 GET）：
  - `organizations/<id>/users/`：有這個組織的 Organization Member 直接指派的使用者。
  - `organizations/<id>/admins/`：有這個組織的 Organization Admin 直接指派的使用者。
  - `teams/<id>/users/`：有這個團隊的 Team Member 直接指派的使用者。
  - `users/<id>/organizations/`：使用者有 Organization Member 直接指派的組織。
  - `users/<id>/admin_of_organizations/`：使用者有 Organization Admin 直接指派的組織。
  - `users/<id>/teams/`：使用者有 Team Member 或 Team Admin 直接指派的團隊。
- `organizations/<id>/teams/`：GET 與建立（POST 不帶 id，組織固定為父物件）。

之後再做：

- 成員子端點的 associate／disassociate，以及在組織下建立使用者（#69）：需要「誰可以指派角色」的規則，與 RBAC API（#23）共用。
- `organizations/<id>/teams/` 的 associate／disassociate：AWX 的 associate 會把團隊移到這個組織，disassociate 會刪除團隊，以 `teams/` 端點處理即可，不提供。
- `summary_fields` 的 `object_roles`、`related` 的 `roles`、`object_roles`、`access_list`：v0.6 的轉換層。
- `summary_fields` 的 `user_capabilities`、組織列表的 `related_field_counts`：AWX 的 Web UI 使用，`awx.awx` 與 `awx` CLI 不使用，之後另外處理。
- `activity_stream`：#25。

### 表示

欄位與順序同 AWX：

| 資源 | 欄位 |
| --- | --- |
| user | `id`、`type`、`url`、`related`、`summary_fields`、`created`、`modified`、`username`、`first_name`、`last_name`、`email`、`is_superuser`、`is_system_auditor`、`password`、`last_login` |
| organization | `id`、`type`、`url`、`related`、`summary_fields`、`created`、`modified`、`name`、`description`、`max_hosts`、`custom_virtualenv`、`default_environment`、`opa_query_path` |
| team | `id`、`type`、`url`、`related`、`summary_fields`、`created`、`modified`、`name`、`description`、`organization` |

- `related`：
  - 依 AWX 的順序：`named_url`（只在詳細頁與建立的回應中，同 AWX）、`created_by`、`modified_by`，之後是各資源的連結。
  - 只列出已提供的端點：使用者為 `teams`、`organizations`、`admin_of_organizations`；組織為 `users`、`admins`、`teams`；團隊為 `users`、`organization`。
- `summary_fields`：
  - 團隊依序為 `organization`（`id`、`name`、`description`）、`created_by`、`modified_by`。
  - 使用者摘要的欄位與 AWX 相同：`id`、`username`、`first_name`、`last_name`。
  - 為 null 的項目省略。
- 使用者：
  - `password` 一律輸出 `$encrypted$`。
  - `is_system_auditor` 對應 Platform Auditor 的全域指派，與 gateway 的 `is_platform_auditor` 相同，但在 controller API 可以寫入（見權限）。
  - AWX 的 `created`、`modified` 分別是 `date_joined`、`last_login`；Playcue 輸出使用者實際的建立與修改時間。
  - Playcue 的使用者有 `created_by`、`modified_by`，與其他資源一樣放在 `related` 與 `summary_fields`；AWX 的使用者沒有這兩項。
- 組織：
  - `max_hosts` 存在資料庫（`organizations.max_hosts`）。主機數的限制等 inventory 實作時才生效。
  - `default_environment`：目前沒有 execution environment，一律為 null；寫入非 null 的 id 時回 `Invalid pk "N" - object does not exist.`。有 execution environment 之後改為一般的外鍵。
  - `custom_virtualenv`、`opa_query_path` 唯讀，輸出 null。Playcue 不使用 virtualenv；OPA 的政策檢查不在範圍內，輸入的值忽略（DRF 對唯讀欄位的處理）。

### 欄位的輸入

依 AWX 的欄位類別：

- 字串欄位（`CharNullField`）接受 null，視為空字串。
- `is_superuser`（`BooleanNullField`）接受 null 與空字串，視為 false。
- `is_system_auditor` 在 AWX 是一般的 `BooleanField`，null 與空字串回 400。
- 使用者的 `password`：
  - 建立時必填（`Password required for new User.`），上限 128 字元（`Password max length is 128`）。
  - 空字串與 `$encrypted$` 表示不修改。
  - 與 gateway 相同，不去掉前後的空白。AWX 會去掉，但 Playcue 以輸入的原文設定密碼，登入時才不會因為空白而失敗。
- 帳號、email、姓名的格式與唯一性同 gateway（identity 的規則），訊息與 AWX 相同。
- PUT 時沒有出現的欄位：
  - AWX 的 `BaseSerializer` 把模型的預設值傳給欄位，DRF 在 PUT 時把沒有出現的這類欄位設為預設值。
  - 組織的 `description`、`max_hosts` 與團隊的 `description` 同 AWX，設為預設值。
  - 外鍵欄位（`default_environment`）同 AWX，保留原本的值：DRF 建立關聯欄位時不帶入模型的預設值。
  - 使用者的 `is_superuser`、`is_system_auditor` 保留原本的值。AWX 會設為 false：superuser 以 PUT 修改別的 superuser 的姓名時，沒有帶上 `is_superuser` 就會取消對方的 superuser。Playcue 不這樣做，避免意外降級。

### 權限

能不能做由 gateway 使用的 `rbac` 判斷（ADR 0026、0027）。AWX 比 gateway 嚴格的限制另外加上；AWX 比 gateway 寬鬆的部分不採用：

| 操作 | 判斷 | 與 AWX 的差異 |
| --- | --- | --- |
| 看得到 | 同 gateway：`view_organization`、`VisibleTeams`、`VisibleUsers`；看不到時 404 | 無 |
| 建立組織 | 全域的 `add_organization` | 無（實際上只有 superuser） |
| 修改、刪除組織 | `change_organization`、`delete_organization` | AWX 刪除只看 admin_role |
| 修改 `max_hosts` | 只有 superuser，否則 400 `Cannot change max_hosts.`（非欄位錯誤，欄位本身沒有錯時才檢查） | 無 |
| 建立團隊 | `MANAGE_ORGANIZATION_AUTH` 為 true，且有組織上的 `add_team` | AWX 要求組織的 admin_role |
| 修改、刪除團隊 | `MANAGE_ORGANIZATION_AUTH` 為 true，且有 `change_team`、`delete_team`；非 superuser 不能改組織，回 403 `Unable to change organization on a team.` | gateway 允許有 `add_team` 時移到其他組織，controller 依 AWX 不允許 |
| 建立使用者（`users/`） | 只有 superuser（AWX 的 `UserPermission`）；請求內容為空時，`CanAddUser` 為 true 的使用者繼續進行欄位驗證 | gateway 允許 `CanAddUser` 的組織管理者建立 |
| 修改、刪除使用者 | `CanChangeUser`（ADR 0027）；刪除自己時回 403（superuser 的訊息是 `Cannot delete user.`） | AWX 只要求管理 target 所屬的每個組織；刪除時（`allow_orphans=True`）也允許組織管理者刪除不屬於任何組織、權限不超過自己的使用者，Playcue 只有 superuser 可以 |
| `is_superuser`、`is_system_auditor` | 只有 superuser 能改 | 無 |
| `username`、`email` | 只有管理者能改（`CanAdministerUser`，不含修改自己） | AWX 允許使用者修改自己的 `email`；controller 依 DAB 的限制，避免從 controller API 繞過 gateway |

`MANAGE_ORGANIZATION_AUTH` 為 false 時，只有 superuser 能建立、修改、刪除團隊（AWX 的 `TeamAccess`）。DAB 只在使用者的寫入檢查這個設定，但設定的說明包含團隊，而且兩套 API 的權限要一致，所以 gateway 的 `teams/` 也一併檢查（ADR 0026 沒有提到這個設定對團隊的作用，以這裡為準）。

`is_system_auditor` 的寫入是 Platform Auditor 全域指派的新增或刪除，與使用者的修改在同一個交易中。

### 處理順序

依 AWX 的順序回應：

1. 找出物件：看不到時 404。
2. 權限（DRF 的 `check_permissions`，以請求的原始內容判斷）：
   - 建立組織：沒有權限時 403。
   - 建立使用者：非 superuser 且請求內容不為空時 403。
   - 建立團隊（非 superuser）：
     - 請求內容為空時，看得到任一個組織就繼續進行欄位驗證，否則 403。
     - `MANAGE_ORGANIZATION_AUTH` 為 false 時 403。
     - `organization` 不是整數時 400 `Bad data found in related field organization.`。
     - 組織不存在或看不到時 400 `Organization matching query does not exist.`。AWX 對存在但看不到的組織回 403；Playcue 回 400，不透露組織是否存在。
     - 沒有 `add_team` 時 403。
   - 修改使用者：
     - 非 superuser 把 `is_superuser` 設為 true 時 403。
     - 非 superuser 為別人把 `is_system_auditor` 設為 true 時 403。
     - `CanChangeUser` 為 false 時 403。
   - 修改團隊：非 superuser 改組織時 403 `Unable to change organization on a team.`，否則需要 `change_team` 與 `MANAGE_ORGANIZATION_AUTH`。
3. 使用者的 `update_filter`（只對非 superuser）：
   - 依序比對 `is_superuser`、`is_system_auditor`，以及不是管理者時的 `username`、`email`。
   - 以原始內容與目前的值比對，型別不同也算修改，但數字 0、1 與布林值相等（同 AWX 的 Python 比較）。
   - 有變更時回 403 `Cannot change is_superuser, username.`（依序列出）。
4. 欄位驗證：400。
5. 物件層級的驗證（例如 `max_hosts`）：400。
6. 寫入：使用者的寫入沿用 gateway 的流程（ADR 0026、0027 與 #45 之後的實作）：
   - 在交易中鎖住 target 與 actor，以最新的內容重新檢查。
   - 密碼雜湊在交易外計算。
   - 修改密碼時刪除其他 session。

### OPTIONS

使用 AWX 的 metadata（`resource.ControllerAPI`）：

- `actions` 一定有 `GET`。
- `POST`、`PUT` 與 AWX 的 `determine_actions` 相同，有權限時才列出，權限依上表的第 2 步：
  - 組織：全域的 `add_organization`。
  - 團隊：看得到任一個組織。AWX 在沒有資料時不看 `MANAGE_ORGANIZATION_AUTH`，所以設定為 false 時 `teams/` 仍列出 `POST`。
  - `organizations/<id>/teams/`：與實際建立的權限相同（設定與組織上的 `add_team`）。
  - 使用者：superuser，或 `CanAddUser`。
  - `PUT` 依物件的修改權限判斷。
- 關聯子端點的父物件不存在或看不到時回 404，與其他方法相同。gateway 的子端點也是如此。
- 組織的 `custom_virtualenv`、`default_environment`、`opa_query_path` 沒有存在資料庫，不能篩選，`filterable` 為 false（AWX 為 true）。

### 共用的實作

使用者的寫入流程（鎖、重新檢查、密碼雜湊、session、Platform Auditor 的指派）從 gateway 套件移到 `internal/api/identityapi`，兩套 API 共用。各 API 只負責表示、欄位的取值、錯誤訊息與檢查順序。

## 後果

- 同一份資料在兩套 API 的權限一致，ADR 0027 的保護同時適用。從 controller API 不能做到 gateway 禁止的事。
- 權限與 AWX 的差異都是比 AWX 嚴格：
  - 組織管理者不能以 controller API 修改屬於其他組織的使用者。
  - 使用者不能修改自己的 `email`。
  - 組織管理者在 #69 完成前，不能以 controller API 建立使用者。
  - 依賴這些操作的 playbook 要改由 superuser 執行。
- 組織與團隊的修改（兩套 API）以讀取時的內容套用變更後寫回整列，同時有其他修改時可能蓋掉對方的結果，包括呼叫者沒有權限修改的欄位（例如 `max_hosts`、團隊所屬的組織）。另外處理（#70）。
- `me/` 目前忽略查詢參數，OPTIONS 也沒有欄位資訊；AWX 是一般的列表。另外處理（#71）。
- named URL 的產生方式同 AWX，名稱全是數字、是 `.` 或 `..`，或含有 `%`、`#` 等字元時，產生的 URL 不一定能取回原本的物件，這時要以 id 存取。
- AWX 也禁止刪除最後一個 superuser；gateway（DAB）沒有這個限制，Playcue 目前也沒有。
- 兩套 API 的寫入流程共用，修正與並行控制只需要改一處。
- 以 `awx.awx` 的 `user`、`organization`、`team` 模組做整合測試（#26），有差異時再調整。
