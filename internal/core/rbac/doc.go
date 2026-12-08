// Package rbac 是 RBAC 的核心（ADR 0009、ADR 0025）：role definition、使用者與團隊的
// 角色指派，以及權限的計算。模型沿用 django-ansible-base，規則依 AWX 的設定。
//
//   - 資源類型與 permission 定義在程式中（[ContentTypes]、[Permissions]），內建角色
//     （[ManagedRoles]）由 migration 建立。
//   - 權限在查詢時以 SQL 計算，不預先展開：[Service.Has] 判斷單一物件，[Service.Visible]
//     回傳列表的可見範圍（query.Cond），[Service.VisibleUsers]、[Service.VisibleTeams]、
//     [Service.CanChangeUser] 是使用者與團隊的政策。
//   - 組織與團隊的成員關係是角色指派：含 member_organization、member_team 的角色。
//
// 誰可以指派角色（指派者的權限）由 RBAC API 依 DAB 的規則判斷。
package rbac
