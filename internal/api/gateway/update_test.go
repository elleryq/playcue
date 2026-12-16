package gateway_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/elleryq/playcue/internal/api/apitest"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
)

// 組織與團隊的修改在交易中鎖住後重新讀取（#70）：請求等鎖的期間，其他交易以 sql 修改並 commit。
// sql 的 $1 是 arg 回傳的 id。
func TestObjectUpdateUnderLock(t *testing.T) {
	type env struct {
		*apitest.Env
		team identity.Team
	}
	orgA := func(e env) int64 { return e.OrgA.ID }
	teamID := func(e env) int64 { return e.team.ID }
	admin := func(e env) int64 { return e.AdminA.ID }
	const (
		setMaxHosts = "UPDATE organizations SET max_hosts = 7 WHERE id = $1"
		moveTeam    = "UPDATE teams SET organization_id = (SELECT id FROM organizations WHERE name = 'B') WHERE id = $1"
		loseAdmin   = "DELETE FROM role_user_assignments WHERE user_id = $1"
		lockAdmin   = "SELECT 1 FROM users WHERE id = $1 FOR UPDATE"
	)
	for _, c := range []struct {
		name, lock, sql string
		arg             func(e env) int64
		super           bool
		team            bool // 修改團隊，否則修改組織 A
		method          string
		body            func(e env) map[string]any
		status          int
		contains        string // 回應要包含的內容
		maxHosts        int32
		description     string // 修改之後的 description
		org             string // 修改之後團隊所屬的組織
	}{
		{
			name: "organization keeps max_hosts", sql: setMaxHosts, arg: orgA, method: http.MethodPatch,
			body: describe[env], status: http.StatusOK, maxHosts: 7, description: "new",
		},
		{
			name: "organization actor loses admin", lock: lockAdmin, sql: loseAdmin, arg: admin, method: http.MethodPatch,
			body: describe[env], status: http.StatusForbidden,
		},
		{
			name: "organization deleted", sql: "DELETE FROM organizations WHERE id = $1", arg: orgA, method: http.MethodPatch,
			body: describe[env], status: http.StatusNotFound,
		},
		{
			name: "team keeps organization", sql: moveTeam, arg: teamID, super: true, team: true, method: http.MethodPatch,
			body: describe[env], status: http.StatusOK, description: "new", org: "B",
		},
		{
			name: "team moved out of reach", sql: moveTeam, arg: teamID, team: true, method: http.MethodPatch,
			body: describe[env], status: http.StatusForbidden, org: "B",
		},
		{
			name: "team actor loses admin", lock: lockAdmin, sql: loseAdmin, arg: admin, team: true, method: http.MethodPatch,
			body: describe[env], status: http.StatusForbidden, org: "A",
		},
		{
			name: "team deleted", sql: "DELETE FROM teams WHERE id = $1", arg: teamID, team: true, method: http.MethodPatch,
			body: describe[env], status: http.StatusNotFound,
		},
		{
			// 請求中的組織就是團隊所屬的組織：團隊一起被刪除，是 404 而不是欄位錯誤。
			name: "team deleted with its organization", sql: "DELETE FROM organizations WHERE id = $1", arg: orgA, super: true, team: true,
			method: http.MethodPut, status: http.StatusNotFound,
			body: func(e env) map[string]any { return map[string]any{"name": "T", "organization": e.OrgA.ID} },
		},
		{
			name: "target organization deleted", sql: "DELETE FROM organizations WHERE id = $1",
			arg: func(e env) int64 { return e.OrgB.ID }, super: true, team: true, method: http.MethodPatch,
			body:   func(e env) map[string]any { return map[string]any{"organization": e.OrgB.ID} },
			status: http.StatusBadRequest, contains: "object does not exist.", org: "A",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := t.Context()
			e := env{Env: apitest.New(t)}
			e.team = e.Team("T", e.OrgA)
			tx, err := e.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }() // commit 之後沒有作用
			for _, sql := range []string{c.lock, c.sql} {
				if sql == "" {
					continue
				}
				if _, err := tx.Exec(ctx, sql, c.arg(e)); err != nil {
					t.Fatal(err)
				}
			}
			user, path := &e.AdminA, v1+"organizations/"+id(e.OrgA.ID)+"/"
			if c.super {
				user = &e.Super
			}
			if c.team {
				path = v1 + "teams/" + id(e.team.ID) + "/"
			}
			done := e.Async(user, c.method, path, c.body(e))
			e.WaitForLockWaiters(1)
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			rec := e.Await(done)
			want(t, rec, c.status)
			if !strings.Contains(rec.Body.String(), c.contains) {
				t.Errorf("body = %s, want %q", rec.Body, c.contains)
			}
			if c.status == http.StatusNotFound {
				return
			}
			if c.team {
				tm, err := e.IDs.GetTeam(ctx, e.team.ID)
				if err != nil {
					t.Fatal(err)
				}
				org, err := e.IDs.GetOrganization(ctx, tm.OrganizationID)
				if err != nil {
					t.Fatal(err)
				}
				if tm.Name != "T" || tm.Description != c.description || org.Name != c.org {
					t.Errorf("team = %+v in %s, want description %q in %s", tm, org.Name, c.description, c.org)
				}
				return
			}
			o, err := e.IDs.GetOrganization(ctx, e.OrgA.ID)
			if err != nil {
				t.Fatal(err)
			}
			if o.Name != "A" || o.Description != c.description || o.MaxHosts != c.maxHosts {
				t.Errorf("organization = %+v, want description %q, max_hosts %d", o, c.description, c.maxHosts)
			}
		})
	}
}

// describe 是只修改 description 的請求。
func describe[E any](E) map[string]any { return map[string]any{"description": "new"} }

// 修改團隊時同時刪除它的組織：刪除的請求鎖住組織後等待團隊，修改的請求也要先鎖組織，不能 deadlock。
func TestTeamUpdateWhileDeletingOrganization(t *testing.T) {
	e := newEnv(t)
	tm := e.Team("T", e.OrgA)
	tx, err := e.Pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }() // commit 之後沒有作用
	if _, err := tx.Exec(t.Context(), "SELECT 1 FROM teams WHERE id = $1 FOR UPDATE", tm.ID); err != nil {
		t.Fatal(err)
	}
	del := e.Async(&e.Super, http.MethodDelete, v1+"organizations/"+id(e.OrgA.ID)+"/", nil)
	e.WaitForLockWaiters(1)
	update := e.Async(&e.Super, http.MethodPut, v1+"teams/"+id(tm.ID)+"/", obj{"name": "T2", "organization": e.OrgA.ID})
	e.WaitForLockWaiters(2)
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	want(t, e.Await(del), http.StatusNoContent)
	want(t, e.Await(update), http.StatusNotFound)
}

// 加入隊員時同時修改團隊的名稱：改名者就是 actor，兩個請求都要成功（鎖的順序，ADR 0031）。
func TestTeamAssociateWhileRenaming(t *testing.T) {
	e := newEnv(t)
	tm, u := e.Team("T", e.OrgA), e.User("u", false)
	e.Assign(rbac.OrganizationMember, u, &e.OrgA.ID)
	path := v1 + "teams/" + id(tm.ID) + "/"
	release := e.LockUsers(u.ID)
	associate := e.Async(&e.AdminA, http.MethodPost, path+"users/associate/", instances(u.ID))
	e.WaitForLockWaiters(1)
	rename := e.Async(&e.AdminA, http.MethodPatch, path, obj{"name": "T2"})
	e.WaitForLockWaiters(2)
	release()
	want(t, e.Await(associate), http.StatusNoContent)
	want(t, e.Await(rename), http.StatusOK)
}
