# 0029. 指派角色：指派者要擁有角色的每個 permission，組織成員另外檢查對象使用者

- 狀態：已採用
- 日期：2026-12-12

## 脈絡

[ADR 0025](0025-rbac-evaluation-in-sql.md) 把「誰可以把角色指派給誰」留到 API 實作時決定，當時的方向是依 django-ansible-base（DAB）的規則。現在有兩個地方需要這個規則：

- controller API 的成員子端點（#69）：`organizations/<id>/users/`、`organizations/<id>/admins/`、`teams/<id>/users/` 的 associate 與 disassociate，對應到 Organization Member、Organization Admin、Team Member 的指派與撤銷。
- RBAC API 的 role assignment 端點（#23）。

兩個上游的規則不同：

| | AWX（`awx/main/access.py` 的 `RoleAccess`） | DAB（`ansible_base/rbac/policies.py`） |
| --- | --- | --- |
| 指派 | 物件的 admin_role | 物件的 `change_<type>`（`check_content_obj_permission`） |
| 指派組織的 member、admin | 另外要能管理對象使用者（`UserAccess.can_admin`，`allow_orphans=True`） | 沒有另外的限制 |
| `MANAGE_ORGANIZATION_AUTH` 為 false | 組織與團隊的 member、admin 只有 superuser 能指派與撤銷 | 不看 |
| 撤銷 | 與指派相同 | 能修改對象使用者，或有物件的 `change_<type>`（`check_can_remove_assignment`） |
| 全域角色 | 只有 superuser | 只有 superuser |

只採用 DAB 的規則有兩個問題：

- **取得更大的權限**：role definition 可以自訂。只有組織的 `view`、`change`、`member` 的自訂角色有 `change_organization`，就能把自己指派為 Organization Admin。[ADR 0027](0027-change-user-permission-coverage.md) 已經擋住以重設密碼取得權限，這裡是另一條路徑。
- **影響其他組織對使用者的管理**：能修改使用者的條件是涵蓋他所有的權限（ADR 0027）。組織 A 的管理者如果能把只屬於組織 B 的使用者加入 A，B 的管理者就不能再修改他。

## 考慮過的選項

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | 依 DAB：物件的 `change_<type>` | 與 ansible.platform 的來源行為相同 | 有上述兩個問題 |
| B | 依 AWX：物件的 admin_role，換算成內建的 Organization Admin、Team Admin | 與 awx.awx 的來源行為相同 | 把內建角色寫死在判斷中，自訂角色一律不能指派；與 ADR 0025「權限只由 permission 決定」不一致 |
| C | 以 permission 判斷：物件的 `change_<type>`，加上角色中的每個 permission；組織成員另外採用 AWX 對使用者的限制 | 指派不會讓任何人取得指派者沒有的權限；只有內建角色時，結果與 AWX 幾乎相同 | 比 DAB 嚴格 |

## 決策

採用 C，由 `internal/core/rbac` 提供，controller API 與之後的 RBAC API 共用。

### 指派與撤銷的共同條件（`CanManageAssignment`）

actor 能指派或撤銷物件 o 上的角色 r，條件依序如下：

1. actor 是 superuser：可以。
2. r 是全域角色：不可以，只有 superuser 能指派。
3. r 含有 `member_organization` 或 `member_team`，而且 `MANAGE_ORGANIZATION_AUTH` 為 false：不可以。這對應 AWX 的 member、admin 角色。其他角色不看這個設定。
4. r 中的每個 permission，加上 o 的類型的 `change_<type>`，actor 都要在 o 上擁有。「擁有」的意思與 ADR 0027 相同：全域指派、在 o 上，或在 o 的父物件上。

撤銷也使用相同的條件：權限較小的人不能移除權限較大的人。角色指派給團隊時也是這個條件，團隊可以擁有的角色另外受 ADR 0025 限制。

### 指派給使用者時對對象的條件（`CanAssignUser`）

r 含有 `member_organization`，而且 actor 不是 superuser 時，actor 另外要能管理對象使用者：

- 對象不是 superuser，也沒有全域指派。
- actor 涵蓋對象所有的權限（ADR 0027 第 6 條）。
- 對象可以不屬於任何組織（AWX 的 `allow_orphans=True`）。否則剛建立、還沒有組織的使用者，只有 superuser 能加入組織。

其他角色（例如 Team Member）只要求看得到對象，與 AWX、DAB 相同。

撤銷不檢查對象。AWX 在撤銷時也檢查，結果是使用者同時屬於兩個組織時，任一個組織的管理者都不能把他移出自己的組織。撤銷只會減少權限，沒有要防範的風險，所以不採用這個限制。

### 不提供使用者撤銷自己的指派

DAB 允許能修改對象使用者的人撤銷他的指派，而使用者可以修改自己，所以也能自行退出組織與團隊。AWX 不允許。Playcue 不採用：使用者自行退出組織後，原本的管理者就不能再修改他。

### controller API 的成員子端點

三個端點的行為相同，依 AWX 的 `BaseUsersList`：

- POST `{"id": N}`：指派。已經有相同的指派時也回 204。
- POST `{"id": N, "disassociate": true}`：撤銷。沒有這個指派時也回 204。
- 使用者不存在或看不到時 400，沒有權限時 403。父物件不存在或看不到時 404。處理期間使用者或父物件被刪除時，狀態碼也相同；但父物件被刪除時，權限來自它的 actor 已經沒有權限，回 403，撤銷則因為指派已不存在而回 204。
- POST 沒有 `id`：建立使用者並指派角色。
  - 先驗證欄位（400），再檢查權限（403），順序同 AWX。帳號重複是例外：AWX 在權限之前檢查，Playcue 由資料庫在寫入時檢查，沒有權限的人一律得到 403，不能以此探測帳號是否存在。
  - 需要 `CanAddUser`，以及上述的共同條件。非 superuser 不能設定 `is_superuser` 與 `is_system_auditor`。
  - 建立與指派在同一個交易中。AWX 先建立使用者再檢查指派的權限，沒有權限時使用者仍然留下；Playcue 不會。
- OPTIONS：能建立使用者並指派時才列出 `POST`。AWX 對看得到父物件的人都列出。
- `users/<id>/organizations/`、`users/<id>/admin_of_organizations/`、`users/<id>/teams/` 維持唯讀，同 AWX。

### 並行

指派與撤銷在交易中以 `identity.LockUser` 依 id 的順序鎖住對象與 actor，以最新的內容檢查後寫入，與修改使用者相同（ADR 0027、0028）：

- 兩個組織的管理者同時把同一個使用者加入各自的組織時，後取得鎖的請求會看到前一個的結果而被拒絕。
- 插入指派時，外鍵檢查要取得對象與 actor 的 KEY SHARE。先依固定的順序鎖住，就不會與修改使用者互相等待（#49）。

RBAC API（#23）指派給使用者時也要使用同一個流程。

## 後果

- 從指派不能取得指派者沒有的權限，與 ADR 0027 一起擋住兩條路徑。
- 只有內建角色時，Organization Admin 能管理組織的成員、管理者與組織內團隊的成員，Team Admin 能管理團隊的成員，與 AWX 相同。
- 比 DAB 嚴格：
  - 自訂角色要指派某個角色時，必須包含那個角色的所有 permission。
  - 組織管理者不能把屬於其他組織的使用者加入自己的組織，要由 superuser 或管理雙方的人處理。
  - 使用者不能自行退出組織或團隊。
- 組織管理者可以把不屬於任何組織、也沒有其他權限的使用者加入自己的組織，之後就能修改他（包括重設密碼），與 AWX 相同。
- 把其他組織的使用者加入團隊不受限制。加入之後，原本組織的管理者可能因為不涵蓋團隊的權限而不能修改他（ADR 0027）。跨組織的團隊是常見的用法，與 AWX 相同，不限制。
- 看不到的使用者不能加入，也不能移除。例如只管理團隊的人看不到其他組織的成員時，要由看得到的人移除。
- 經過這個流程的撤銷會鎖住被撤銷的人，所以 actor 自己的指派同時被撤銷時，兩個請求依序執行，後執行的以最新的權限檢查。不鎖住使用者的變更仍有很小的時間窗，以檢查時的權限為準，與修改使用者的限制相同：
  - 刪除組織或團隊，或把團隊移到其他組織。
  - 團隊的角色指派。
  - 修改 role definition 的 permission。
  - 修改權限計算的設定（`MANAGE_ORGANIZATION_AUTH` 等）。
- 沒有 `change` 動作的資源類型，只有 superuser 能指派它的角色。加入這種資源時要重新檢討。
