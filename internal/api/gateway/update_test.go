package gateway_test

import (
	"net/http"
	"testing"

	"github.com/elleryq/playcue/internal/core/rbac"
)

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
