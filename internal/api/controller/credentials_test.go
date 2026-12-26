package controller_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/api/apitest"
	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/secret"
)

type obj = map[string]any

type credEnv struct {
	*apitest.Env
	ssh, vault int64
	path       string
}

func newCredEnv(t *testing.T) *credEnv {
	t.Helper()
	e := &credEnv{Env: apitest.New(t), path: v2 + "credentials/"}
	for ns, dest := range map[string]*int64{"ssh": &e.ssh, "vault": &e.vault} {
		m := want(t, e.Do(&e.Outsider, http.MethodGet, v2+"credential_types/?namespace="+ns, nil), http.StatusOK)
		*dest = int64(m["results"].([]any)[0].(obj)["id"].(float64))
	}
	return e
}

func (e *credEnv) body(extra obj) obj {
	out := obj{"name": "c", "credential_type": e.ssh, "inputs": obj{"username": "u", "password": "s3cret"}}
	maps.Copy(out, extra)
	return out
}

func (e *credEnv) create(u identity.User, extra obj) (string, obj) {
	e.T.Helper()
	m := want(e.T, e.Do(&u, http.MethodPost, e.path, e.body(extra)), http.StatusCreated)
	return id(int64(m["id"].(float64))), m
}

func (e *credEnv) status(u identity.User, method, path string, body any, status int, contains string) {
	e.T.Helper()
	rec := e.Do(&u, method, path, body)
	if rec.Code != status || !strings.Contains(rec.Body.String(), contains) {
		e.T.Errorf("%s %s by %s = %d %s, want %d %s", method, path, u.Username, rec.Code, rec.Body, status, contains)
	}
}

func TestCredentialTypes(t *testing.T) {
	e := newCredEnv(t)
	rec := e.Do(&e.Outsider, http.MethodGet, v2+"credential_types/"+id(e.ssh)+"/", nil)
	m := want(t, rec, http.StatusOK)
	if got := keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, []string{
		"id", "type", "url", "related", "summary_fields", "created", "modified", "name", "description", "kind", "namespace", "managed", "inputs", "injectors",
	}) {
		t.Errorf("keys = %v", got)
	}
	if m["name"] != "Machine" || m["managed"] != true || m["related"].(obj)["named_url"] != v2+"credential_types/Machine+ssh/" {
		t.Errorf("type = %v", m)
	}
	want(t, e.Do(&e.Outsider, http.MethodGet, v2+"credential_types/Machine+ssh/", nil), http.StatusOK)
	// 目前不提供自訂的類型。
	e.status(e.Super, http.MethodPost, v2+"credential_types/", obj{"name": "x"}, http.StatusMethodNotAllowed, "")
	e.status(e.Super, http.MethodDelete, v2+"credential_types/"+id(e.ssh)+"/", nil, http.StatusMethodNotAllowed, "")
}

func TestCredentialRepresentation(t *testing.T) {
	e := newCredEnv(t)
	rec := e.Do(&e.AdminA, http.MethodPost, e.path, e.body(obj{"organization": e.OrgA.ID}))
	m := want(t, rec, http.StatusCreated)
	if got := keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, []string{
		"id", "type", "url", "related", "summary_fields", "created", "modified", "name", "description", "organization",
		"credential_type", "managed", "inputs", "kind", "cloud", "kubernetes",
	}) {
		t.Errorf("keys = %v", got)
	}
	if !reflect.DeepEqual(m["inputs"], obj{"username": "u", "password": "$encrypted$"}) || m["kind"] != "ssh" {
		t.Errorf("credential = %v", m)
	}
	c := id(int64(m["id"].(float64)))
	if u := m["related"].(obj)["named_url"]; u != v2+"credentials/c++Machine+ssh++A/" {
		t.Errorf("named_url = %v", u)
	}
	want(t, e.Do(&e.AdminA, http.MethodGet, e.path+"c++Machine+ssh++A/", nil), http.StatusOK)
	owners := m["summary_fields"].(obj)["owners"].([]any)
	if len(owners) != 1 || owners[0].(obj)["type"] != "organization" {
		t.Errorf("owners = %v", owners)
	}

	// 機密不出現在任何讀取的路徑，也不能篩選或排序。
	for _, path := range []string{e.path, e.path + c + "/", e.path + c + "/activity_stream/", v2 + "activity_stream/", "/api/gateway/v1/activitystream/", v2 + "organizations/" + id(e.OrgA.ID) + "/credentials/"} {
		rec := e.Do(&e.Super, http.MethodGet, path, nil)
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "s3cret") || strings.Contains(rec.Body.String(), "enc:v1") {
			t.Errorf("%s = %d or contains a secret", path, rec.Code)
		}
	}
	e.status(e.Super, http.MethodGet, e.path+"?inputs__icontains=s", nil, http.StatusForbidden, "")
	e.status(e.Super, http.MethodGet, e.path+"?order_by=inputs", nil, http.StatusForbidden, "")

	// gateway 沒有 credentials/，連結指向 controller API。
	m = want(t, e.Do(&e.Super, http.MethodGet, "/api/gateway/v1/activitystream/?content_type=awx.credential", nil), http.StatusOK)
	rec = e.Do(&e.Super, http.MethodGet, m["results"].([]any)[0].(obj)["url"].(string), nil)
	if !strings.Contains(rec.Body.String(), `"/api/controller/v2/credentials/`+c+`/"`) || strings.Contains(rec.Body.String(), "/api/gateway/v1/credentials/") {
		t.Errorf("gateway activity = %s", rec.Body)
	}
	// user 與 team 只在建立時提供。
	m = want(t, e.Do(&e.AdminA, http.MethodOptions, e.path, nil), http.StatusOK)
	if post := m["actions"].(obj)["POST"].(obj); post["user"] == nil || post["team"] == nil {
		t.Errorf("POST fields = %v", post)
	}
	m = want(t, e.Do(&e.AdminA, http.MethodOptions, e.path+c+"/", nil), http.StatusOK)
	if put := m["actions"].(obj)["PUT"].(obj); put["user"] != nil || put["inputs"] == nil {
		t.Errorf("PUT fields = %v", put)
	}
}

func TestCredentialOwner(t *testing.T) {
	e := newCredEnv(t)
	post := func(u identity.User, extra obj, status int, contains string) {
		t.Helper()
		e.status(u, http.MethodPost, e.path, e.body(extra), status, contains)
	}
	post(e.Super, nil, http.StatusBadRequest, `{"detail":["Missing 'user', 'team', or 'organization'."]}`)
	post(e.MemberA, nil, http.StatusForbidden, denied)
	post(e.Super, obj{"user": e.MemberA.ID, "organization": e.OrgA.ID}, http.StatusBadRequest,
		"should be provided, received organization, user fields.")
	post(e.MemberA, obj{"organization": e.OrgA.ID}, http.StatusForbidden, denied)
	post(e.AdminA, obj{"organization": e.OrgB.ID}, http.StatusBadRequest, "object does not exist")
	post(e.Outsider, obj{"user": e.MemberA.ID}, http.StatusBadRequest, "object does not exist")
	post(e.MemberA, obj{"user": e.AdminA.ID}, http.StatusForbidden, denied)

	// 個人的：擁有者可以管理，組織的管理者看不到。
	c, m := e.create(e.MemberA, obj{"user": e.MemberA.ID})
	if m["organization"] != nil || m["summary_fields"].(obj)["owners"].([]any)[0].(obj)["name"] != "memberA" {
		t.Errorf("personal = %v", m)
	}
	want(t, e.Do(&e.AdminA, http.MethodGet, e.path+c+"/", nil), http.StatusNotFound)
	want(t, e.Do(&e.MemberA, http.MethodPatch, e.path+c+"/", obj{"description": "x"}), http.StatusOK)
	if got := want(t, e.Do(&e.MemberA, http.MethodGet, e.path+c+"/owner_users/", nil), http.StatusOK); !slices.Equal(names(t, got, "username"), []string{"memberA"}) {
		t.Errorf("owner_users = %v", got)
	}

	// 團隊的：屬於團隊的組織，團隊成員可以使用，不能修改。
	team := e.Team("T", e.OrgA)
	e.Assign(rbac.TeamMember, e.MemberA, &team.ID)
	c, m = e.create(e.AdminA, obj{"team": team.ID, "name": "teamcred"})
	if m["organization"].(float64) != float64(e.OrgA.ID) {
		t.Errorf("team credential = %v", m)
	}
	want(t, e.Do(&e.MemberA, http.MethodGet, e.path+c+"/", nil), http.StatusOK)
	want(t, e.Do(&e.MemberA, http.MethodPatch, e.path+c+"/", obj{"description": "x"}), http.StatusForbidden)
	want(t, e.Do(&e.MemberA, http.MethodDelete, e.path+c+"/", nil), http.StatusForbidden)
	got := want(t, e.Do(&e.AdminA, http.MethodGet, v2+"teams/"+id(team.ID)+"/credentials/", nil), http.StatusOK)
	if !slices.Equal(names(t, got, "name"), []string{"teamcred"}) {
		t.Errorf("team credentials = %v", got)
	}
	// 團隊的管理者不是組織的管理者，建立之後自己也能管理。
	lead := e.User("lead", false)
	e.Assign(rbac.OrganizationMember, lead, &e.OrgA.ID)
	e.Assign(rbac.TeamAdmin, lead, &team.ID)
	c, _ = e.create(lead, obj{"team": team.ID, "name": "leadcred"})
	want(t, e.Do(&lead, http.MethodDelete, e.path+c+"/", nil), http.StatusNoContent)

	// 在父物件下建立時忽略請求中的擁有者。
	m = want(t, e.Do(&e.AdminA, http.MethodPost, v2+"organizations/"+id(e.OrgA.ID)+"/credentials/",
		e.body(obj{"name": "sub", "user": e.Super.ID, "organization": e.OrgB.ID})), http.StatusCreated)
	if m["organization"].(float64) != float64(e.OrgA.ID) {
		t.Errorf("created below organization = %v", m)
	}
	e.status(e.MemberA, http.MethodPost, v2+"organizations/"+id(e.OrgA.ID)+"/credentials/", e.body(nil), http.StatusForbidden, denied)
}

func TestCredentialUpdate(t *testing.T) {
	e := newCredEnv(t)
	c, _ := e.create(e.AdminA, obj{"organization": e.OrgA.ID})
	self := e.path + c + "/"
	// PUT 沒有送出 organization 與 inputs 時保留原本的值。
	m := want(t, e.Do(&e.AdminA, http.MethodPut, self, obj{"name": "c2", "credential_type": e.ssh}), http.StatusOK)
	if m["organization"] == nil || m["inputs"].(obj)["password"] != "$encrypted$" || m["name"] != "c2" {
		t.Errorf("PUT = %v", m)
	}
	e.status(e.AdminA, http.MethodPatch, self, obj{"inputs": obj{"ssh_key_data": "s3cret"}}, http.StatusBadRequest,
		`{"inputs":{"ssh_key_data":["Invalid certificate or key"]}}`)
	e.status(e.AdminA, http.MethodPatch, self, obj{"inputs": obj{"nope": "s3cret"}}, http.StatusBadRequest,
		`{"inputs":["Additional properties are not allowed ('nope' was unexpected)"]}`)
	e.status(e.AdminA, http.MethodPatch, self, obj{"inputs": "x"}, http.StatusBadRequest, `{"inputs":["Expected a dictionary`)
	e.status(e.AdminA, http.MethodPatch, self, obj{"inputs": nil}, http.StatusBadRequest, `{"inputs":["This field may not be null."]}`)
	e.status(e.AdminA, http.MethodPatch, self, obj{"credential_type": 9999}, http.StatusBadRequest, "object does not exist")

	// 換組織要有新組織的 add_credential；改為個人的只有 superuser 可以。
	e.status(e.AdminA, http.MethodPatch, self, obj{"organization": e.OrgB.ID}, http.StatusBadRequest, "object does not exist")
	e.Assign(rbac.OrganizationMember, e.AdminA, &e.OrgB.ID)
	e.status(e.AdminA, http.MethodPatch, self, obj{"organization": e.OrgB.ID}, http.StatusForbidden, denied)
	e.status(e.AdminA, http.MethodPatch, self, obj{"organization": nil}, http.StatusForbidden, denied)
	e.Assign("Organization Credential Admin", e.AdminA, &e.OrgB.ID)
	want(t, e.Do(&e.AdminA, http.MethodPatch, self, obj{"organization": e.OrgB.ID}), http.StatusOK)
	want(t, e.Do(&e.AdminA, http.MethodDelete, self, nil), http.StatusNoContent)
}

func TestCredentialRoleAssignees(t *testing.T) {
	e := newCredEnv(t)
	role := func(name string) int64 {
		rd, err := e.RBAC.GetRoleDefinitionByName(t.Context(), name)
		if err != nil {
			t.Fatal(err)
		}
		return rd.ID
	}
	use := role(rbac.CredentialUse)
	users, teams := v2+"role_user_assignments/", v2+"role_team_assignments/"
	c, _ := e.create(e.AdminA, obj{"organization": e.OrgA.ID})
	personal, _ := e.create(e.MemberA, obj{"user": e.MemberA.ID})
	tA, tB := e.Team("TA", e.OrgA), e.Team("TB", e.OrgB)

	want(t, e.Do(&e.AdminA, http.MethodPost, users, obj{"role_definition": use, "user": e.MemberA.ID, "object_id": c}), http.StatusCreated)
	e.status(e.Super, http.MethodPost, users, obj{"role_definition": use, "user": e.Outsider.ID, "object_id": c}, http.StatusBadRequest,
		`{"detail":"You cannot grant credential access to a User not in the credentials' organization"}`)
	want(t, e.Do(&e.AdminA, http.MethodPost, teams, obj{"role_definition": use, "team": tA.ID, "object_id": c}), http.StatusCreated)
	e.status(e.Super, http.MethodPost, teams, obj{"role_definition": use, "team": tB.ID, "object_id": c}, http.StatusBadRequest,
		`{"detail":"You cannot grant credential access to a Team not in the credentials' organization"}`)
	e.status(e.MemberA, http.MethodPost, users, obj{"role_definition": use, "user": e.AdminA.ID, "object_id": personal}, http.StatusBadRequest,
		`{"detail":"You cannot grant private credential access to another user"}`)
	want(t, e.Do(&e.Super, http.MethodPost, users, obj{"role_definition": use, "user": e.AdminA.ID, "object_id": personal}), http.StatusCreated)
	want(t, e.Do(&e.AdminA, http.MethodGet, e.path+personal+"/", nil), http.StatusOK)
}

// 組織與個人之間的移動只有 superuser 可以；Platform Auditor 只能檢視。
func TestCredentialMoveAndAudit(t *testing.T) {
	e := newCredEnv(t)
	c, _ := e.create(e.AdminA, obj{"organization": e.OrgA.ID})
	self := e.path + c + "/"
	want(t, e.Do(&e.Auditor, http.MethodGet, self, nil), http.StatusOK)
	e.status(e.Auditor, http.MethodPatch, self, obj{"description": "x"}, http.StatusForbidden, denied)
	e.status(e.Auditor, http.MethodDelete, self, nil, http.StatusForbidden, denied)

	if m := want(t, e.Do(&e.Super, http.MethodPatch, self, obj{"organization": nil}), http.StatusOK); m["organization"] != nil {
		t.Errorf("organization = %v", m["organization"])
	}
	want(t, e.Do(&e.AdminA, http.MethodGet, self, nil), http.StatusNotFound)
	want(t, e.Do(&e.Super, http.MethodPatch, self, obj{"organization": e.OrgA.ID}), http.StatusOK)
	want(t, e.Do(&e.AdminA, http.MethodGet, self, nil), http.StatusOK)
}

// 檢查權限之後、鎖住之前 credential 移到其他組織時，以新的組織重新檢查。
func TestCredentialRecheckAfterMove(t *testing.T) {
	for method, body := range map[string]any{http.MethodDelete: nil, http.MethodPatch: obj{"description": "x"}} {
		t.Run(method, func(t *testing.T) {
			e := newCredEnv(t)
			c, _ := e.create(e.Super, obj{"organization": e.OrgA.ID})
			tx, err := e.Pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			if _, err := tx.Exec(t.Context(), "UPDATE credentials SET organization_id = $1", e.OrgB.ID); err != nil {
				t.Fatal(err)
			}
			done := e.Async(&e.AdminA, method, e.path+c+"/", body)
			e.WaitForLockWaiters(1)
			if err := tx.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			if rec := e.Await(done); rec.Code != http.StatusForbidden {
				t.Errorf("%s = %d %s, want 403", method, rec.Code, rec.Body)
			}
			want(t, e.Do(&e.Super, http.MethodGet, e.path+c+"/", nil), http.StatusOK)
		})
	}
}

// 建立 credential 先鎖金鑰的登記，再鎖使用者：等待輪替時不會擋住輪替在等的交易。
func TestCredentialCreateDuringRotation(t *testing.T) {
	e := newCredEnv(t)
	c, _ := e.create(e.Super, obj{"organization": e.OrgA.ID})
	blocker, err := e.Pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(context.Background()) }()
	if _, err := blocker.Exec(t.Context(), "SELECT 1 FROM credentials WHERE id = $1 FOR UPDATE", c); err != nil {
		t.Fatal(err)
	}
	key := func(b byte) string { return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32)) }
	keys, err := secret.ParseKeys(key(2) + "," + key(1))
	if err != nil {
		t.Fatal(err)
	}
	rotated := make(chan error, 1)
	go func() {
		_, err := secret.Rotate(t.Context(), e.Pool, keys, func(ctx context.Context, tx pgx.Tx) error {
			_, err := credential.New(e.Pool, keys).Reencrypt(ctx, tx)
			return err
		})
		rotated <- err
	}()
	e.WaitForLockWaiters(1) // 輪替在等 blocker
	created := e.Async(&e.Super, http.MethodPost, e.path, e.body(obj{"user": e.MemberA.ID, "name": "p"}))
	e.WaitForLockWaiters(2) // 建立在等輪替
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := blocker.Exec(ctx, "SELECT 1 FROM users WHERE id = $1 FOR SHARE", e.Super.ID); err != nil {
		t.Fatalf("the actor is locked while waiting for the key: %v", err)
	}
	if err := blocker.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-rotated; err != nil {
		t.Errorf("rotate: %v", err)
	}
	// 這個副本仍以已移除的金鑰加密，不能寫入。
	if rec := e.Await(created); rec.Code != http.StatusInternalServerError {
		t.Errorf("create with a retired key = %d", rec.Code)
	}
}
