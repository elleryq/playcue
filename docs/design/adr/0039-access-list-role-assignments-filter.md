# 0039. 存取列表的 role_assignments 只走到授予這個物件權限的指派

- 狀態：已採用
- 日期：2026-12-25

## 脈絡

`role_user_access/`、`role_team_access/`（ADR 0031）列出能存取一個物件的使用者與團隊。看得到物件就看得到整個列表，包括請求者看不到的使用者與團隊，所以列表只能以輸出的欄位篩選。

公開的 ansible-ui（Apache-2.0）的存取列表（`frontend/common/access/components/AccessList.tsx`）以 `role_assignments__role_definition__name__icontains` 篩選角色名稱，目前回 400。DAB 的 `role_assignments` 是使用者（或團隊）所有的指派。照做的話，請求者可以用這個篩選，探測看不到的使用者在其他物件上有哪些角色。

列表中每一列的 `object_role_assignments` 已經輸出授予這個物件權限的指派的角色（id 與名稱）。

## 考慮過的選項

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | 與 DAB 相同，走到所有的指派 | 與 DAB 一致 | 可以探測看不到的使用者在其他物件上的角色 |
| B | 只走到授予這個物件權限的指派（與 `object_role_assignments` 相同的範圍），只能比對角色的 id 與名稱 | 不多透露輸出以外的資訊；ansible-ui 的用法可以使用 | 與 DAB 不同：使用者在其他物件上的角色不會符合 |
| C | 維持 400 | 不必修改 | ansible-ui 的存取列表無法以角色篩選 |

## 決策

採用 B。

- `role_assignments` 的範圍與 `rbac.Access` 的 `UserAssignments`／`TeamAssignments` 相同：全域指派、物件上與父物件上的指派，使用者另外包含讓他成為有權限的團隊的成員的指派。
- 經過 `role_assignments` 只能使用指派的 `id`、`role_definition`（id），以及角色的 `id`、`name`，都已經出現在輸出或授予權限的指派的列表中。其他欄位（`content_type`、`object_id`、`user`、`team`、角色的 `description`、`created_by` 等）回 400。
- 範圍依請求的物件而不同，所以列表的 Schema 由 `Access.UserSchema`／`Access.TeamSchema` 在每個請求產生；物件的 id 與 permission 名稱直接寫進關聯的 SQL（不是請求中的字串）。

## 後果

- ansible-ui 的存取列表可以以角色名稱篩選，結果與畫面上每一列的角色一致。
- 與 DAB 不同：使用者在其他物件上的角色不會符合。依賴 DAB 行為的客戶端會得到較少的結果。
- superuser 經由 `is_superuser` 取得權限；沒有授予權限的指派時不會符合 `role_assignments` 的條件，與 DAB 相同。
- 物件的 id 與 permission 名稱寫進 SQL，每個物件的 SQL 文字不同，pgx 的 statement cache 會各存一份；只在使用這個篩選時發生。
- 新增經過 `role_assignments` 可以使用的欄位時，要確認它已經出現在輸出中。
