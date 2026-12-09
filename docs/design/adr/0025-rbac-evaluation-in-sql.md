# 0025. RBAC：沿用 django-ansible-base 的角色模型，權限在查詢時以 SQL 計算

- 狀態：已採用
- 日期：2026-12-08

## 脈絡

[ADR 0009](0009-rbac-model.md) 決定內部只有一套 RBAC 模型，採用 [django-ansible-base](https://github.com/ansible/django-ansible-base)（以下簡稱 DAB）的設計。本 ADR 決定資料怎麼存、權限怎麼計算，以及目前支援的範圍。

- **DAB 的模型**（`ansible_base/rbac/models/`）：
  - permission：每種資源各有 `view`、`change`、`delete`、`add`，以及特殊動作（例如 `member_organization`、`member_team`）。`add_<model>` 屬於父資源，例如 `add_team` 由組織上的角色授予。
  - role definition：一組 permission，加上它適用的資源類型（content type）。content type 為空的是全域角色（system role）。`managed` 的角色由系統建立，不能修改。
  - 指派：使用者或團隊在某個物件上（或全域）擁有某個 role definition。
  - 父資源上的角色涵蓋子資源：組織上的角色若包含 `view_team`，就能看到組織下所有的團隊。
  - 團隊成員關係也是角色：在團隊上擁有含 `member_team` 的角色，就是團隊成員，並繼承團隊被指派的所有角色。組織管理員的角色包含 `member_team`，因此是組織下所有團隊的成員。
  - 權限計算：DAB 把每個指派展開成「這個角色授予哪個物件的哪個 permission」，存在 `RoleEvaluation` 表，任何指派、物件、團隊成員的變動都要重算（`caching.py`、`triggers.py`）。
- **AWX 的設定**（`awx/settings/defaults.py`）：關掉了 DAB 的部分功能，以符合舊模型的行為：
  - 團隊不能擁有團隊上的角色（`ANSIBLE_BASE_ALLOW_TEAM_PARENTS = False`），也不能擁有能管理其他團隊的組織角色（`ANSIBLE_BASE_ALLOW_TEAM_ORG_ADMIN = False`）。
  - 團隊不能是組織成員（DAB 預設 `ANSIBLE_BASE_ALLOW_TEAM_ORG_MEMBER = False`）。
  - 不能自訂團隊的角色（`ANSIBLE_BASE_ALLOW_CUSTOM_TEAM_ROLES = False`）與全域角色（`ANSIBLE_BASE_ALLOW_SINGLETON_ROLES_API = False`）。
  - 全域角色只能指派給使用者，不能指派給團隊（`ANSIBLE_BASE_ALLOW_SINGLETON_TEAM_ROLES = False`）。
  - 內建角色：`Platform Auditor`（全域，所有 `view_*`）、`Organization Admin`、`Organization Member`、`Team Admin`、`Team Member`，以及之後各種資源的 `<資源> Admin`、`Organization <資源> Admin` 等。
- **DAB 的政策**（`ansible_base/rbac/policies.py`）：
  - 使用者不是 RBAC 的物件。看得到哪些使用者由 `visible_users` 決定：同組織的成員、superuser 與自己；`ORG_ADMINS_CAN_SEE_ALL_USERS` 為 true 時組織管理員看得到所有使用者。
  - 能不能修改使用者由 `can_change_user` 決定：superuser 可以；不能修改 superuser；`MANAGE_ORGANIZATION_AUTH` 為 false 時只有 superuser；可以修改自己；否則要對目標使用者所屬的每個組織都有 `change_organization`。
- **規模**（`docs/design/scope.md`）：最多 500 台受管主機。主機不是 RBAC 的物件，權限來自所屬的 inventory。RBAC 的物件是組織、團隊，以及之後的 inventory、project、credential、job template 等，數量在數百到數千。
- **階層**：AWX 中 RBAC 物件的父資源都是組織，只有一層。

## 考慮過的選項

### 權限的計算

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | 與 DAB 相同，預先展開成 evaluation 表 | 查詢只是一次索引查找 | 任何指派、物件、團隊成員的變動都要重算；新增物件時也要為所有相關的角色補上資料列；DAB 為此有上千行的快取維護程式；重算的錯誤會造成權限不一致 |
| B | 查詢時以 SQL 計算：使用者自己的指派，加上所屬團隊的指派，比對物件本身、父組織或全域 | 沒有衍生資料，不會不一致；指派與物件的變動不需要額外處理 | 每次查詢都要計算；階層變深時 SQL 會變複雜 |

### 物件的參照

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | 指派以 `content_type`（文字）加 `object_id` 參照物件，物件刪除時由 trigger 刪除指派 | 新增資源類型不必改指派的資料表 | 沒有外鍵，要靠 trigger 維持一致 |
| B | 每種資源各一個可為 NULL 的外鍵欄位 | 有外鍵 | 每加一種資源就要改資料表與所有查詢 |

## 決策

### 權限的計算：採用 B

- **有效的指派**：使用者 u 的有效指派 = u 自己的指派 ∪ u 所屬團隊的指派。
  - u 所屬的團隊：u 有一個含 `member_team` 的指派，指派在該團隊上，或在該團隊的組織上（例如 Organization Admin）。
  - 依 AWX 的設定，團隊不能擁有團隊角色、不能擁有含 `member_team` 或 `member_organization` 的組織角色，所以成員關係只有一層，不需要遞迴。
- **判斷**：u 對物件 o 有 permission p，當 u 是 superuser，或有一個有效指派的角色包含 p，且指派是全域、在 o 上，或在 o 的父組織上。`add_<model>` 的對象是父物件，例如 `add_team` 檢查組織。
- **列表的可見範圍**：以 `query.Cond` 提供，加在列表查詢的 WHERE（ADR 0022 的 `Resource.Visible`）。條件寫成不相關子查詢 `{t}.id IN (看得到的物件 id)`，PostgreSQL 先算出 id 的集合，再以主鍵比對（semi-join），不會每一列重算。superuser 與擁有全域 permission 時不加條件。
- **效能的預估**：一個使用者的有效指派通常在數十筆以內，子查詢的結果很小。500 台主機規模下 RBAC 物件在數千以內，不需要預先展開。指派表的唯一索引以 `user_id`／`team_id` 開頭，另有 `(content_type, object_id)` 的索引。實測 2,000 個組織與 2,000 個團隊時，一般使用者的團隊列表（含可見範圍）執行時間約 0.5 毫秒。
- **階層變深時**：目前所有 RBAC 物件的父資源都是組織。之後若出現多層的父子關係，或量測到列表變慢，再新增 ADR 考慮預先展開或快取。

### 資料模型

- `role_definitions`：`name`（唯一）、`description`、`managed`、`content_type`（`organization`、`team`，之後加入其他資源；NULL 為全域角色）。
- `role_definition_permissions`：role definition 與 permission codename（例如 `view_team`）。permission 的清單與每種資源的父資源定義在程式中（`internal/core/rbac`），不是資料表。API 的 content type 與 permission 的表示（例如 DAB 的 `shared.team`、`shared.view_team`）由 API 層轉換。
- `role_user_assignments`、`role_team_assignments`：role definition、使用者或團隊、`content_type`、`object_id`（全域時皆為 NULL）。指派建立後不修改，只有 `created`、`created_by`。
  - 同一個對象、角色、物件只能有一筆：`(對象, role_definition_id, content_type, object_id)` 的唯一索引處理物件上的指派（NULL 彼此不相等，全域指派不會衝突），全域指派另以 `content_type IS NULL` 的部分唯一索引處理。前者不是部分索引，權限計算中只以 `user_id`／`team_id` 查詢時也用得到。PostgreSQL 15 的 `NULLS NOT DISTINCT` 可以合併成一個索引，但目前不要求 15 以上。
  - 物件的參照採用選項 A。每個 RBAC 物件的資料表都有 `AFTER DELETE` trigger 刪除該物件的指派；使用者、團隊、role definition 刪除時以外鍵 cascade 刪除指派。
  - 建立指派時以 `FOR KEY SHARE` 鎖住物件，避免物件在同時被刪除而留下指派。
- 不實作 DAB 的 `ObjectRole`：它是指派的中介表，API 不直接使用。

### 內建角色

由 migration 建立，`managed` 為 true，不能修改或刪除。名稱與內容沿用 AWX 與 DAB：

| 名稱 | 適用 | permission |
| --- | --- | --- |
| Platform Auditor | 全域 | 所有 `view_*` |
| Organization Admin | 組織 | 組織的所有 permission（`add_organization` 除外），以及組織下資源的所有 permission（含 `add_team`、`member_team`） |
| Organization Member | 組織 | `view_organization`、`member_organization`、`view_team`（同 DAB；AWX 沒有 `view_team`） |
| Team Admin | 團隊 | 團隊的所有 permission（`add_team` 除外） |
| Team Member | 團隊 | `view_team`、`member_team` |

之後加入新的資源類型時，以 migration 把新的 permission 加入 Organization Admin 與 Platform Auditor，並新增對應的內建角色。程式中的定義與資料庫由測試核對。

### 規則

依 AWX 的設定：

- **自訂角色**：只能適用於組織（之後加上其他資源），不能是全域，也不能適用於團隊。permission 必須屬於該資源或其子資源（自己的 `add_*` 除外）；包含某種資源的其他 permission 時必須包含它的 `view_*`；包含 `delete_*` 時必須包含 `change_*`。適用的資源類型建立後不能修改。
- **指派**：
  - 角色的 content type 必須與物件的類型相同；全域角色沒有物件。
  - 團隊不能擁有全域角色、團隊上的角色，以及含 `member_organization` 或 `member_team` 的組織角色（同 DAB 的 `validate_team_assignment_enabled`，只看這兩個 permission）。
  - 修改已經指派給團隊的自訂角色時，新的 permission 也要符合上一點，否則修改角色就能繞過指派時的檢查。DAB 沒有這項檢查。修改角色與指派給團隊以角色的 row lock 互斥。
  - 重複指派時回傳既有的指派。
- **superuser**：`users.is_superuser` 擁有所有 permission。
- **使用者的可見範圍與修改權**：沿用 DAB 的 `visible_users`、`visible_teams` 與 `can_change_user`，設定 `ORG_ADMINS_CAN_SEE_ALL_USERS`、`MANAGE_ORGANIZATION_AUTH` 沿用 AWX 的名稱與預設值（皆為 true），是執行期設定。
  - DAB 判斷「看得到所有使用者」時只看 superuser；AWX 的 system auditor 也看得到所有使用者。這裡擁有全域角色（目前只有 Platform Auditor）的使用者也看得到所有使用者與團隊。
- **指派者的權限**（誰可以把角色指派給誰）由 RBAC API（#23）依 DAB 的規則實作，core 提供判斷用的查詢。

### 尚未實作

- 建立物件時給建立者的權限（DAB 的 `give_creator_permissions`）：目前能建立組織的只有 superuser，建立團隊的人已經透過組織擁有團隊的權限，還不需要。
- AWX 的 `Organization Audit` 等角色與 `audit_organization` permission：與之後的資源一起加入。
- 舊角色 API 的轉換層（ADR 0009）。

## 後果

- 權限永遠由指派即時算出，指派、團隊成員、物件的變動立即生效，不需要重算或背景工作。
- 每個需要權限的請求多一次查詢；列表的可見範圍是同一個 SQL 的一部分。
- 新增 RBAC 資源時要：在 `internal/core/rbac` 註冊類型與 permission、在資料表加上刪除指派的 trigger、以 migration 更新內建角色。
- 與 DAB 不同之處：不允許的指派一律拒絕，不提供 DAB 的開關；沒有 `ObjectRole` 與 evaluation 表；Platform Auditor 看得到所有使用者。
- 之後若出現多層的父子關係，或列表查詢的效能不足，再重新檢討計算方式。
