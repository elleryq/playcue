package rbac_test

import (
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/identity/password"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/settings"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/storetest"
)

type env struct {
	t        *testing.T
	pool     *pgxpool.Pool
	ids      *identity.Service
	rbac     *rbac.Service
	settings *settings.Store
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := t.Context()
	pool, err := store.Open(ctx, storetest.NewDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := store.Migrate(ctx, pool, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	fast := password.Params{Memory: 64, Time: 1, Threads: 1, SaltLen: 16, KeyLen: 32}
	st := settings.NewStore(settings.NewDefaultRegistry(), pool, nil)
	return &env{t: t, pool: pool, ids: identity.New(pool, password.New(fast, 0), nil), rbac: rbac.New(pool, st), settings: st}
}

func (e *env) user(name string, superuser bool) identity.User {
	e.t.Helper()
	u, err := e.ids.CreateUser(e.t.Context(), nil, identity.User{Username: name, IsSuperuser: superuser}, "")
	if err != nil {
		e.t.Fatal(err)
	}
	return u
}

func (e *env) org(name string) identity.Organization {
	e.t.Helper()
	o, err := e.ids.CreateOrganization(e.t.Context(), nil, identity.Organization{Name: name})
	if err != nil {
		e.t.Fatal(err)
	}
	return o
}

func (e *env) team(name string, org identity.Organization) identity.Team {
	e.t.Helper()
	tm, err := e.ids.CreateTeam(e.t.Context(), nil, identity.Team{Name: name, OrganizationID: org.ID})
	if err != nil {
		e.t.Fatal(err)
	}
	return tm
}

func (e *env) role(name string) rbac.RoleDefinition {
	e.t.Helper()
	rd, err := e.rbac.GetRoleDefinitionByName(e.t.Context(), name)
	if err != nil {
		e.t.Fatal(err)
	}
	return rd
}

func (e *env) assignUser(role string, u identity.User, obj *int64) rbac.UserAssignment {
	e.t.Helper()
	a, err := e.rbac.AssignUser(e.t.Context(), nil, e.role(role).ID, u.ID, obj)
	if err != nil {
		e.t.Fatalf("assign %s to %s: %v", role, u.Username, err)
	}
	return a
}

func (e *env) assignTeam(roleID int64, tm identity.Team, obj *int64) {
	e.t.Helper()
	if _, err := e.rbac.AssignTeam(e.t.Context(), nil, roleID, tm.ID, obj); err != nil {
		e.t.Fatalf("assign role %d to team %s: %v", roleID, tm.Name, err)
	}
}

func (e *env) setting(key string, v bool) {
	e.t.Helper()
	raw, _ := json.Marshal(v)
	if err := e.settings.Set(e.t.Context(), map[string]json.RawMessage{key: raw}); err != nil {
		e.t.Fatal(err)
	}
}

func wantValidation(t *testing.T, err error, field, msg string) {
	t.Helper()
	ve, ok := errors.AsType[*core.ValidationError](err)
	if !ok {
		t.Fatalf("err = %v, want ValidationError", err)
	}
	got := ve.NonField
	if field != "" {
		got = ve.Fields[field]
	}
	if !slices.Contains(got, msg) {
		t.Errorf("errors = %+v, want %s: %q", ve, field, msg)
	}
}

// 程式中的內建角色與 migration 建立的內容一致。
func TestManagedRoles(t *testing.T) {
	e := newEnv(t)
	q := query.New(rbac.RoleDefinitionSchema)
	q.And(rbac.RoleDefinitionSchema.Eq("managed", true))
	got, err := e.rbac.ListRoleDefinitions(t.Context(), q, -1, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := rbac.ManagedRoles()
	if len(got) != len(want) {
		t.Fatalf("managed roles = %d, want %d", len(got), len(want))
	}
	for i, w := range want {
		g := got[i]
		ct := ""
		if g.ContentType != nil {
			ct = *g.ContentType
		}
		if g.Name != w.Name || g.Description != w.Description || ct != w.ContentType || !reflect.DeepEqual(g.Permissions, w.Permissions) {
			t.Errorf("role %d = %s %q %q %v, want %+v", i, g.Name, g.Description, ct, g.Permissions, w)
		}
	}
}

func TestRoleDefinitions(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	org := rbac.TypeOrganization
	admin := e.user("admin", true)

	rd, err := e.rbac.CreateRoleDefinition(ctx, &admin.ID, rbac.RoleDefinition{
		Name: "Org Viewer", Description: "d", ContentType: &org,
		Permissions: []string{"view_organization", "member_organization", "view_organization"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rd.Managed || !reflect.DeepEqual(rd.Permissions, []string{"member_organization", "view_organization"}) || *rd.CreatedByID != admin.ID {
		t.Errorf("created = %+v", rd)
	}
	got, err := e.rbac.GetRoleDefinition(ctx, rd.ID)
	if err != nil || !reflect.DeepEqual(got.Permissions, rd.Permissions) {
		t.Errorf("get = %+v, %v", got, err)
	}

	// 更新：content_type 不能修改，會被忽略。
	team := rbac.TypeTeam
	rd.Name, rd.ContentType, rd.Permissions = "Org Changer", &team, []string{"view_organization", "change_organization"}
	rd, err = e.rbac.UpdateRoleDefinition(ctx, nil, rd)
	if err != nil {
		t.Fatal(err)
	}
	if rd.Name != "Org Changer" || *rd.ContentType != org || !reflect.DeepEqual(rd.Permissions, []string{"change_organization", "view_organization"}) {
		t.Errorf("updated = %+v", rd)
	}
	if got, _ := e.rbac.GetRoleDefinition(ctx, rd.ID); !reflect.DeepEqual(got.Permissions, rd.Permissions) {
		t.Errorf("stored permissions = %v", got.Permissions)
	}

	_, err = e.rbac.CreateRoleDefinition(ctx, nil, rbac.RoleDefinition{Name: "Org Changer", ContentType: &org, Permissions: []string{"view_organization"}})
	wantValidation(t, err, "name", "Role definition with this name already exists.")

	// 內建角色不能修改或刪除。
	managed := e.role("Organization Admin")
	if _, err := e.rbac.UpdateRoleDefinition(ctx, nil, managed); !errors.Is(err, rbac.ErrManagedRole) {
		t.Errorf("update managed err = %v", err)
	}
	if err := e.rbac.DeleteRoleDefinition(ctx, managed.ID); !errors.Is(err, rbac.ErrManagedRole) {
		t.Errorf("delete managed err = %v", err)
	}

	// 刪除角色時指派一併刪除。
	o := e.org("o")
	u := e.user("u", false)
	if _, err := e.rbac.AssignUser(ctx, nil, rd.ID, u.ID, &o.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.rbac.DeleteRoleDefinition(ctx, rd.ID); err != nil {
		t.Fatal(err)
	}
	if n, _ := e.rbac.CountUserAssignments(ctx, query.New(rbac.UserAssignmentSchema)); n != 0 {
		t.Errorf("assignments after deleting role = %d", n)
	}
	if err := e.rbac.DeleteRoleDefinition(ctx, rd.ID); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("delete again err = %v", err)
	}
	if _, err := e.rbac.UpdateRoleDefinition(ctx, nil, rd); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("update deleted err = %v", err)
	}
}

func TestRoleDefinitionValidation(t *testing.T) {
	e := newEnv(t)
	org, team, bogus := rbac.TypeOrganization, rbac.TypeTeam, "host"
	tests := []struct {
		name         string
		rd           rbac.RoleDefinition
		field, msg   string
		nonFieldOnly bool
	}{
		{"blank name", rbac.RoleDefinition{ContentType: &org, Permissions: []string{"view_organization"}}, "name", "This field may not be blank.", false},
		{"global", rbac.RoleDefinition{Name: "x", Permissions: []string{"view_organization"}}, "content_type", "System-wide roles are not enabled", false},
		{"unknown type", rbac.RoleDefinition{Name: "x", ContentType: &bogus}, "content_type", "Object with model=host does not exist.", false},
		{"team role", rbac.RoleDefinition{Name: "x", ContentType: &team, Permissions: []string{"view_team"}}, "", "Creating custom roles for teams is disabled", true},
		{"team permission", rbac.RoleDefinition{Name: "x", ContentType: &org, Permissions: []string{"view_organization", "view_team"}}, "", "Creating custom roles that include team permissions is disabled", true},
		{"add own type", rbac.RoleDefinition{Name: "x", ContentType: &org, Permissions: []string{"add_organization", "view_organization"}}, "permissions", `Permissions "add_organization" are not valid for organization roles`, false},
		{"unknown permission", rbac.RoleDefinition{Name: "x", ContentType: &org, Permissions: []string{"view_organization", "fly_organization"}}, "permissions", `Permissions "fly_organization" are not valid for organization roles`, false},
		{"no view", rbac.RoleDefinition{Name: "x", ContentType: &org, Permissions: []string{"change_organization"}}, "permissions", "Permissions for model organization needs to include view, got: change_organization", false},
		{"delete without change", rbac.RoleDefinition{Name: "x", ContentType: &org, Permissions: []string{"delete_organization", "view_organization"}}, "permissions", "Permissions for model organization needs to include change, got: delete_organization, view_organization", false},
		{"NUL", rbac.RoleDefinition{Name: "a\x00", ContentType: &org, Permissions: []string{"view_organization"}}, "name", "Null characters are not allowed.", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := e.rbac.CreateRoleDefinition(t.Context(), nil, tt.rd)
			wantValidation(t, err, tt.field, tt.msg)
		})
	}
}

func TestAssignments(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	o, other := e.org("o"), e.org("other")
	tm := e.team("t", o)
	u := e.user("u", false)

	a := e.assignUser("Organization Member", u, &o.ID)
	if *a.ContentType != rbac.TypeOrganization || *a.ObjectID != o.ID || a.UserID != u.ID {
		t.Errorf("assignment = %+v", a)
	}
	// 重複指派時回傳既有的指派。
	if again := e.assignUser("Organization Member", u, &o.ID); again.ID != a.ID {
		t.Errorf("duplicate assignment = %+v, want %+v", again, a)
	}
	g := e.assignUser("Platform Auditor", u, nil)
	if g.ContentType != nil || g.ObjectID != nil {
		t.Errorf("global assignment = %+v", g)
	}
	if again := e.assignUser("Platform Auditor", u, nil); again.ID != g.ID {
		t.Errorf("duplicate global assignment = %+v", again)
	}

	member, auditor := e.role("Organization Member"), e.role("Platform Auditor")
	missing := int64(999999)
	_, err := e.rbac.AssignUser(ctx, nil, member.ID, u.ID, nil)
	wantValidation(t, err, "object_id", "Object must be specified for this role assignment")
	_, err = e.rbac.AssignUser(ctx, nil, auditor.ID, u.ID, &o.ID)
	wantValidation(t, err, "object_id", "System role does not allow for object assignment")
	_, err = e.rbac.AssignUser(ctx, nil, member.ID, u.ID, &missing)
	wantValidation(t, err, "object_id", `Invalid pk "999999" - object does not exist.`)
	_, err = e.rbac.AssignUser(ctx, nil, missing, u.ID, &o.ID)
	wantValidation(t, err, "role_definition", `Invalid pk "999999" - object does not exist.`)
	_, err = e.rbac.AssignUser(ctx, nil, member.ID, missing, &o.ID)
	wantValidation(t, err, "user", `Invalid pk "999999" - object does not exist.`)
	if _, err := e.rbac.AssignUser(ctx, &missing, member.ID, u.ID, &other.ID); !errors.Is(err, core.ErrUnknownActor) {
		t.Errorf("unknown actor err = %v", err)
	}

	// 團隊可以擁有的角色（ADR 0025）。
	_, err = e.rbac.AssignTeam(ctx, nil, auditor.ID, tm.ID, nil)
	wantValidation(t, err, "", "Global roles are not enabled for teams")
	_, err = e.rbac.AssignTeam(ctx, nil, e.role("Team Member").ID, tm.ID, &tm.ID)
	wantValidation(t, err, "", "Assigning team permissions to other teams is not allowed")
	_, err = e.rbac.AssignTeam(ctx, nil, member.ID, tm.ID, &o.ID)
	wantValidation(t, err, "", "Assigning organization member permission to teams is not allowed")
	orgType := rbac.TypeOrganization
	viewer, err := e.rbac.CreateRoleDefinition(ctx, nil, rbac.RoleDefinition{Name: "Org Viewer", ContentType: &orgType, Permissions: []string{"view_organization"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.rbac.AssignTeam(ctx, nil, viewer.ID, tm.ID, &other.ID); err != nil {
		t.Fatal(err)
	}
	// Organization Admin 也含 member_organization，DAB 先檢查成員的規則。
	_, err = e.rbac.AssignTeam(ctx, nil, e.role("Organization Admin").ID, tm.ID, &o.ID)
	wantValidation(t, err, "", "Assigning organization member permission to teams is not allowed")

	// 取消指派。
	if err := e.rbac.UnassignUser(ctx, auditor.ID, u.ID, nil); err != nil {
		t.Fatal(err)
	}
	if err := e.rbac.UnassignUser(ctx, auditor.ID, u.ID, nil); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("unassign again err = %v", err)
	}
	if err := e.rbac.UnassignTeam(ctx, viewer.ID, tm.ID, &other.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.rbac.DeleteUserAssignment(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.rbac.DeleteUserAssignment(ctx, a.ID); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("delete again err = %v", err)
	}
}

// 物件、使用者、團隊刪除時，指派一併刪除。
func TestAssignmentsFollowDeletes(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	o, keep := e.org("o"), e.org("keep")
	tm, keepTeam := e.team("t", o), e.team("k", keep)
	u, v := e.user("u", false), e.user("v", false)
	e.assignUser("Organization Member", u, &o.ID)
	e.assignUser("Organization Member", u, &keep.ID)
	e.assignUser("Team Member", v, &tm.ID)
	e.assignUser("Team Member", v, &keepTeam.ID)
	orgType := rbac.TypeOrganization
	viewer, err := e.rbac.CreateRoleDefinition(ctx, nil, rbac.RoleDefinition{Name: "Org Viewer", ContentType: &orgType, Permissions: []string{"view_organization"}})
	if err != nil {
		t.Fatal(err)
	}
	e.assignTeam(viewer.ID, tm, &keep.ID)
	e.assignTeam(viewer.ID, keepTeam, &o.ID)

	count := func(schema *query.Schema) int64 {
		var n int64
		var err error
		if schema == rbac.UserAssignmentSchema {
			n, err = e.rbac.CountUserAssignments(ctx, query.New(schema))
		} else {
			n, err = e.rbac.CountTeamAssignments(ctx, query.New(schema))
		}
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	// 刪除組織：組織上的指派、組織下的團隊（cascade）上的指派與團隊的指派都刪除。
	if err := e.ids.DeleteOrganization(ctx, o.ID); err != nil {
		t.Fatal(err)
	}
	if n := count(rbac.UserAssignmentSchema); n != 2 {
		t.Errorf("user assignments = %d, want 2", n)
	}
	if n := count(rbac.TeamAssignmentSchema); n != 0 {
		t.Errorf("team assignments = %d, want 0", n)
	}
	if err := e.ids.DeleteUser(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if n := count(rbac.UserAssignmentSchema); n != 1 {
		t.Errorf("user assignments after deleting user = %d, want 1", n)
	}
}

// rawRole 直接在資料庫建立角色，用於 API 不允許建立的角色（例如較新版本的 migration 加入的）。
func (e *env) rawRole(name string, contentType *string, perms ...string) int64 {
	e.t.Helper()
	var id int64
	err := e.pool.QueryRow(e.t.Context(), `WITH rd AS (
		INSERT INTO role_definitions (name, content_type) VALUES ($1, $2) RETURNING id
	), p AS (
		INSERT INTO role_definition_permissions SELECT rd.id, unnest($3::text[]) FROM rd
	) SELECT id FROM rd`, name, contentType, perms).Scan(&id)
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

// 資料庫中有這個版本不認得的資源類型時，回傳錯誤而不是 panic。
func TestUnknownContentTypeInDatabase(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	widget := "widget"
	id := e.rawRole("Widget Admin", &widget, "view_widget")
	u, o := e.user("u", false), e.org("o")
	tm := e.team("t", o)
	obj := int64(1)

	_, err := e.rbac.AssignUser(ctx, nil, id, u.ID, &obj)
	wantValidation(t, err, "role_definition", "Object with model=widget does not exist.")
	_, err = e.rbac.AssignTeam(ctx, nil, id, tm.ID, &obj)
	wantValidation(t, err, "role_definition", "Object with model=widget does not exist.")

	rd, err := e.rbac.GetRoleDefinition(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.rbac.UpdateRoleDefinition(ctx, nil, rd)
	wantValidation(t, err, "content_type", "Object with model=widget does not exist.")
	// 權限計算不受影響。
	if ok, err := e.rbac.Has(ctx, u, rbac.ViewOrganization, &rbac.Object{Type: rbac.TypeOrganization, ID: o.ID}); err != nil || ok {
		t.Errorf("Has = %v, %v", ok, err)
	}
}

// 團隊角色的限制同 DAB：組織角色只看 member_organization 與 member_team。
func TestTeamRoleRulesFollowDAB(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	org := rbac.TypeOrganization
	o := e.org("o")
	tm := e.team("t", o)

	manage := e.rawRole("Team Manager", &org, "view_organization", "view_team", "change_team")
	if _, err := e.rbac.AssignTeam(ctx, nil, manage, tm.ID, &o.ID); err != nil {
		t.Errorf("role without member_team: %v", err)
	}
	member := e.rawRole("Team Joiner", &org, "view_organization", "view_team", "member_team")
	_, err := e.rbac.AssignTeam(ctx, nil, member, tm.ID, &o.ID)
	wantValidation(t, err, "", "Assigning organization permissions that manage other teams is not allowed")

	missing := int64(999999)
	_, err = e.rbac.AssignTeam(ctx, nil, missing, tm.ID, &o.ID)
	wantValidation(t, err, "role_definition", `Invalid pk "999999" - object does not exist.`)
	_, err = e.rbac.AssignTeam(ctx, nil, manage, missing, &o.ID)
	wantValidation(t, err, "team", `Invalid pk "999999" - object does not exist.`)
}

func TestUpdateRoleDefinitionValidation(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	org := rbac.TypeOrganization
	o := e.org("o")
	tm := e.team("t", o)
	rd, err := e.rbac.CreateRoleDefinition(ctx, nil, rbac.RoleDefinition{Name: "Org Viewer", ContentType: &org, Permissions: []string{"view_organization"}})
	if err != nil {
		t.Fatal(err)
	}

	bad := rd
	bad.Permissions = []string{"change_organization"}
	_, err = e.rbac.UpdateRoleDefinition(ctx, nil, bad)
	wantValidation(t, err, "permissions", "Permissions for model organization needs to include view, got: change_organization")
	bad = rd
	bad.Name = ""
	_, err = e.rbac.UpdateRoleDefinition(ctx, nil, bad)
	wantValidation(t, err, "name", "This field may not be blank.")
	if _, err := e.rbac.CreateRoleDefinition(ctx, nil, rbac.RoleDefinition{Name: "Other", ContentType: &org, Permissions: []string{"view_organization"}}); err != nil {
		t.Fatal(err)
	}
	bad = rd
	bad.Name = "Other"
	_, err = e.rbac.UpdateRoleDefinition(ctx, nil, bad)
	wantValidation(t, err, "name", "Role definition with this name already exists.")
	missing := int64(999999)
	if _, err := e.rbac.UpdateRoleDefinition(ctx, &missing, rd); !errors.Is(err, core.ErrUnknownActor) {
		t.Errorf("unknown actor err = %v", err)
	}

	// 已經指派給團隊的角色，修改後也要符合團隊的限制。
	e.assignTeam(rd.ID, tm, &o.ID)
	bad = rd
	bad.Permissions = []string{"view_organization", "member_organization"}
	_, err = e.rbac.UpdateRoleDefinition(ctx, nil, bad)
	wantValidation(t, err, "", "Assigning organization member permission to teams is not allowed")
	if got, _ := e.rbac.GetRoleDefinition(ctx, rd.ID); !reflect.DeepEqual(got.Permissions, []string{"view_organization"}) {
		t.Errorf("permissions after rejected update = %v", got.Permissions)
	}
	ok := rd
	ok.Permissions = []string{"view_organization", "change_organization"}
	if _, err := e.rbac.UpdateRoleDefinition(ctx, nil, ok); err != nil {
		t.Errorf("update within team rules: %v", err)
	}
	// 取消團隊的指派後就可以加入 member_organization。
	if err := e.rbac.UnassignTeam(ctx, rd.ID, tm.ID, &o.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.rbac.UpdateRoleDefinition(ctx, nil, bad); err != nil {
		t.Errorf("update without team assignments: %v", err)
	}
}
