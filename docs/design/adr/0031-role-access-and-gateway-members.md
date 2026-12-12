# 0031. 誰能存取物件的端點與 gateway 的成員子端點：沿用 django-ansible-base，列出所有有權限的對象

- 狀態：已採用
- 日期：2026-12-12

## 脈絡

[ADR 0026](0026-gateway-identity-endpoints.md) 與 [ADR 0030](0030-rbac-api.md) 把兩組端點留到之後（#72）：

- **`role_user_access/`、`role_team_access/`**：誰能存取一個物件，以及是經由哪些角色。兩套 API 都有，來自 django-ansible-base（DAB，Apache-2.0）的 `ansible_base/rbac/api/views.py`。
- **gateway 的成員子端點**：`organizations/<id>/users/`、`admins/`，`teams/<id>/users/`、`admins/`。平台閘道沒有開源版本，依據是公開的原始碼：
  - DAB 的 `AssociationResourceRouter`：子端點 GET 列出，`associate/`、`disassociate/` 以 POST `{"instances": [id, ...]}` 修改。
  - `ansible.platform` collection（GPL-3.0，只參考行為）的註解與測試提到 `organizations/<id>/users/associate/`、`disassociate/` 與 `organizations/<id>/admins/`。

DAB 的做法有幾個地方需要決定：

- 看得到物件的人，可以看到所有能存取它的使用者與團隊，包括平常看不到的。
- 列表可以用使用者的任何欄位篩選，所以能用來猜出看不到的使用者的 email（與 #73 相同的問題）。
- 與物件同類型的指派都標為 `direct`。組織 B 的管理者經由 B 的團隊取得組織 A 的權限時，他的指派在 B 上，也會標為 `direct`。

## 考慮過的選項

存取列表要列出哪些對象：

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | 全部列出，同 DAB | 「誰能存取」的答案完整 | 會看到平常看不到的使用者的帳號與姓名 |
| B | 只列出請求者看得到的使用者與團隊 | 不透露其他使用者 | 列表不完整，而且看不出來，會讓人以為沒有其他人能存取 |

## 決策

### 存取列表（`role_user_access/`、`role_team_access/`）

採用 A。看得到物件的人本來就看得到物件上的指派，含對象的帳號與姓名（ADR 0030），這裡另外多了經由團隊、父物件與全域指派取得權限的人。

- **路徑**：`role_user_access/<類型或 permission>/<物件 id>/`，例如 `shared.organization`（任何 permission）或 `shared.change_organization`。之後加上 `<使用者 id>/` 是這個使用者的指派。`role_team_access/` 相同，對象是團隊。只有 GET。
- **404**：類型或 permission 不正確、物件不存在或看不到時都是 404，內容相同，不透露物件是否存在。DAB 的訊息會區分。
  - `add_*` 的 permission 也是 404。它的對象是父物件，以這個類型的物件查詢沒有意義。
  - 不支援以 `ansible_id` 指定物件或對象，視為不存在。
  - 看不到而且沒有權限的使用者或團隊也是 404；看得到但沒有權限時是空的列表，同 DAB。
- **列表的欄位**同 DAB：
  - 使用者：`id`、`url`、`related`、`username`、`is_superuser`、`first_name`、`last_name`、`object_role_assignments`。
  - 團隊：`id`、`url`、`related`、`name`、`organization`、`object_role_assignments`。
  - superuser 一律列出；沒有指派時 `object_role_assignments` 是空的。
- **篩選與排序只能用列表中輸出的欄位**，其他欄位回 400。個別對象的指派列表也一樣，而且不能走到關聯的使用者、團隊與角色（例如 `user__email`、`role_definition__name`），只能比對 id。DAB 沒有這些限制。
- **`type`** 依序判斷，同 DAB：`global`（全域指派）、`team`（團隊上的指派）、`direct`（物件上的指派）、`indirect`（其他）。與 DAB 不同的是，`direct` 只用於這個物件本身的指派；同類型的其他物件上的指派是 `indirect`。
- **個別對象的指派**使用 `role_user_assignments/`、`role_team_assignments/` 的表示，使用者另外有 `intermediary_roles`：指派在團隊上時，是這個團隊授予權限的角色。
  - 同 DAB，不套用指派的可見範圍。列表已經列出這些指派的角色，這裡說明它們從哪裡來，因此會看到平常看不到的團隊或組織的名稱，以及指派者（`created_by`）的帳號與姓名，例如其他組織的管理者。
- **計算**：以 SQL 反過來查詢（`rbac.Access`），規則與 `rbac.Has` 相同，由測試比對每個使用者、物件與 permission 的組合。

### gateway 的成員子端點

- **成員**是在父物件上有內建角色的直接指派的使用者，同 controller API（ADR 0028）：

  | 路徑 | 角色 |
  | --- | --- |
  | `organizations/<id>/users/` | Organization Member |
  | `organizations/<id>/admins/` | Organization Admin |
  | `teams/<id>/users/` | Team Member |
  | `teams/<id>/admins/` | Team Admin |

- **`associate/`、`disassociate/`**：POST `{"instances": [id, ...]}`，成功時 204。在一個交易中處理，有一個失敗就全部不變。
  - 順序同 DAB：父物件不存在或看不到 404，沒有權限 403，內容不正確 400。
  - `associate` 時，看不到的使用者與不存在的錯誤相同。
  - `disassociate` 的對象只要是成員即可，不需要看得到，同 DAB。例如只有 Team Admin、不是組織成員的人，可以移除在列表中看不到的隊員。他本來就看得到團隊上的指派（ADR 0030），所以不會多透露資訊。對象不是成員時回 400，同 DAB；controller API 則回 204，同 AWX。
  - 處理期間使用者被刪除時，與一開始就不存在時相同（400）；父物件被刪除時是 404。
  - 一次最多 1000 個，超過時回 400。DAB 沒有這個限制。處理期間會鎖住所有的對象，包括他們的登入紀錄與資料修改，所以不能沒有上限。
  - `instances` 是空的時，DAB 的錯誤是字串，這裡與其他欄位錯誤相同，是訊息的陣列。
- **權限**依 ADR 0029，與 controller API 的成員子端點及角色指派使用同一個流程（`identityapi.SetGrants`），比 DAB 的 `change_<type>` 嚴格。先檢查全部的對象再寫入，所以結果與 `instances` 的順序無關。
- **鎖的順序**是物件、使用者、角色，在 ADR 0030 的順序之前加上物件：指派給使用者與撤銷時（含 controller API 與角色指派的端點），先以 `FOR KEY SHARE` 鎖住物件，再鎖住使用者。否則一次處理多個使用者時，會與以下的請求互相等待（deadlock）：
  - 刪除組織或團隊：trigger 刪除同一批指派，但順序不同。
  - 修改組織或團隊的名稱：先鎖住物件，再因 `modified_by` 的外鍵鎖住使用者。
- 子端點本身只有 GET。DAB 的 `AssociationResourceRouter` 沒有「在父物件下建立」。
- 組織與團隊的 `related` 加上 `users`、`admins`。

## 後果

- 看得到物件的人可以知道所有能存取它的人，包括 superuser、Platform Auditor 與經由其他組織的團隊取得權限的人，也會看到那些團隊的名稱。不希望一般成員看到時，要另外決定並新增 ADR。
- 這兩個端點不能用來猜出看不到的使用者的 email；`role_user_assignments/` 等既有的端點由 #73 處理。
- ansible-ui（Apache-2.0）的存取列表以 `role_assignments__role_definition__name__icontains` 篩選角色名稱，這裡回 400。直接照 DAB 支援時，會比對使用者所有的指派，可以探測他在其他物件上的角色。只比對授予這個物件權限的指派就沒有這個問題，由 #74 處理。
- 新增 RBAC 資源時，兩個存取端點自動支援，不需要另外修改。
- `associate/` 的格式依 DAB 推論，以 collection 的整合測試（#26）確認，有差異時再調整。
