package rbac_test

import (
	"reflect"
	"slices"
	"testing"

	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

// world 是權限計算的測試情境：
//
//	組織 A：團隊 A1、A2；組織 B：團隊 B1
//	super      superuser
//	auditor    Platform Auditor
//	adminA     Organization Admin（A）
//	memberA    Organization Member（A）
//	inA1       Team Member（A1）
//	adminA2    Team Admin（A2）
//	inB1       Team Member（B1）；B1 有自訂角色 Org Viewer（view_organization）在 A 上
//	adminB     Organization Admin（B），因此是 B1 的成員，也繼承 B1 的角色
//	outsider   沒有任何角色
type world struct {
	*env
	a, b                identity.Organization
	a1, a2, b1          identity.Team
	super, auditor      identity.User
	adminA, memberA     identity.User
	inA1, adminA2, inB1 identity.User
	adminB, outsider    identity.User
	orgViewerRoleDefID  int64
}

func newWorld(t *testing.T) *world {
	e := newEnv(t)
	w := &world{env: e}
	w.a, w.b = e.org("A"), e.org("B")
	w.a1, w.a2, w.b1 = e.team("A1", w.a), e.team("A2", w.a), e.team("B1", w.b)
	w.super, w.auditor = e.user("super", true), e.user("auditor", false)
	w.adminA, w.memberA = e.user("adminA", false), e.user("memberA", false)
	w.inA1, w.adminA2, w.inB1 = e.user("inA1", false), e.user("adminA2", false), e.user("inB1", false)
	w.adminB, w.outsider = e.user("adminB", false), e.user("outsider", false)

	e.assignUser("Platform Auditor", w.auditor, nil)
	e.assignUser("Organization Admin", w.adminA, &w.a.ID)
	e.assignUser("Organization Member", w.memberA, &w.a.ID)
	e.assignUser("Team Member", w.inA1, &w.a1.ID)
	e.assignUser("Team Admin", w.adminA2, &w.a2.ID)
	e.assignUser("Team Member", w.inB1, &w.b1.ID)
	e.assignUser("Organization Admin", w.adminB, &w.b.ID)
	org := rbac.TypeOrganization
	viewer, err := e.rbac.CreateRoleDefinition(t.Context(), nil, rbac.RoleDefinition{
		Name: "Org Viewer", ContentType: &org, Permissions: []string{rbac.ViewOrganization},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.assignTeam(viewer.ID, w.b1, &w.a.ID)
	w.orgViewerRoleDefID = viewer.ID
	return w
}

func (w *world) has(u identity.User, perm string, obj *rbac.Object) bool {
	w.t.Helper()
	ok, err := w.rbac.Has(w.t.Context(), u, perm, obj)
	if err != nil {
		w.t.Fatal(err)
	}
	return ok
}

func org(o identity.Organization) *rbac.Object {
	return &rbac.Object{Type: rbac.TypeOrganization, ID: o.ID}
}
func team(tm identity.Team) *rbac.Object { return &rbac.Object{Type: rbac.TypeTeam, ID: tm.ID} }

func TestHas(t *testing.T) {
	w := newWorld(t)
	tests := []struct {
		perm string
		obj  *rbac.Object
		yes  []identity.User
	}{
		// 組織 A：組織管理員、成員、auditor、透過團隊 B1 繼承 Org Viewer 的 inB1 與 adminB。
		{rbac.ViewOrganization, org(w.a), []identity.User{w.super, w.auditor, w.adminA, w.memberA, w.inB1, w.adminB}},
		{rbac.ChangeOrganization, org(w.a), []identity.User{w.super, w.adminA}},
		{"delete_organization", org(w.b), []identity.User{w.super, w.adminB}},
		{rbac.MemberOrganization, org(w.a), []identity.User{w.super, w.adminA, w.memberA}},
		// 團隊 A1：組織的角色涵蓋組織下的團隊（Organization Member 含 view_team）。
		{rbac.ViewTeam, team(w.a1), []identity.User{w.super, w.auditor, w.adminA, w.memberA, w.inA1}},
		{"change_team", team(w.a1), []identity.User{w.super, w.adminA}},
		{"change_team", team(w.a2), []identity.User{w.super, w.adminA, w.adminA2}},
		{rbac.MemberTeam, team(w.b1), []identity.User{w.super, w.inB1, w.adminB}},
		// add_team 檢查組織；add_organization 只看全域。
		{"add_team", org(w.a), []identity.User{w.super, w.adminA}},
		{"add_organization", nil, []identity.User{w.super}},
	}
	everyone := []identity.User{w.super, w.auditor, w.adminA, w.memberA, w.inA1, w.adminA2, w.inB1, w.adminB, w.outsider}
	for _, tt := range tests {
		for _, u := range everyone {
			want := slices.ContainsFunc(tt.yes, func(y identity.User) bool { return y.ID == u.ID })
			if got := w.has(u, tt.perm, tt.obj); got != want {
				t.Errorf("Has(%s, %s, %v) = %t, want %t", u.Username, tt.perm, tt.obj, got, want)
			}
		}
	}

	ctx := t.Context()
	if ok, err := w.rbac.HasGlobal(ctx, w.auditor, rbac.ViewTeam); err != nil || !ok {
		t.Errorf("auditor HasGlobal(view_team) = %t, %v", ok, err)
	}
	if ok, _ := w.rbac.HasGlobal(ctx, w.adminA, rbac.ViewTeam); ok {
		t.Error("org admin has global view_team")
	}
	for u, want := range map[*identity.User]bool{&w.adminA: true, &w.memberA: false, &w.super: true} {
		if ok, err := w.rbac.HasAnywhere(ctx, *u, "add_team"); err != nil || ok != want {
			t.Errorf("HasAnywhere(%s, add_team) = %t, %v", u.Username, ok, err)
		}
	}

	// 團隊的角色被取消後，成員立即失去繼承的權限。
	if err := w.rbac.UnassignTeam(ctx, nil, w.orgViewerRoleDefID, w.b1.ID, &w.a.ID); err != nil {
		t.Fatal(err)
	}
	if w.has(w.inB1, rbac.ViewOrganization, org(w.a)) {
		t.Error("team member still has the team's role after unassign")
	}
}

func (w *world) names(cond query.Cond, schema *query.Schema) []string {
	w.t.Helper()
	ctx := w.t.Context()
	q := query.New(schema)
	if cond != nil {
		q.And(cond)
	}
	var names []string
	switch schema {
	case identity.OrganizationSchema:
		items, err := w.ids.ListOrganizations(ctx, q, -1, 0)
		if err != nil {
			w.t.Fatal(err)
		}
		for _, o := range items {
			names = append(names, o.Name)
		}
	case identity.TeamSchema:
		items, err := w.ids.ListTeams(ctx, q, -1, 0)
		if err != nil {
			w.t.Fatal(err)
		}
		for _, tm := range items {
			names = append(names, tm.Name)
		}
	case identity.UserSchema:
		items, err := w.ids.ListUsers(ctx, q, -1, 0)
		if err != nil {
			w.t.Fatal(err)
		}
		for _, u := range items {
			names = append(names, u.Username)
		}
	}
	slices.Sort(names)
	return names
}

func TestVisible(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	visible := func(u identity.User, perm string, schema *query.Schema) []string {
		t.Helper()
		c, err := w.rbac.Visible(ctx, u, perm)
		if err != nil {
			t.Fatal(err)
		}
		return w.names(c, schema)
	}
	tests := []struct {
		u           identity.User
		orgs, teams []string
		noCondition bool
	}{
		{w.super, []string{"A", "B"}, []string{"A1", "A2", "B1"}, true},
		{w.auditor, []string{"A", "B"}, []string{"A1", "A2", "B1"}, true},
		{w.adminA, []string{"A"}, []string{"A1", "A2"}, false},
		{w.memberA, []string{"A"}, []string{"A1", "A2"}, false},
		{w.inA1, nil, []string{"A1"}, false},
		{w.adminA2, nil, []string{"A2"}, false},
		{w.inB1, []string{"A"}, []string{"B1"}, false},
		{w.adminB, []string{"A", "B"}, []string{"B1"}, false},
		{w.outsider, nil, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.u.Username, func(t *testing.T) {
			if got := visible(tt.u, rbac.ViewOrganization, identity.OrganizationSchema); !slices.Equal(got, tt.orgs) {
				t.Errorf("organizations = %v, want %v", got, tt.orgs)
			}
			if got := visible(tt.u, rbac.ViewTeam, identity.TeamSchema); !slices.Equal(got, tt.teams) {
				t.Errorf("teams = %v, want %v", got, tt.teams)
			}
			c, err := w.rbac.Visible(ctx, tt.u, rbac.ViewTeam)
			if err != nil || (c == nil) != tt.noCondition {
				t.Errorf("Visible condition = %v, %v", c, err)
			}
		})
	}
}

func TestVisibleUsersAndTeams(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	users := func(u identity.User) []string {
		t.Helper()
		c, err := w.rbac.VisibleUsers(ctx, u)
		if err != nil {
			t.Fatal(err)
		}
		return w.names(c, identity.UserSchema)
	}
	teams := func(u identity.User) []string {
		t.Helper()
		c, err := w.rbac.VisibleTeams(ctx, u)
		if err != nil {
			t.Fatal(err)
		}
		return w.names(c, identity.TeamSchema)
	}
	all := []string{"adminA", "adminA2", "adminB", "auditor", "inA1", "inB1", "memberA", "outsider", "super"}
	allTeams := []string{"A1", "A2", "B1"}

	// superuser、auditor 與組織管理員（ORG_ADMINS_CAN_SEE_ALL_USERS 預設 true）看得到所有使用者與團隊。
	for _, u := range []identity.User{w.super, w.auditor, w.adminA, w.adminB} {
		if got := users(u); !slices.Equal(got, all) {
			t.Errorf("users visible to %s = %v", u.Username, got)
		}
		if got := teams(u); !slices.Equal(got, allTeams) {
			t.Errorf("teams visible to %s = %v", u.Username, got)
		}
	}
	// 組織成員：看得到的組織（A）的成員（adminA、memberA）、superuser 與自己。
	if got := users(w.memberA); !slices.Equal(got, []string{"adminA", "memberA", "super"}) {
		t.Errorf("users visible to memberA = %v", got)
	}
	// inB1 透過團隊看得到組織 A，所以看得到 A 的成員。
	if got := users(w.inB1); !slices.Equal(got, []string{"adminA", "inB1", "memberA", "super"}) {
		t.Errorf("users visible to inB1 = %v", got)
	}
	if got := users(w.outsider); !slices.Equal(got, []string{"outsider", "super"}) {
		t.Errorf("users visible to outsider = %v", got)
	}
	if got := teams(w.memberA); !slices.Equal(got, []string{"A1", "A2"}) {
		t.Errorf("teams visible to memberA = %v", got)
	}

	// ORG_ADMINS_CAN_SEE_ALL_USERS 為 false 時，組織管理員只看得到自己組織的成員與團隊。
	w.setting("ORG_ADMINS_CAN_SEE_ALL_USERS", false)
	if got := users(w.adminA); !slices.Equal(got, []string{"adminA", "memberA", "super"}) {
		t.Errorf("users visible to adminA = %v", got)
	}
	if got := teams(w.adminA); !slices.Equal(got, []string{"A1", "A2"}) {
		t.Errorf("teams visible to adminA = %v", got)
	}
	if got := users(w.auditor); !slices.Equal(got, all) {
		t.Errorf("users visible to auditor = %v", got)
	}
}

func TestCanChangeUser(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	can := func(actor, target identity.User) bool {
		t.Helper()
		ok, err := w.rbac.CanChangeUser(ctx, actor, target)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	tests := []struct {
		actor, target identity.User
		want          bool
	}{
		{w.super, w.memberA, true},
		{w.super, w.super, true},
		{w.adminA, w.super, false},    // 不能修改 superuser
		{w.adminA, w.memberA, true},   // memberA 只屬於 A
		{w.adminA, w.adminA, true},    // 自己
		{w.adminA, w.outsider, false}, // 不屬於任何組織
		{w.adminA, w.inA1, false},     // 團隊成員不是組織成員
		{w.adminB, w.memberA, false},
		{w.memberA, w.adminA, false},
		{w.auditor, w.memberA, false}, // auditor 只有 view
	}
	for _, tt := range tests {
		if got := can(tt.actor, tt.target); got != tt.want {
			t.Errorf("CanChangeUser(%s, %s) = %t, want %t", tt.actor.Username, tt.target.Username, got, tt.want)
		}
	}
	// actor 的管理範圍要涵蓋 target 所有的權限（比 DAB 嚴格，ADR 0026）。
	escalate := func(name string, assign func(u identity.User)) {
		t.Helper()
		u := w.user(name, false)
		w.assignUser("Organization Member", u, &w.a.ID)
		if !can(w.adminA, u) {
			t.Fatalf("%s: adminA cannot change a plain member of A", name)
		}
		assign(u)
		if can(w.adminA, u) {
			t.Errorf("%s: adminA can change a user with permissions outside A", name)
		}
		if !can(w.super, u) {
			t.Errorf("%s: superuser cannot change the user", name)
		}
	}
	escalate("globalRole", func(u identity.User) { w.assignUser("Platform Auditor", u, nil) })
	escalate("teamAdminB1", func(u identity.User) { w.assignUser("Team Admin", u, &w.b1.ID) })
	escalate("viaTeamB1", func(u identity.User) { w.assignUser("Team Member", u, &w.b1.ID) })
	// 團隊的角色也算：c 是 B1 的成員、B1 在 A 上有 Org Viewer；只管理 B1 不夠。
	c := w.user("teamRoleOnA", false)
	w.assignUser("Organization Member", c, &w.b.ID)
	w.assignUser("Team Member", c, &w.b1.ID)
	if can(w.adminB, c) {
		t.Error("adminB can change a user whose team has a role on A")
	}
	// 管理範圍內的團隊角色不影響。
	d := w.user("teamAdminA2", false)
	w.assignUser("Organization Member", d, &w.a.ID)
	w.assignUser("Team Admin", d, &w.a2.ID)
	if !can(w.adminA, d) {
		t.Error("adminA cannot change a member of A who is admin of A2")
	}
	// auditor 自己仍可以修改自己。
	if !can(w.auditor, w.auditor) {
		t.Error("auditor cannot change self")
	}

	// actor 的權限來自團隊：viaTeam 是 A 的成員，change_organization 來自 TC（組織 C，在 A 上有
	// Org Changer）。團隊不能有 member_organization，所以成員資格是直接指派的。
	viaTeam, tc := w.user("viaTeamAdmin", false), w.team("TC", w.org("C"))
	w.assignUser("Organization Member", viaTeam, &w.a.ID)
	if can(viaTeam, w.memberA) {
		t.Fatal("a plain member of A can change memberA")
	}
	w.assignTeam(w.customRole("Org Changer", rbac.ViewOrganization, rbac.ChangeOrganization).ID, tc, &w.a.ID)
	w.assignUser("Team Member", viaTeam, &tc.ID)
	if !can(viaTeam, w.memberA) {
		t.Error("a team-granted admin of A cannot change memberA")
	}
	if can(viaTeam, w.inB1) {
		t.Error("a team-granted admin of A can change inB1")
	}

	// 自訂角色：只能修改權限不超過自己的使用者。Org Editor 有 change_organization，但沒有
	// delete_organization 與團隊的權限：不能修改 Organization Admin，也不能修改有 view_team 的
	// Organization Member，只能修改權限在 Org Editor 之內的使用者。
	o := rbac.TypeOrganization
	for name, perms := range map[string][]string{
		"Org Editor": {rbac.ViewOrganization, rbac.ChangeOrganization, rbac.MemberOrganization},
		"Org Basic":  {rbac.ViewOrganization, rbac.MemberOrganization},
	} {
		if _, err := w.rbac.CreateRoleDefinition(ctx, nil, rbac.RoleDefinition{Name: name, ContentType: &o, Permissions: perms}); err != nil {
			t.Fatal(err)
		}
	}
	editor, basic := w.user("editor", false), w.user("basic", false)
	w.assignUser("Org Editor", editor, &w.a.ID)
	w.assignUser("Org Basic", basic, &w.a.ID)
	if !can(editor, basic) {
		t.Error("Org Editor cannot change a user whose permissions it holds")
	}
	if can(editor, w.adminA) || can(editor, w.memberA) {
		t.Error("Org Editor can change a user with permissions it does not hold")
	}
	if !can(w.adminA, editor) {
		t.Error("Organization Admin cannot change an Org Editor")
	}

	// 經由父物件取得的 permission：組織層級的角色要包含 target 在團隊上的每個 permission。
	// 自訂角色不能含團隊的 permission，直接在資料庫建立。
	teamMember := w.user("teamMember", false)
	w.assignUser("Org Basic", teamMember, &w.a.ID)
	w.assignUser("Team Member", teamMember, &w.a1.ID)
	base := []string{rbac.ViewOrganization, rbac.ChangeOrganization, rbac.MemberOrganization, rbac.ChangeTeam, rbac.ViewTeam}
	w.rawRole("Org Team Editor", &o, base...)
	w.rawRole("Org Team Manager", &o, append(base, rbac.MemberTeam)...)
	teamEditor, teamManager := w.user("teamEditor", false), w.user("teamManager", false)
	w.assignUser("Org Team Editor", teamEditor, &w.a.ID)
	w.assignUser("Org Team Manager", teamManager, &w.a.ID)
	if can(teamEditor, teamMember) {
		t.Error("a role without member_team on the parent can change a Team Member")
	}
	if !can(teamManager, teamMember) {
		t.Error("a role with every team permission on the parent cannot change a Team Member")
	}

	// 屬於多個組織時，要能管理每一個組織。
	w.assignUser("Organization Member", w.memberA, &w.b.ID)
	if can(w.adminA, w.memberA) {
		t.Error("adminA can change a user who is also a member of B")
	}
	w.assignUser("Organization Admin", w.adminA, &w.b.ID)
	if !can(w.adminA, w.memberA) {
		t.Error("adminA cannot change a member of A and B after becoming admin of both")
	}

	// MANAGE_ORGANIZATION_AUTH 為 false 時只有 superuser 可以修改（包括自己）。
	w.setting("MANAGE_ORGANIZATION_AUTH", false)
	if can(w.adminA, w.memberA) || can(w.memberA, w.memberA) || !can(w.super, w.memberA) {
		t.Error("MANAGE_ORGANIZATION_AUTH=false not honored")
	}
	if ok, _ := w.rbac.CanAddUser(ctx, w.adminA); ok {
		t.Error("CanAddUser with MANAGE_ORGANIZATION_AUTH=false")
	}
	for u, want := range map[*identity.User]bool{&w.super: true, &w.adminA: false} {
		if ok, err := w.rbac.CanManageTeams(ctx, *u); err != nil || ok != want {
			t.Errorf("CanManageTeams(%s) with MANAGE_ORGANIZATION_AUTH=false = %t, %v", u.Username, ok, err)
		}
	}
	w.setting("MANAGE_ORGANIZATION_AUTH", true)
	for u, want := range map[*identity.User]bool{&w.super: true, &w.adminA: true, &w.memberA: false, &w.auditor: false} {
		if ok, err := w.rbac.CanAddUser(ctx, *u); err != nil || ok != want {
			t.Errorf("CanAddUser(%s) = %t, %v", u.Username, ok, err)
		}
	}
}

// CanAdministerUser 同 CanChangeUser，但修改自己不算。
func TestCanAdministerUser(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	tests := []struct {
		actor, target identity.User
		want          bool
	}{
		{w.super, w.super, true},
		{w.adminA, w.memberA, true},
		{w.adminA, w.adminA, true}, // adminA 是 A 的成員（Organization Admin 含 member_organization），且管理 A
		{w.memberA, w.memberA, false},
		{w.outsider, w.outsider, false},
	}
	for _, tt := range tests {
		got, err := w.rbac.CanAdministerUser(ctx, tt.actor, tt.target)
		if err != nil {
			t.Fatal(err)
		}
		if got != tt.want {
			t.Errorf("CanAdministerUser(%s, %s) = %t, want %t", tt.actor.Username, tt.target.Username, got, tt.want)
		}
	}
}

func TestPlatformAuditors(t *testing.T) {
	w := newWorld(t)
	got, err := w.rbac.PlatformAuditors(t.Context(), []int64{w.super.ID, w.auditor.ID, w.memberA.ID})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, map[int64]bool{w.auditor.ID: true}) {
		t.Errorf("PlatformAuditors = %v", got)
	}
	if got, err := w.rbac.PlatformAuditors(t.Context(), nil); err != nil || len(got) != 0 {
		t.Errorf("empty = %v, %v", got, err)
	}
}

// WithTx 要先以 PinSettings 讀好設定：交易中不再以連線池讀取設定。
func TestWithTxRequiresPinnedSettings(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	tx, err := w.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	func() {
		defer func() {
			if recover() == nil {
				t.Error("WithTx without PinSettings did not panic")
			}
		}()
		w.rbac.WithTx(tx)
	}()
	pinned, err := w.rbac.PinSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// 讀好設定之後修改設定，不影響已讀好的 Service。
	w.setting("MANAGE_ORGANIZATION_AUTH", false)
	if ok, err := pinned.WithTx(tx).CanChangeUser(ctx, w.adminA, w.memberA); err != nil || !ok {
		t.Errorf("CanChangeUser in tx = %t, %v", ok, err)
	}
}

// 讀好設定的 Service 在交易中呼叫讀設定的公開方法都不會出錯（smoke test；設定一定都讀好，
// 見 policySetting）。以非 superuser 呼叫，才會走到讀設定的路徑。
func TestPinnedSettingsCoverAllReads(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	pinned, err := w.rbac.PinSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := w.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rb := pinned.WithTx(tx)
	member := w.role(rbac.OrganizationMember)
	checks := map[string]func() error{
		"CanChangeUser": func() error { _, err := rb.CanChangeUser(ctx, w.adminA, w.memberA); return err },
		"CanAdministerUser": func() error {
			_, err := rb.CanAdministerUser(ctx, w.adminA, w.memberA)
			return err
		},
		"CanManageTeams": func() error {
			_, err := rb.CanManageTeams(ctx, w.adminA)
			return err
		},
		"CanManageAssignment": func() error {
			_, err := rb.CanManageAssignment(ctx, w.adminA, member, &w.a.ID)
			return err
		},
		"CanAssignUser": func() error {
			_, err := rb.CanAssignUser(ctx, w.adminA, w.memberA, member, &w.a.ID)
			return err
		},
		"CanAddUser":   func() error { _, err := rb.CanAddUser(ctx, w.adminA); return err },
		"VisibleUsers": func() error { _, err := rb.VisibleUsers(ctx, w.memberA); return err },
		"VisibleTeams": func() error { _, err := rb.VisibleTeams(ctx, w.memberA); return err },
	}
	for name, check := range checks {
		if err := check(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestVisibleAssignments(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	users := func(u identity.User) []string {
		t.Helper()
		c, err := w.rbac.VisibleAssignments(ctx, u)
		if err != nil {
			t.Fatal(err)
		}
		q := query.New(rbac.UserAssignmentSchema)
		if c != nil {
			q.And(c)
		}
		items, err := w.rbac.ListUserAssignments(ctx, q, -1, 0)
		if err != nil {
			t.Fatal(err)
		}
		names := map[int64]string{}
		for _, x := range []identity.User{w.auditor, w.adminA, w.memberA, w.inA1, w.adminA2, w.inB1, w.adminB} {
			names[x.ID] = x.Username
		}
		out := make([]string, len(items))
		for i, a := range items {
			out[i] = names[a.UserID]
		}
		return out
	}
	all := []string{"auditor", "adminA", "memberA", "inA1", "adminA2", "inB1", "adminB"}
	for _, c := range []struct {
		u    identity.User
		want []string
	}{
		{w.super, all},
		{w.auditor, all}, // 有全域指派，也看得到全域指派
		{w.adminA, []string{"adminA", "memberA", "inA1", "adminA2"}},
		{w.memberA, []string{"adminA", "memberA", "inA1", "adminA2"}}, // Organization Member 有 view_team
		{w.inA1, []string{"inA1"}},
		{w.inB1, []string{"adminA", "memberA", "inB1"}}, // 團隊 B1 在 A 上有 view_organization
		{w.outsider, []string{}},
	} {
		if got := users(c.u); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s sees %v, want %v", c.u.Username, got, c.want)
		}
	}
}

func TestSlugs(t *testing.T) {
	if got := rbac.PermissionSlugs([]string{rbac.AddTeam, rbac.ViewTeam, rbac.ViewOrganization, rbac.ChangeOrganization}); !reflect.DeepEqual(got,
		[]string{"shared.change_organization", "shared.view_organization", "shared.add_team", "shared.view_team"}) {
		t.Errorf("PermissionSlugs = %v", got)
	}
	for _, ct := range rbac.ContentTypes() {
		if got, ok := rbac.ParseContentTypeSlug(rbac.ContentTypeSlug(ct)); !ok || got != ct {
			t.Errorf("content type %s -> %s, %v", ct, got, ok)
		}
		for _, p := range rbac.Permissions(ct) {
			if got, ok := rbac.ParsePermissionSlug(rbac.PermissionSlug(p)); !ok || got != p {
				t.Errorf("permission %s -> %s, %v", p, got, ok)
			}
		}
	}
	for _, s := range []string{"", "team", "awx.team", "shared.", "shared.host", "shared.team.x", ".team", "shared.team\x00"} {
		if _, ok := rbac.ParseContentTypeSlug(s); ok {
			t.Errorf("content type slug %q accepted", s)
		}
	}
	for _, s := range []string{"", "view_team", "awx.view_team", "shared.view_host", "shared.fly_team",
		"shared.", "shared.view", ".view_team", "shared.x.view_team", "shared.view_team\x00",
	} {
		if _, ok := rbac.ParsePermissionSlug(s); ok {
			t.Errorf("permission slug %q accepted", s)
		}
	}
}

// UserAccess 與分別呼叫 CanChangeUser、CanAdministerUser 的結果相同（#48）。設定關閉時也一樣。
func TestUserAccessMatches(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	// 權限來自團隊的 actor（actorPermissionsSQL 經過 memberTeamsSQL 的路徑）。
	viaTeam, tc := w.user("viaTeamAdmin", false), w.team("TC", w.org("C"))
	w.assignUser("Organization Member", viaTeam, &w.a.ID)
	w.assignTeam(w.customRole("Org Changer", rbac.ViewOrganization, rbac.ChangeOrganization).ID, tc, &w.a.ID)
	w.assignUser("Team Member", viaTeam, &tc.ID)
	users := []identity.User{w.super, w.auditor, w.adminA, w.memberA, w.inA1, w.adminA2, w.inB1, w.adminB, w.outsider, viaTeam}
	check := func(rb *rbac.Service) {
		t.Helper()
		for _, actor := range users {
			for _, target := range users {
				change, err := rb.CanChangeUser(ctx, actor, target)
				if err != nil {
					t.Fatal(err)
				}
				admin, err := rb.CanAdministerUser(ctx, actor, target)
				if err != nil {
					t.Fatal(err)
				}
				got, err := rb.UserAccess(ctx, actor, target, true)
				if err != nil {
					t.Fatal(err)
				}
				if got != (rbac.UserAccess{Change: change, Administer: admin}) {
					t.Errorf("UserAccess(%s, %s) = %+v, want change=%t administer=%t", actor.Username, target.Username, got, change, admin)
				}
				// 不需要 Administer 時，Change 不變，修改自己時 Administer 為 false。
				got, err = rb.UserAccess(ctx, actor, target, false)
				if err != nil {
					t.Fatal(err)
				}
				if got.Change != change || actor.ID == target.ID && !actor.IsSuperuser && got.Administer {
					t.Errorf("UserAccess(%s, %s, false) = %+v, want change=%t", actor.Username, target.Username, got, change)
				}
			}
		}
	}
	check(w.rbac)

	// 不以被測的函式為基準的期望值。
	for _, c := range []struct {
		actor, target identity.User
		want          rbac.UserAccess
	}{
		{w.super, w.memberA, rbac.UserAccess{Change: true, Administer: true}},
		{w.adminA, w.memberA, rbac.UserAccess{Change: true, Administer: true}},
		{viaTeam, w.memberA, rbac.UserAccess{Change: true, Administer: true}},
		{viaTeam, w.inB1, rbac.UserAccess{}},
		{w.adminA, w.adminA, rbac.UserAccess{Change: true, Administer: true}}, // 自己也在管理範圍內
		{w.memberA, w.memberA, rbac.UserAccess{Change: true}},
		{w.adminB, w.memberA, rbac.UserAccess{}},
		{w.adminA, w.super, rbac.UserAccess{}},
	} {
		if got, err := w.rbac.UserAccess(ctx, c.actor, c.target, true); err != nil || got != c.want {
			t.Errorf("UserAccess(%s, %s) = %+v, %v, want %+v", c.actor.Username, c.target.Username, got, err, c.want)
		}
	}

	w.setting("MANAGE_ORGANIZATION_AUTH", false)
	check(w.rbac)
}
