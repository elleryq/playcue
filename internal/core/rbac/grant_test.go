package rbac_test

import (
	"testing"

	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
)

// customRole 建立組織的自訂角色。
func (w *world) customRole(name string, perms ...string) rbac.RoleDefinition {
	w.t.Helper()
	o := rbac.TypeOrganization
	rd, err := w.rbac.CreateRoleDefinition(w.t.Context(), nil, rbac.RoleDefinition{Name: name, ContentType: &o, Permissions: perms})
	if err != nil {
		w.t.Fatal(err)
	}
	return rd
}

func TestCanManageAssignment(t *testing.T) {
	w := newWorld(t)
	orgAdmin, orgMember := w.role(rbac.OrganizationAdmin), w.role(rbac.OrganizationMember)
	teamAdmin, teamMember := w.role(rbac.TeamAdmin), w.role(rbac.TeamMember)
	auditor, viewer := w.role(rbac.PlatformAuditor), w.role("Org Viewer")

	// 有 change_organization，但沒有 Organization Admin 的其他 permission。
	editorRole := w.customRole("Org Editor", rbac.ViewOrganization, rbac.ChangeOrganization, rbac.MemberOrganization)
	editor := w.user("editor", false)
	w.assignUser("Org Editor", editor, &w.a.ID)
	basicRole := w.customRole("Org Basic", rbac.ViewOrganization, rbac.MemberOrganization)

	check := func(actor identity.User, rd rbac.RoleDefinition, obj *int64, want bool) {
		t.Helper()
		if got, err := w.rbac.CanManageAssignment(t.Context(), actor, rd, obj); err != nil || got != want {
			t.Errorf("CanManageAssignment(%s, %s) = %t, %v; want %t", actor.Username, rd.Name, got, err, want)
		}
	}
	for _, rd := range []rbac.RoleDefinition{orgAdmin, orgMember, viewer, editorRole} {
		check(w.super, rd, &w.a.ID, true)
		check(w.adminA, rd, &w.a.ID, true)
		check(w.adminA, rd, &w.b.ID, false)
		check(w.memberA, rd, &w.a.ID, false) // 擁有 Organization Member 的每個 permission，但沒有 change_organization
		check(w.auditor, rd, &w.a.ID, false)
		check(w.outsider, rd, &w.a.ID, false)
	}
	for _, rd := range []rbac.RoleDefinition{teamAdmin, teamMember} {
		check(w.adminA, rd, &w.a2.ID, true) // 經由父組織
		check(w.adminA2, rd, &w.a2.ID, true)
		check(w.adminA2, rd, &w.a1.ID, false)
		check(w.adminA, rd, &w.b1.ID, false)
		check(w.inA1, rd, &w.a1.ID, false)
		check(editor, rd, &w.a1.ID, false)
	}
	// 不能授予自己沒有的 permission：不能把自己或別人升為 Organization Admin。
	check(editor, orgAdmin, &w.a.ID, false)
	check(editor, orgMember, &w.a.ID, false) // 沒有 view_team
	check(editor, editorRole, &w.a.ID, true)
	check(editor, basicRole, &w.a.ID, true)
	// 全域角色只有 superuser 可以。
	check(w.super, auditor, nil, true)
	check(w.adminA, auditor, nil, false)
	check(w.auditor, auditor, nil, false)

	// 設定為 false 時，含成員關係的角色只有 superuser 可以指派，其他角色不受影響。
	w.setting("MANAGE_ORGANIZATION_AUTH", false)
	check(w.adminA, orgMember, &w.a.ID, false)
	check(w.adminA, orgAdmin, &w.a.ID, false)
	check(w.adminA2, teamMember, &w.a2.ID, false)
	check(w.adminA, viewer, &w.a.ID, true)
	check(w.super, orgMember, &w.a.ID, true)
}

func TestCanAssignUser(t *testing.T) {
	w := newWorld(t)
	orgMember, teamMember, viewer := w.role(rbac.OrganizationMember), w.role(rbac.TeamMember), w.role("Org Viewer")
	memberB := w.user("memberB", false)
	w.assignUser(rbac.OrganizationMember, memberB, &w.b.ID)

	tests := []struct {
		actor, target identity.User
		rd            rbac.RoleDefinition
		obj           int64
		want          bool
	}{
		{w.adminA, w.outsider, orgMember, w.a.ID, true}, // 不屬於任何組織
		{w.adminA, w.memberA, orgMember, w.a.ID, true},
		{w.adminA, w.adminA, orgMember, w.a.ID, true},
		{w.adminA, w.inA1, orgMember, w.a.ID, true}, // 權限都在 A 之內
		// 其他組織的成員、只在其他組織的團隊中、有全域角色、superuser。
		{w.adminA, memberB, orgMember, w.a.ID, false},
		{w.adminA, w.inB1, orgMember, w.a.ID, false},
		{w.adminA, w.auditor, orgMember, w.a.ID, false},
		{w.adminA, w.super, orgMember, w.a.ID, false},
		{w.super, memberB, orgMember, w.a.ID, true},
		{w.super, w.super, orgMember, w.a.ID, true},
		{w.memberA, w.outsider, orgMember, w.a.ID, false},
		// 不含 member_organization 的角色不檢查對象。
		{w.adminA, memberB, teamMember, w.a1.ID, true},
		{w.adminA, w.super, teamMember, w.a1.ID, true},
		{w.adminA, memberB, viewer, w.a.ID, true},
		{w.memberA, memberB, teamMember, w.a1.ID, false},
	}
	for _, tt := range tests {
		got, err := w.rbac.CanAssignUser(t.Context(), tt.actor, tt.target, tt.rd, &tt.obj)
		if err != nil || got != tt.want {
			t.Errorf("CanAssignUser(%s, %s, %s) = %t, %v; want %t", tt.actor.Username, tt.target.Username, tt.rd.Name, got, err, tt.want)
		}
	}
}
