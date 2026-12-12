# 0030. RBAC API：兩套 API 共用 django-ansible-base 的表示，修改角色的規則較嚴格

- 狀態：已採用
- 日期：2026-12-12

## 脈絡

[ADR 0009](0009-rbac-model.md) 決定 RBAC 新模型的端點在 gateway API 與 controller API 都提供，[ADR 0025](0025-rbac-evaluation-in-sql.md) 定義資料模型與限制，[ADR 0029](0029-role-assignment-permission.md) 決定誰可以指派角色。本 ADR 決定 API 的表示與行為（#23）。依據是公開的原始碼：

- **django-ansible-base（DAB，Apache-2.0）** 的 `ansible_base/rbac/api/`。AWX 直接掛上 DAB 的 view，所以 controller API 的這些端點與 AWX 其他資源不同，沒有 `type`，格式與 gateway 相同。
- **`ansible.platform`、`awx.awx` collection（GPL-3.0，只參考行為）** 的 `role_definition`、`role_user_assignment`、`role_team_assignment` 模組：
  - 以名稱或 id 找出 role definition，以 `role_definition`、`user`（或 `team`）、`object_id` 找出既有的指派。
  - 以 POST 建立，以 PATCH 修改 role definition，以 DELETE 刪除。

## 考慮過的選項

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | 兩套 API 共用一個套件，只有分頁、錯誤格式、OPTIONS 與少數摘要不同 | 與上游的結構相同，行為一定一致 | 共用的套件要處理少數差異 |
| B | 如同使用者、組織、團隊，各 API 分別實作表示 | 各自獨立 | 重複的程式，表示其實相同 |

## 決策

採用 A，放在 `internal/api/rbacapi`。

### 範圍

- `role_definitions/`：列表、建立、詳細頁、修改、刪除；`role_definitions/<id>/user_assignments/`、`team_assignments/`（唯讀）。
- `role_user_assignments/`、`role_team_assignments/`：列表、建立、詳細頁、刪除。指派建立後不能修改，PUT、PATCH 回 405。
- `role_user_access/`、`role_team_access/` 與 gateway 的成員子端點在 #72 實作。
- DAB 的 `role_metadata/`（列出資源類型可以使用的 permission）目前不提供。

### 表示

- 欄位與順序依 DAB：
  - role definition：`id`、`url`、`related`、`summary_fields`、`permissions`、`content_type`、`modified`、`created`、`name`、`description`、`managed`、`modified_by`、`created_by`。
  - 指派：`id`、`url`、`related`、`summary_fields`、`created`、`created_by`、`content_type`、`object_id`、`object_ansible_id`、`role_definition`，以及 `user`、`user_ansible_id`（或 `team`、`team_ansible_id`）。
- 資源類型與 permission 以 DAB 的 slug 表示，例如 `shared.organization`、`shared.view_team`。組織與團隊的前綴是 `shared`，之後 controller 的資源是 `awx`。`permissions` 依資源類型、名稱排序。
- `object_id` 輸出字串（DAB 的 `TextField`），輸入接受整數與字串。
- 沒有 DAB 的 resource registry，`*_ansible_id` 一律輸出 null；輸入時回 400，訊息沿用 DAB 沒有安裝 resource registry 時 `object_ansible_id` 的錯誤。
- `summary_fields` 的 `content_object` 與團隊，在 controller API 是 `id`、`name`、`description`，在 gateway API 是 `id`、`name`，同兩邊各自的物件。
- 篩選：
  - 可以使用 `content_type__model`、`content_type__api_slug`、`content_type__service`。
  - `content_type` 本身以 slug 比對；DAB 是資料庫的 id，但 API 沒有提供這個 id。
  - 不支援以 `permissions` 篩選，也不支援 DAB 的 `role_definitions/?assignable_scope=`，兩者都回 400。
  - 指派的列表（含子端點）有 `user_ansible_id`、`team_ansible_id`、`object_ansible_id` 或 `assignment` 時回 400。DAB 以 resource registry 篩選；Playcue 如果忽略它們，會回傳沒有篩選的結果，而 `ansible.platform` 以第一筆當作找到的指派，`state: absent` 就會刪除別人的指派。回空列表則會讓 `absent` 不做任何事卻回報成功。

### 權限

- **role definition**：登入的使用者都能讀取，只有 superuser 能建立、修改、刪除（DAB 的 `RoleDefinitionPermissions`）。
- **看得到的指派**：看得到指派所在的物件，就看得到指派；有全域指派的使用者另外看得到所有的全域指派（DAB 的 `visible_items`）。看不到時 404。
- **建立與刪除指派**：依 ADR 0029，與成員子端點使用同一個流程。
  - 看不到的使用者、團隊與物件視為不存在，回 400。
  - 全域角色只有 superuser 能指派與撤銷。`ansible.platform` 以這個方式設定 Platform Auditor。
- **撤銷團隊的指派**：除了 ADR 0029 的條件，對團隊有 `change_team` 的人也可以撤銷，同 DAB 的 `check_can_remove_assignment`。
  - 組織 A 的管理者可以把 A 的角色指派給組織 B 的團隊。B 的管理者不涵蓋這個角色的權限時，就不能再修改團隊的成員（ADR 0027），所以要能自己撤銷。
  - 撤銷只會減少團隊的權限。仍然要看得到指派，否則是 404；Organization Admin 與 Team Admin 有 `member_team`，繼承團隊的角色，所以看得到。
  - 指派給使用者的角色不適用：DAB 讓能修改使用者的人撤銷他的指派，ADR 0029 已決定不採用。

### 請求的處理

- 先驗證欄位（400），再檢查權限（403），順序同 DAB。role definition 的寫入則先檢查 superuser。
- 已經有相同的指派時回 201 與既有的指派，同 DAB。
- 內建角色的修改與刪除回 400 `["Role is managed by the system"]`；指派給團隊不允許的角色時也是只有訊息的陣列（DRF 以字串建立的 `ValidationError`）。
- **role definition 的 `content_type` 不能修改**：DAB 的 PUT 忽略這個欄位，PATCH 則可以修改。ADR 0025 決定建立後不能修改，所以 PUT、PATCH 送出不同的值時都回 400，不默默忽略；送出相同的值或不送都可以。
- **PATCH 與 PUT 以鎖住後讀到的內容套用請求中的欄位**，同時修改不同欄位時不會蓋掉對方的結果。

### 鎖的順序

一律先鎖使用者，再鎖 role definition：

- 指派給使用者時先鎖住對象與 actor（ADR 0029），插入指派時外鍵才取得角色的 KEY SHARE。
- 修改角色時要寫入 `modified_by`，外鍵會取得使用者的 KEY SHARE。如果先鎖住角色，同時把這個角色指派給修改者就會 deadlock。所以寫入 role definition 之前先以 `FOR SHARE` 鎖住 actor，並以最新的內容確認他仍是 superuser。
- 指派給團隊時同樣先以 `FOR SHARE` 鎖住 actor 再檢查權限。
- 刪除使用者時，鎖住使用者之後、刪除之前，先依 id 的順序以 `FOR KEY SHARE` 鎖住他有的與他指派過的角色。刪除角色與刪除使用者都會修改指派（cascade 與 `created_by` 的 SET NULL），但順序不同，沒有先鎖住角色時會 deadlock。

## 後果

- 兩套 API 的 RBAC 端點行為一致，修正只需要改一處。
- 建立或撤銷指派的規則比 DAB 嚴格之處見 ADR 0029。
- 組織 A 的管理者把 A 的角色直接指派給組織 B 的使用者時，B 的管理者可能因為不涵蓋這個角色而不能再修改他，也不能撤銷這個指派，要由 A 的管理者或 superuser 撤銷。A 的管理者沒有因此取得權限。ADR 0029 只防止含有 `member_organization` 的角色造成這種結果；跨組織授予權限是常見的用法，不限制其他角色。
- 以 playbook 修改 role definition 的 `content_type` 會失敗，要刪除後重新建立；DAB 的 PATCH 允許。
- 新增 RBAC 資源時，除了 ADR 0025 列出的步驟，還要在 registry 設定 slug 的前綴，並在 `rbacapi` 加上物件的 URL 名稱。
- 以兩個 collection 的模組做整合測試（#26），有差異時再調整。
