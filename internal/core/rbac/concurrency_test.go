package rbac_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// 同時建立相同的指派時，結果是同一筆。
func TestConcurrentAssign(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	o := e.org("o")
	u := e.user("u", false)
	member, auditor := e.role("Organization Member"), e.role("Platform Auditor")

	for _, c := range []struct {
		role int64
		obj  *int64
	}{{member.ID, &o.ID}, {auditor.ID, nil}} {
		const n = 8
		ids := make([]int64, n)
		errs := make([]error, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() {
				a, err := e.rbac.AssignUser(ctx, nil, c.role, u.ID, c.obj)
				ids[i], errs[i] = a.ID, err
			})
		}
		wg.Wait()
		for i := range n {
			if errs[i] != nil || ids[i] != ids[0] {
				t.Errorf("role %d: assign %d = %d, %v; want %d", c.role, i, ids[i], errs[i], ids[0])
			}
		}
	}
	if n, err := e.rbac.CountUserAssignments(ctx, query.New(rbac.UserAssignmentSchema)); err != nil || n != 2 {
		t.Errorf("assignments = %d, %v; want 2", n, err)
	}
}

// SetPlatformAuditor 重複或同時呼叫時都成功，結果是一筆或沒有指派。
func TestSetPlatformAuditor(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	u := e.user("u", false)
	for _, on := range []bool{true, true, false, false, true, false} {
		const n = 8
		errs := make([]error, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() { errs[i] = e.rbac.SetPlatformAuditor(ctx, nil, u.ID, on) })
		}
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Errorf("on=%t: %v", on, err)
		}
		var want int64
		if on {
			want = 1
		}
		if n, err := e.rbac.CountUserAssignments(ctx, query.New(rbac.UserAssignmentSchema)); err != nil || n != want {
			t.Errorf("on=%t: assignments = %d, %v; want %d", on, n, err, want)
		}
	}
}

// 指派與刪除物件同時進行時，不會留下指向已刪除物件的指派。
func TestAssignWhileDeletingObject(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	u := e.user("u", false)
	member := e.role("Organization Member")
	for range 20 {
		o := e.org("o")
		var assignErr, deleteErr error
		var wg sync.WaitGroup
		wg.Go(func() { _, assignErr = e.rbac.AssignUser(ctx, nil, member.ID, u.ID, &o.ID) })
		wg.Go(func() { deleteErr = e.ids.DeleteOrganization(ctx, nil, o.ID) })
		wg.Wait()
		if deleteErr != nil {
			t.Fatal(deleteErr)
		}
		if assignErr != nil {
			wantValidation(t, assignErr, "object_id", `Invalid pk "`+itoa(o.ID)+`" - object does not exist.`)
		}
		var n int
		if err := e.pool.QueryRow(ctx, "SELECT count(*) FROM role_user_assignments WHERE content_type = 'organization' AND object_id = $1", o.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("assignments on deleted organization %d = %d", o.ID, n)
		}
	}
}

// 指派給團隊與修改角色同時進行時，結果仍符合團隊的限制。
func TestAssignTeamWhileUpdatingRole(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	org := rbac.TypeOrganization
	o := e.org("o")
	tm := e.team("t", o)
	for i := range 20 {
		rd, err := e.rbac.CreateRoleDefinition(ctx, nil, rbac.RoleDefinition{Name: "r" + itoa(int64(i)), ContentType: &org, Permissions: []string{"view_organization"}})
		if err != nil {
			t.Fatal(err)
		}
		next := rd
		next.Permissions = []string{"view_organization", "member_organization"}
		var wg sync.WaitGroup
		wg.Go(func() { _, _ = e.rbac.AssignTeam(ctx, nil, rd.ID, tm.ID, &o.ID) })
		wg.Go(func() { _, _ = e.rbac.UpdateRoleDefinition(ctx, nil, next) })
		wg.Wait()

		got, err := e.rbac.GetRoleDefinition(ctx, rd.ID)
		if err != nil {
			t.Fatal(err)
		}
		q := query.New(rbac.TeamAssignmentSchema)
		q.And(rbac.TeamAssignmentSchema.Eq("role_definition", rd.ID))
		n, err := e.rbac.CountTeamAssignments(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		if n > 0 && got.HasPermission(rbac.MemberOrganization) {
			t.Fatalf("role %s has member_organization and %d team assignments", got.Name, n)
		}
	}
}

// revokingConn 在第一次讀取既有的指派之前，從另一個連線把它撤銷，重現衝突之後、讀取之前被同時撤銷的情況。
type revokingConn struct {
	*pgxpool.Pool
	revoked bool
}

func (c *revokingConn) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := c.Pool.Begin(ctx)
	return &revokingTx{Tx: tx, conn: c}, err
}

type revokingTx struct {
	pgx.Tx
	conn *revokingConn
}

func (t *revokingTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if !t.conn.revoked && strings.HasPrefix(sql, "SELECT role_user_assignments.id") {
		t.conn.revoked = true
		if _, err := t.conn.Exec(ctx, "DELETE FROM role_user_assignments"); err != nil {
			return nil, err
		}
	}
	return t.Tx.Query(ctx, sql, args...)
}

func TestAssignWhileRevoked(t *testing.T) {
	e := newEnv(t)
	u, o := e.user("u", false), e.org("O")
	for _, c := range []struct {
		role string
		obj  *int64
	}{{rbac.OrganizationMember, &o.ID}, {rbac.PlatformAuditor, nil}} {
		old := e.assignUser(c.role, u, c.obj)
		conn := &revokingConn{Pool: e.pool}
		a, err := rbac.New(conn, e.settings).AssignUser(t.Context(), nil, e.role(c.role).ID, u.ID, c.obj)
		if err != nil || a.ID == old.ID || !conn.revoked {
			t.Errorf("%s: assignment = %+v, %v (revoked %v)", c.role, a, err, conn.revoked)
		}
	}
}
