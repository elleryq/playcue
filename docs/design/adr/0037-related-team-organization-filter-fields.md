# 0037. 經過關聯篩選團隊與組織時只能使用摘要中的欄位，組織不能以團隊篩選

- 狀態：已採用
- 日期：2026-12-22

## 脈絡

[ADR 0036](0036-related-user-filter-fields.md) 限制了經過關聯篩選使用者的欄位，並在「後果」中記下團隊與組織也有同樣的問題（#83）。以測試重現了以下情況：

- **角色指派**：組織 B 的團隊 T 在組織 A 上有角色。依 `VisibleAssignments`，看得到物件就看得到指派，所以組織 A 的成員看得到這筆指派，但看不到組織 B 與 T（都是 404）。透過這筆指派可以猜出：
  - `role_team_assignments/?team__organization__name=B`：T 所屬組織的名稱。指派的 `summary_fields.team` 只有 `id`、`name`、`description`，沒有組織。
  - `team__organization__teams__name__startswith=`：組織 B 其他團隊的名稱。
  - `team__organization__max_hosts=`：組織 B 的欄位。
- **團隊列表**：只有 Team Member 角色時看得到團隊，但看不到組織。`teams/?organization__teams__name__startswith=` 可以猜出同組織其他團隊的名稱。
- **組織列表**：看得到組織，不代表看得到它所有的團隊（例如只有 view_organization 的自訂角色）。`organizations/?teams__name__startswith=` 可以猜出看不到的團隊的名稱。

前兩種是一對一的關聯，問題出在摘要沒有的欄位，以及從那裡再往下走到的關聯。第三種是一對多的關聯：看不到的團隊本身就不該出現，只開放摘要中的欄位也擋不住。

[ADR 0022](0022-list-query-and-resource-endpoints.md) 決定跨關聯的條件沿用 DAB 的語意，並以 `teams__name=x` 為例。[ADR 0031](0031-role-access-and-gateway-members.md) 與 0036 已經在個別的地方限制只能用輸出（摘要）中的欄位。

DAB 與 AWX 沒有這個限制。`awx.awx` 24.6.1 與 `ansible.platform` 的模組沒有使用這些跨關聯篩選，只用 `organization=<id>` 這類外鍵本身。

## 考慮過的選項

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | 與 0036 相同：經過關聯時，團隊與組織只能用摘要中的欄位，不能再走到其他關聯；組織的 `teams` 關聯移除 | 與 0036 一致；以 Schema 宣告，SQL 不變 | `team__organization__*`、`organizations/?teams__*` 等與 AWX 不同 |
| B | 在 `query` 加上關聯資源的可見範圍，經過團隊、組織的條件只比對請求者看得到的物件 | 看得到的物件仍可用所有欄位，最接近 AWX | 要把請求者帶進查詢的組合，每個條件多一段權限子查詢，排序也要處理；改動大 |
| C | 一對一用 A，一對多（組織的 `teams`）用 B | 保留 `organizations/?teams__name=` | 兩種機制並存；仍要實作 B 的大部分 |

## 決策

採用 A。

- `identity.OrganizationRef(name, column)`、`identity.TeamRef(name, column)` 是指向組織、團隊的關聯欄位。關聯資源的 Schema 只有 `id`、`name`、`description`，沒有再往下的關聯。
- 以 `EXISTS` 指向組織、團隊的關聯都使用它們：團隊的 `organization`、團隊角色指派的 `team`。新增這種關聯時也要使用它們。
- 組織的 `teams` 關聯移除，`organizations/?teams__name=`、`?teams=<id>` 回 400（`Organization has no field named 'teams'`）。
- 其他欄位與再往下的關聯回 400，例如 `team__organization`、`team__created_by`、`organization__max_hosts`、`organization__teams`，篩選與排序都一樣。
- `description` 列為可以使用的欄位：controller API 的摘要中有組織與團隊的 `description`。gateway API 團隊摘要中的組織只有 `id`、`name`，但同一位使用者可以從 controller API 讀到，所以不算新的洩漏。
- 團隊與組織列表本身已經套用可見範圍，仍可以用自己的所有欄位篩選。外鍵本身（`teams/?organization=<id>`）與預設排序（`organization__name`）不受影響。

## 後果

- 經過關聯無法再猜出看不到的團隊、組織的欄位，以及與它們關聯的物件。
- 與 AWX、DAB 不同：
  - `role_team_assignments/?team__organization=<id>` 回 400。需要時可以先在 `teams/` 以 `organization` 查出團隊的 id，再以 `team__in` 篩選。
  - `organizations/?teams__name=` 回 400。需要時可以先在 `teams/` 以 `name` 查出 `organization`。
- 0036 與這份 ADR 合起來的規則是：關聯的對象有可見範圍時，經過關聯只能使用摘要中的欄位，而且只走一層。之後新增資源（inventory、project 等）的關聯時，依同樣的規則宣告關聯資源的 Schema。
- 關聯的對象是所有已驗證的使用者都看得到的資源時不受這個規則限制，例如角色指派的 `role_definition`（role definition 列表沒有可見範圍）與 `content_type`（由 registry 組成）。所以 `role_definition__created`、`role_definition__created_by__username` 等仍可以使用，與 DAB 相同；經過它們走到有可見範圍的資源時，仍使用 `UserRef` 等。
- 這部分改變了 ADR 0022：跨關聯的條件仍沿用 DAB 的語意，但關聯資源可以使用的欄位與關聯依上面的規則限制，0022 的例子 `teams__name=x` 現在回 400。
- 之後若需要保留一對多的篩選，再評估選項 B。
