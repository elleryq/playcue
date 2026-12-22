# 0036. 經過關聯篩選使用者時只能使用摘要中的欄位

- 狀態：已採用
- 日期：2026-12-22

## 脈絡

列表可以經過關聯，以使用者的欄位篩選與排序（[ADR 0022](0022-list-query-and-resource-endpoints.md)），例如：

- `role_user_assignments/?user__email__startswith=s`、`role_definitions/<id>/user_assignments/` 的 `user__*`
- 使用者、組織、團隊、role definition、角色指派的 `created_by__*`、`modified_by__*`
- `tokens/` 的 `user__*`

這些條件不看請求者看不看得到那位使用者。`ORG_ADMINS_CAN_SEE_ALL_USERS` 為 false 時，一般成員對某位使用者的 `users/<id>/` 得到 404，但只要這位使用者在成員看得到的物件上有角色指派，`role_user_assignments/?user__email__startswith=s` 就會依是否相符回 1 筆或 0 筆，可以逐字猜出 email（#73）。依 `user__email` 排序也一樣能比較出大小。

`summary_fields` 本來就會列出關聯使用者的 `id`、`username`、`first_name`、`last_name`，所以這些欄位不會多洩漏什麼；問題在 `email`、`last_login`、`is_superuser`、`created` 等摘要中沒有的欄位。

DAB 與 AWX 的篩選沒有這個限制（閱讀程式碼，沒有實際執行）。已經處理過的類似情況：

- [ADR 0031](0031-role-access-and-gateway-members.md)：「誰能存取物件」的列表只能以輸出的欄位篩選。
- [ADR 0033](0033-activity-stream.md)：稽核紀錄的操作者只能以 id 與帳號篩選。

`awx.awx` 24.6.1 與 `ansible.platform` 的模組都沒有經過關聯以使用者的欄位篩選。

## 考慮過的選項

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | 經過關聯時，使用者只能以摘要中的欄位（`id`、`username`、`first_name`、`last_name`）篩選與排序 | 與 0031、0033 的規則一致；以 Schema 宣告，SQL 不變 | 看得到那位使用者的人（例如 superuser）也不能用 `created_by__email` 等篩選 |
| B | 經過關聯的使用者條件加上可見範圍（`VisibleUsers`），看不到的視為不符合 | 欄位不受限 | Schema 是靜態的，要把請求者帶進條件的組合；每個條件多一段權限子查詢；排序也要另外處理 |
| C | 與 DAB 相同，不限制 | 不用修改 | 可以猜出看不到的使用者的 email |

## 決策

採用 A。

- `identity.UserRef(name, column)` 是指向使用者的關聯欄位。關聯資源的 Schema 只有 `id`、`username`、`first_name`、`last_name`，沒有再往下的關聯。
- 以 `EXISTS` 指向 `users` 資料表的關聯都使用它：`created_by`、`modified_by`、角色指派的 `user`、token 的 `user`。新增這種關聯時也要使用它。同一列中的嵌入欄位可以更嚴格，例如稽核紀錄的操作者只能以 id 與帳號篩選（ADR 0033、0035），不要改成 `UserRef`。
- 其他欄位（`email`、`last_login`、`is_superuser`、`created`、`created_by` 等）經過關聯時回 400（`User has no field named 'email'`），篩選與排序都一樣。
- 使用者列表本身（`users/`）已經套用可見範圍，仍可以用使用者的所有欄位篩選，包括 `email`。

## 後果

- 經過關聯無法再猜出看不到的使用者的 email 等欄位。
- 與 AWX、DAB 不同：`organizations/?created_by__email=...`、`role_user_assignments/?user__is_superuser=true` 等回 400。需要時可以先在 `users/` 以這些欄位查出 id，再以 id 篩選。
- `created_by__created_by__username` 這類經過兩層使用者的條件也不再支援。
- 經過關聯的 `password` 由 403（`Filtering on field password is not allowed.`，ADR 0022 的 `Private` 欄位）改成 400，因為關聯的 Schema 中沒有這個欄位。使用者列表本身的 `password` 仍是 403。
- 團隊與組織有同樣的問題，這份 ADR 不處理：看得到指派不代表看得到指派的團隊所屬的組織，例如 `role_team_assignments/?team__organization__teams__name__startswith=x` 可以猜出看不到的組織的團隊名稱。由 #83 處理。
- 之後若需要以其他欄位篩選，再評估選項 B。
