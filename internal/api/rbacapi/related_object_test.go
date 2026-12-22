package rbacapi_test

import (
	"net/http"
	"testing"

	"github.com/elleryq/playcue/internal/core/rbac"
)

// 經過關聯篩選團隊與組織時只能用摘要中的欄位，不能再走到其他關聯；組織不能以團隊篩選（ADR 0037，#83）。
func TestRelatedObjectFilterFields(t *testing.T) {
	e := newEnv(t)
	// 組織 B 的團隊在組織 A 上有角色：組織 A 的成員看得到這筆指派，但看不到組織 B 與這個團隊。
	tb := e.Team("secret", e.OrgB)
	e.Team("sibling", e.OrgB)
	if _, err := e.RBAC.AssignTeam(t.Context(), nil, e.custom("Viewer", rbac.ViewOrganization), tb.ID, &e.OrgA.ID); err != nil {
		t.Fatal(err)
	}
	e.do(e.MemberA, http.MethodGet, v2+"organizations/"+id(e.OrgB.ID)+"/", nil, http.StatusNotFound)
	e.do(e.MemberA, http.MethodGet, v2+"teams/"+id(tb.ID)+"/", nil, http.StatusNotFound)
	if m := e.do(e.MemberA, http.MethodGet, v2+"role_team_assignments/?team__name=secret", nil, http.StatusOK); m["count"] != 1.0 {
		t.Fatalf("assignments = %v", m) // 團隊的名稱在摘要中
	}
	for q, field := range map[string]string{
		"team__organization__name=B":                    "organization",
		"team__organization=" + id(e.OrgB.ID):           "organization",
		"team__organization__teams__name__startswith=s": "organization",
		"team__created_by__username=x":                  "created_by",
	} {
		body(t, e.Do(&e.MemberA, http.MethodGet, v2+"role_team_assignments/?"+q, nil),
			http.StatusBadRequest, `{"detail":"Team has no field named '`+field+`'"}`)
	}

	// 只有團隊的角色時看不到組織，但團隊的摘要中有組織的 id、name、description。
	ta := e.Team("ta", e.OrgA)
	e.Team("hidden", e.OrgA)
	e.Assign(rbac.TeamMember, e.Outsider, &ta.ID)
	e.do(e.Outsider, http.MethodGet, v2+"organizations/"+id(e.OrgA.ID)+"/", nil, http.StatusNotFound)
	// 看得到組織，但看不到它的團隊。
	viewer := e.User("viewer", false)
	if _, err := e.RBAC.AssignUser(t.Context(), nil, e.role("Viewer"), viewer.ID, &e.OrgA.ID); err != nil {
		t.Fatal(err)
	}
	e.do(viewer, http.MethodGet, v2+"organizations/"+id(e.OrgA.ID)+"/", nil, http.StatusOK)
	e.do(viewer, http.MethodGet, v2+"teams/"+id(ta.ID)+"/", nil, http.StatusNotFound)
	body(t, e.Do(&viewer, http.MethodGet, gateway+"organizations/?teams__name=hidden", nil),
		http.StatusBadRequest, `{"detail":"Organization has no field named 'teams'"}`)

	rd := id(e.role("Viewer"))
	for _, prefix := range []string{v2, gateway} {
		for _, path := range []string{
			"role_definitions/" + rd + "/team_assignments/?team__organization__name=B",
			"teams/?organization__teams__name__startswith=h",
			"teams/?organization__max_hosts=0",
			"teams/?order_by=organization__created",
			"teams/?organization__created_by__username=x",
			"organizations/?teams__name=hidden",
			"organizations/?teams=1",
		} {
			e.do(e.Super, http.MethodGet, prefix+path, nil, http.StatusBadRequest)
		}
		for path, count := range map[string]float64{
			"teams/?organization__name=A&organization__description=&order_by=-organization__name": 1,
			"teams/?organization__id=" + id(e.OrgA.ID):                                            1,
			"teams/?organization=" + id(e.OrgA.ID):                                                1,
		} {
			if m := e.do(e.Outsider, http.MethodGet, prefix+path, nil, http.StatusOK); m["count"] != count {
				t.Errorf("%s%s: count = %v, want %v", prefix, path, m["count"], count)
			}
		}
		if m := e.do(e.Super, http.MethodGet, prefix+"role_team_assignments/?team__description=&order_by=team__name", nil, http.StatusOK); m["count"] != 1.0 {
			t.Errorf("%s: assignments = %v", prefix, m)
		}
	}
}
