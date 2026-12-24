package rbac_test

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

func where(s *query.Schema, conds ...query.Cond) *query.Query {
	q := query.New(s)
	for _, c := range conds {
		q.And(c)
	}
	return q
}

// 反過來查詢的結果要與 Has 一致：每個使用者、物件與 permission 的組合。
func TestAccessMatchesHas(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	// 團隊有只含團隊 permission 的組織角色、有 member_team 的自訂組織角色、其他組織的團隊成員。
	orgType := rbac.TypeOrganization
	// 自訂角色目前不能含團隊的 permission，直接寫入資料庫。
	teamViewer := w.rawRole("Team Viewer", &orgType, rbac.ViewOrganization, rbac.ViewTeam, rbac.ChangeTeam)
	w.assignTeam(teamViewer, w.a1, &w.b.ID)
	w.rawRole("Joiner", &orgType, rbac.ViewOrganization, rbac.ViewTeam, rbac.MemberTeam)
	joiner, adder := w.user("joiner", false), w.user("adder", false)
	w.assignUser("Joiner", joiner, &w.a.ID)
	w.rawRole("Adder", &orgType, rbac.ViewOrganization, rbac.ViewTeam, rbac.AddTeam)
	w.assignUser("Adder", adder, &w.b.ID)

	users, err := w.ids.ListUsers(ctx, query.New(identity.UserSchema), -1, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range []*rbac.Object{org(w.a), org(w.b), team(w.a1), team(w.a2), team(w.b1)} {
		perms := slices.DeleteFunc(rbac.Permissions(o.Type), func(p string) bool { return strings.HasPrefix(p, "add_") })
		for _, perm := range append([]string{""}, perms...) {
			a := rbac.Access{Object: *o, Permission: perm}
			listed, err := w.rbac.ListAccessUsers(ctx, where(rbac.AccessUserSchema, a.Users()), -1, 0)
			if err != nil {
				t.Fatal(err)
			}
			got := map[int64]bool{}
			for _, u := range listed {
				got[u.ID] = true
			}
			if n, err := w.rbac.CountAccessUsers(ctx, where(rbac.AccessUserSchema, a.Users())); err != nil || n != int64(len(listed)) {
				t.Errorf("count = %d, %v, want %d", n, err, len(listed))
			}
			for _, u := range users {
				want := perm != "" && w.has(u, perm, o) ||
					perm == "" && slices.ContainsFunc(perms, func(p string) bool { return w.has(u, p, o) })
				if got[u.ID] != want {
					t.Errorf("%s %q on %v: listed = %v, Has = %v", u.Username, perm, o, got[u.ID], want)
				}
				// 除了 superuser，有權限的使用者一定有授予權限的指派。
				n, err := w.rbac.CountUserAssignments(ctx, where(rbac.UserAssignmentSchema, a.UserAssignments(), rbac.UserAssignmentSchema.Eq("user", u.ID)))
				if err != nil {
					t.Fatal(err)
				}
				if !u.IsSuperuser && (n > 0) != want {
					t.Errorf("%s %q on %v: %d assignments, Has = %v", u.Username, perm, o, n, want)
				}
			}
		}
	}
}

func TestAccessTeams(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	orgType := rbac.TypeOrganization
	// 自訂角色目前不能含團隊的 permission，直接寫入資料庫。
	teamViewer := w.rawRole("Team Viewer", &orgType, rbac.ViewOrganization, rbac.ViewTeam)
	w.assignTeam(teamViewer, w.a1, &w.b.ID)
	for _, c := range []struct {
		o    *rbac.Object
		perm string
		want []string
	}{
		{org(w.a), "", []string{"B1"}},
		{org(w.a), rbac.ChangeOrganization, nil},
		{org(w.b), rbac.ViewOrganization, []string{"A1"}},
		{team(w.b1), "", []string{"A1"}},
		{team(w.b1), rbac.ChangeTeam, nil},
		{team(w.a1), "", nil}, // B1 在 A 上的角色沒有團隊的 permission
	} {
		a := rbac.Access{Object: *c.o, Permission: c.perm}
		teams, err := w.rbac.ListAccessTeams(ctx, where(rbac.AccessTeamSchema, a.Teams()), -1, 0)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, tm := range teams {
			got = append(got, tm.Name)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%v %q: teams = %v, want %v", c.o, c.perm, got, c.want)
		}
		n, err := w.rbac.CountTeamAssignments(ctx, where(rbac.TeamAssignmentSchema, a.TeamAssignments()))
		if err != nil || int(n) != len(c.want) {
			t.Errorf("%v %q: %d assignments, %v", c.o, c.perm, n, err)
		}
	}
}

func TestParseAccessSlug(t *testing.T) {
	for slug, want := range map[string][2]string{
		"shared.team": {"team", ""}, "shared.organization": {"organization", ""},
		"shared.view_team": {"team", "view_team"}, "shared.member_organization": {"organization", "member_organization"},
	} {
		if ct, perm, ok := rbac.ParseAccessSlug(slug); !ok || [2]string{ct, perm} != want {
			t.Errorf("%s = %s, %s, %v", slug, ct, perm, ok)
		}
	}
	for _, slug := range []string{"", "team", "view_team", "shared.", "shared.add_team", "awx.view_team", "shared.team\x00"} {
		if ct, perm, ok := rbac.ParseAccessSlug(slug); ok {
			t.Errorf("%q = %s, %s", slug, ct, perm)
		}
	}
}

// ListAccessUsers 等只接受存取列表的 Schema 與 Access.UserSchema 等加上 role_assignments 的版本，不接受
// Model 與 Table 相同的其他 Schema（identity.UserSchema 有 email，ADR 0031）。
func TestAccessSchemaCheck(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	a := rbac.Access{Object: rbac.Object{Type: rbac.TypeOrganization, ID: w.a.ID}}
	if _, err := w.rbac.ListAccessUsers(ctx, query.New(a.UserSchema()), -1, 0); err != nil {
		t.Errorf("UserSchema: %v", err)
	}
	if _, err := w.rbac.CountAccessTeams(ctx, query.New(a.TeamSchema())); err != nil {
		t.Errorf("TeamSchema: %v", err)
	}
	if _, err := w.rbac.ListAccessUsers(ctx, query.New(identity.UserSchema), -1, 0); err == nil {
		t.Error("ListAccessUsers accepted identity.UserSchema")
	}
	if _, err := w.rbac.CountAccessUsers(ctx, query.New(identity.UserSchema)); err == nil {
		t.Error("CountAccessUsers accepted identity.UserSchema")
	}
	if _, err := w.rbac.CountAccessTeams(ctx, query.New(identity.TeamSchema)); err == nil {
		t.Error("CountAccessTeams accepted identity.TeamSchema")
	}
}
