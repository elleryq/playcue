package rbacapi_test

import (
	"net/http"
	"testing"

	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
)

// 經過關聯篩選使用者時只能用摘要中的欄位，看不到的使用者的 email 不能以條件猜出（ADR 0036，#73）。
// 洩漏的情境在角色指派，所以放在這裡；也一併確認身分與 token 的端點。
func TestRelatedUserFilterFields(t *testing.T) {
	e := newEnv(t)
	e.Setting("ORG_ADMINS_CAN_SEE_ALL_USERS", false)
	hidden, err := e.IDs.CreateUser(t.Context(), nil, identity.User{Username: "hidden", Email: "secret@example.com"}, "")
	if err != nil {
		t.Fatal(err)
	}
	team := e.Team("t", e.OrgA)
	e.Assign(rbac.TeamMember, hidden, &team.ID)
	// 前提：成員看不到這位使用者，但看得到他在團隊上的指派。
	e.do(e.MemberA, http.MethodGet, v2+"users/"+id(hidden.ID)+"/", nil, http.StatusNotFound)
	q := v2 + "role_user_assignments/?user=" + id(hidden.ID)
	if m := e.do(e.MemberA, http.MethodGet, q, nil, http.StatusOK); m["count"] != 1.0 {
		t.Fatalf("assignments = %v", m)
	}
	body(t, e.Do(&e.MemberA, http.MethodGet, q+"&user__email__startswith=s", nil),
		http.StatusBadRequest, `{"detail":"User has no field named 'email'"}`)
	body(t, e.Do(&e.Super, http.MethodGet, v2+"organizations/?order_by=created_by__email", nil),
		http.StatusBadRequest, `{"detail":"User has no field named 'email'"}`)
	// password 在關聯的 Schema 中不存在，所以是 400；使用者列表本身仍是 403（Private）。
	body(t, e.Do(&e.Super, http.MethodGet, gateway+"role_user_assignments/?user__password=x", nil),
		http.StatusBadRequest, `{"detail":"User has no field named 'password'"}`)
	e.do(e.Super, http.MethodGet, gateway+"users/?password=x", nil, http.StatusForbidden)

	rd := id(e.role(rbac.TeamMember))
	for _, prefix := range []string{v2, gateway} {
		for _, path := range []string{
			"users/?created_by__email=a",
			"users/?created_by__created_by__username=a",
			"organizations/?created_by__email=a",
			"teams/?modified_by__last_login__isnull=true",
			"role_definitions/?created_by__is_superuser=true",
			"role_definitions/" + rd + "/user_assignments/?user__email=a",
			"role_user_assignments/?user__email=a",
			"role_user_assignments/?order_by=user__email",
			"role_user_assignments/?not__user__created=2000-01-01T00:00:00Z",
			"role_team_assignments/?created_by__email=a",
			"tokens/?user__email=a",
		} {
			e.do(e.Super, http.MethodGet, prefix+path, nil, http.StatusBadRequest)
		}
		for path, count := range map[string]float64{
			"users/?email=secret@example.com":                                        1, // 使用者列表本身不受限
			"organizations/?created_by__isnull=true&created_by__first_name=x":        0,
			"role_user_assignments/?user__username=hidden&order_by=-user__last_name": 1,
			"role_user_assignments/?user__id=" + id(hidden.ID):                       1,
			"teams/?or__modified_by__username=x&or__modified_by__last_name=y":        0,
			"tokens/?user__username=super":                                           0,
		} {
			if m := e.do(e.Super, http.MethodGet, prefix+path, nil, http.StatusOK); m["count"] != count {
				t.Errorf("%s%s: count = %v, want %v", prefix, path, m["count"], count)
			}
		}
	}
}
