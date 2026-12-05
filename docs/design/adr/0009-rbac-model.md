# 0009. RBAC：單一模型，舊角色 API 以轉換層提供

- 狀態：已採用
- 日期：2026-12-05

## 脈絡

AWX 有兩套 RBAC：

- 舊模型：每個資源上的固定角色（例如 `admin_role`、`execute_role`、`use_role`），透過 `/roles/{id}/users/`、`/roles/{id}/teams/` 指派。
- 新模型：[django-ansible-base](https://github.com/ansible/django-ansible-base) 的 role definition 加上 role assignment。

AWX 兩套都保留，並在兩者之間同步（`awx/main/models/rbac.py`）。

collection 方面：`role` 模組使用舊 API，從資源的 `summary_fields.object_roles` 找出角色 id，再對 `/roles/{id}/users/` 或 `/roles/{id}/teams/` 做 associate／disassociate；`role_definition`、`role_user_assignment`、`role_team_assignment` 模組使用新 API。`role` 模組在既有的 playbook 中用得非常普遍。

## 考慮過的選項

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| R1 | 只做新 API | 實作最乾淨 | 使用 `role` 模組的 playbook 都要改寫 |
| R2 | 內部只有新模型，舊 API 為轉換層 | `role` 模組可以直接用；不必維護兩套模型與同步 | 要維護對照表，並以新模型重現舊模型的隱含繼承 |
| R3 | 兩套都實作並同步（AWX 的做法） | 相容性最高 | 複雜度最高 |

## 決策

採用 R2：

- 內部只有一套模型，採用 django-ansible-base 的 RBAC 設計。
- 資源的 `summary_fields.object_roles` 與 `/roles/{id}/users/`、`/roles/{id}/teams/`，對應到新模型中「該物件上的對應角色」的指派。
- 轉換層放在 controller API 相容的後期，先完成新 API。

## 後果

- 需要維護舊角色名稱與新角色定義的對照表。
- 舊模型隱含的繼承關係（例如組織 admin 自動擁有組織下資源的 admin 權限）必須以新模型重現，並以測試確認行為一致。
- 多組織隔離以組織為權限邊界，在同一套模型中處理。
