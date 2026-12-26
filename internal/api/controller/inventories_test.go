package controller_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/elleryq/playcue/internal/api/apitest"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
)

type invEnv struct{ *credEnv }

func newInvEnv(t *testing.T) *invEnv { return &invEnv{&credEnv{Env: apitest.New(t)}} }

func (e *invEnv) post(u identity.User, path string, body obj) (string, obj) {
	e.T.Helper()
	m := want(e.T, e.Do(&u, http.MethodPost, v2+path, body), http.StatusCreated)
	return id(int64(m["id"].(float64))), m
}

func (e *invEnv) get(u identity.User, path string) obj {
	e.T.Helper()
	return want(e.T, e.Do(&u, http.MethodGet, v2+path, nil), http.StatusOK)
}

func TestInventoryRepresentation(t *testing.T) {
	e := newInvEnv(t)
	rec := e.Do(&e.AdminA, http.MethodPost, v2+"inventories/", obj{
		"name": "inv", "organization": e.OrgA.ID, "kind": nil, "host_filter": nil, "variables": "a: yes\n",
	})
	m := want(t, rec, http.StatusCreated)
	if got := keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, []string{
		"id", "type", "url", "related", "summary_fields", "created", "modified", "name", "description", "organization", "kind",
		"host_filter", "variables", "has_active_failures", "total_hosts", "hosts_with_active_failures", "total_groups",
		"has_inventory_sources", "total_inventory_sources", "inventory_sources_with_failures", "pending_deletion", "prevent_instance_group_fallback",
	}) {
		t.Errorf("inventory keys = %v", got)
	}
	inv := id(int64(m["id"].(float64)))
	if m["variables"] != "a: yes\n" || m["kind"] != "" || m["related"].(obj)["named_url"] != v2+"inventories/inv++A/" {
		t.Errorf("inventory = %v", m)
	}

	rec = e.Do(&e.AdminA, http.MethodPost, v2+"hosts/", obj{"name": "h", "inventory": m["id"]})
	h := want(t, rec, http.StatusCreated)
	if got := keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, []string{
		"id", "type", "url", "related", "summary_fields", "created", "modified", "name", "description", "inventory", "enabled",
		"instance_id", "variables", "has_active_failures", "has_inventory_sources", "last_job", "last_job_host_summary", "ansible_facts_modified",
	}) {
		t.Errorf("host keys = %v", got)
	}
	host := id(int64(h["id"].(float64)))
	if h["enabled"] != true || h["related"].(obj)["named_url"] != v2+"hosts/h++inv++A/" {
		t.Errorf("host = %v", h)
	}
	g, _ := e.post(e.AdminA, "hosts/"+host+"/groups/", obj{"name": "g"})
	rec = e.Do(&e.AdminA, http.MethodGet, v2+"groups/g++inv++A/", nil)
	gm := want(t, rec, http.StatusOK)
	if got := keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, []string{
		"id", "type", "url", "related", "summary_fields", "created", "modified", "name", "description", "inventory", "variables",
	}) || id(int64(gm["id"].(float64))) != g {
		t.Errorf("group = %v %v", got, gm)
	}
	h = e.get(e.AdminA, "hosts/h++inv++A/")
	if s := h["summary_fields"].(obj); s["groups"].(obj)["count"] != 1.0 || s["inventory"].(obj)["total_hosts"] != 1.0 {
		t.Errorf("host summary = %v", s)
	}

	// 所有 related 的連結都存在。
	for _, path := range []string{"inventories/" + inv + "/", "hosts/" + host + "/", "groups/" + g + "/"} {
		for name, u := range e.get(e.Super, path)["related"].(obj) {
			if rec := e.Do(&e.Super, http.MethodGet, u.(string), nil); rec.Code != http.StatusOK {
				t.Errorf("%s related %s = %d", path, name, rec.Code)
			}
		}
	}
	if m := e.get(e.AdminA, "organizations/"+id(e.OrgA.ID)+"/inventories/?total_hosts=1&kind="); m["count"] != 1.0 {
		t.Errorf("organization inventories = %v", m)
	}
	if m := e.get(e.AdminA, "hosts/?groups__name=g&inventory__organization__name=A&enabled=true"); m["count"] != 1.0 {
		t.Errorf("filtered hosts = %v", m)
	}
}

func TestInventoryValidation(t *testing.T) {
	e := newInvEnv(t)
	inv, _ := e.post(e.AdminA, "inventories/", obj{"name": "inv", "organization": e.OrgA.ID})
	other, _ := e.post(e.AdminA, "inventories/", obj{"name": "other", "organization": e.OrgA.ID})
	host, _ := e.post(e.AdminA, "inventories/"+inv+"/hosts/", obj{"name": "h"})
	group, _ := e.post(e.AdminA, "inventories/"+inv+"/groups/", obj{"name": "g"})
	far, _ := e.post(e.AdminA, "inventories/"+other+"/groups/", obj{"name": "far"})
	const bad, post, patch = http.StatusBadRequest, http.MethodPost, http.MethodPatch
	for _, c := range []struct {
		method, path string
		body         obj
		status       int
		contains     string
	}{
		{post, "inventories/", obj{"name": "x"}, bad, `"organization":["This field is required."]`},
		{post, "inventories/", obj{"name": "x", "organization": nil}, bad, `"organization"`},
		{post, "inventories/", obj{"name": "inv", "organization": e.OrgA.ID}, bad, "already exists"},
		{post, "inventories/", obj{"name": "x", "organization": e.OrgA.ID, "kind": "smart"}, bad, `\"smart\" is not a valid choice.`},
		{post, "inventories/", obj{"name": "x", "organization": e.OrgA.ID, "host_filter": "name=x"}, bad, `"host_filter"`},
		{post, "inventories/", obj{"name": "x", "organization": e.OrgA.ID, "variables": "[1]"}, bad, `"variables"`},
		{post, "hosts/", obj{"name": "x"}, bad, `"inventory":["This field is required."]`},
		{post, "hosts/", obj{"name": "x", "inventory": 99999}, bad, "Inventory matching query does not exist."},
		{post, "inventories/" + inv + "/hosts/", obj{"name": "h"}, bad, `"__all__":["Host with this Name and Inventory already exists."]`},
		{patch, "hosts/" + host + "/", obj{"inventory": num(other)}, http.StatusForbidden, "Unable to change inventory on a host."},
		{patch, "groups/" + group + "/", obj{"inventory": num(other)}, http.StatusForbidden, "Unable to change inventory on a group."},
		{patch, "hosts/" + host + "/", obj{"inventory": num(inv), "description": "d"}, http.StatusOK, `"description":"d"`},
		{post, "hosts/" + host + "/groups/", obj{"id": num(far)}, bad, "Cannot associate two items from different inventories."},
		{post, "groups/" + group + "/children/", obj{"id": num(far)}, bad, "Cannot associate two items from different inventories."},
		{post, "groups/" + group + "/children/", obj{"id": num(group)}, bad, "Cyclical Group association."},
		{post, "inventories/" + inv + "/root_groups/", obj{"name": "x"}, http.StatusMethodNotAllowed, ""},
	} {
		e.status(e.AdminA, c.method, v2+c.path, c.body, c.status, c.contains)
	}
	// PUT 沒有送出的欄位設為預設值。
	want(t, e.Do(&e.AdminA, patch, v2+"hosts/"+host+"/", obj{"enabled": false, "variables": "a: 1"}), http.StatusOK)
	m := want(t, e.Do(&e.AdminA, http.MethodPut, v2+"hosts/"+host+"/", obj{"name": "h", "inventory": num(inv)}), http.StatusOK)
	if m["enabled"] != true || m["variables"] != "" || m["description"] != "" {
		t.Errorf("PUT host = %v", m)
	}
}

func num(s string) int64 {
	var n int64
	for _, c := range s {
		n = n*10 + int64(c-'0')
	}
	return n
}

func TestInventoryVariablesAndScript(t *testing.T) {
	e := newInvEnv(t)
	inv, _ := e.post(e.AdminA, "inventories/", obj{"name": "inv", "organization": e.OrgA.ID})
	host, _ := e.post(e.AdminA, "inventories/"+inv+"/hosts/", obj{"name": "h", "variables": "a: 0644"})
	off, _ := e.post(e.AdminA, "inventories/"+inv+"/hosts/", obj{"name": "off", "enabled": false})
	path := v2 + "hosts/" + host + "/variable_data/"
	if m := want(t, e.Do(&e.AdminA, http.MethodGet, path, nil), http.StatusOK); !reflect.DeepEqual(m, obj{"a": 420.0}) {
		t.Errorf("variable_data = %v", m)
	}
	for _, method := range []string{http.MethodPut, http.MethodPatch} { // PATCH 也取代全部
		if m := want(t, e.Do(&e.AdminA, method, path, obj{"b": "<x>"}), http.StatusOK); !reflect.DeepEqual(m, obj{"b": "<x>"}) {
			t.Errorf("%s variable_data = %v", method, m)
		}
	}
	if m := e.get(e.AdminA, "hosts/"+host+"/"); m["variables"] != `{"b":"<x>"}` {
		t.Errorf("variables = %v", m["variables"])
	}
	e.status(e.MemberA, http.MethodGet, path, nil, http.StatusNotFound, "")

	script := "inventories/" + inv + "/script/"
	if m := e.get(e.AdminA, script+"?hostvars=1"); !reflect.DeepEqual(m, obj{
		"all": obj{"hosts": []any{"h"}}, "_meta": obj{"hostvars": obj{"h": obj{"b": "<x>"}}},
	}) {
		t.Errorf("script = %v", m)
	}
	if m := e.get(e.AdminA, script+"?host=h"); !reflect.DeepEqual(m, obj{"b": "<x>"}) {
		t.Errorf("script host = %v", m)
	}
	e.status(e.AdminA, http.MethodGet, v2+script+"?host=off", nil, http.StatusNotFound, "")
	e.status(e.AdminA, http.MethodGet, v2+script+"?host=off&all=1", nil, http.StatusOK, "{}")
	e.status(e.AdminA, http.MethodGet, v2+script+"?subset=x", nil, http.StatusBadRequest, "Subset")
	_ = off
}

func TestInventoryPermissions(t *testing.T) {
	e := newInvEnv(t)
	inv, m := e.post(e.AdminA, "inventories/", obj{"name": "inv", "organization": e.OrgA.ID})
	hidden, _ := e.post(e.AdminA, "inventories/", obj{"name": "hidden", "organization": e.OrgA.ID})
	host, _ := e.post(e.AdminA, "inventories/"+inv+"/hosts/", obj{"name": "h"})
	secret, _ := e.post(e.AdminA, "inventories/"+hidden+"/hosts/", obj{"name": "s"})
	invID := int64(m["id"].(float64))
	reader, admin := e.MemberA, e.User("invadmin", false)
	e.Assign(rbac.InventoryRead, reader, &invID)
	e.Assign(rbac.OrganizationMember, admin, &e.OrgA.ID)
	e.Assign(rbac.InventoryAdmin, admin, &invID)

	for _, u := range []identity.User{reader, admin} {
		for _, p := range []string{"inventories/", "hosts/"} {
			if m := e.get(u, p); m["count"] != 1.0 {
				t.Errorf("%s sees %v of %s", u.Username, m["count"], p)
			}
		}
		e.status(u, http.MethodGet, v2+"hosts/"+secret+"/", nil, http.StatusNotFound, "")
		// 看不到的 inventory 與不存在的相同。
		e.status(u, http.MethodPost, v2+"hosts/", obj{"name": "x", "inventory": num(hidden)}, http.StatusBadRequest, "Inventory matching query does not exist.")
		e.status(u, http.MethodPost, v2+"inventories/", obj{"name": "x", "organization": e.OrgA.ID}, http.StatusForbidden, "")
	}
	const no = http.StatusForbidden
	h := obj{"name": "x", "inventory": invID}
	e.status(reader, http.MethodPost, v2+"hosts/", h, no, "")
	e.status(reader, http.MethodPost, v2+"groups/", h, no, "")
	e.status(reader, http.MethodPatch, v2+"hosts/"+host+"/", obj{"enabled": false}, no, "")
	e.status(reader, http.MethodPut, v2+"hosts/"+host+"/variable_data/", obj{"a": 1}, no, "")
	e.status(reader, http.MethodDelete, v2+"hosts/"+host+"/", nil, no, "")
	e.status(reader, http.MethodDelete, v2+"inventories/"+inv+"/", nil, no, "")
	e.status(reader, http.MethodPost, v2+"hosts/"+host+"/groups/", obj{"name": "x"}, no, "")
	e.status(e.Outsider, http.MethodPost, v2+"hosts/", obj{}, no, "")

	group, _ := e.post(admin, "groups/", obj{"name": "g", "inventory": invID})
	e.status(admin, http.MethodPost, v2+"groups/"+group+"/hosts/", obj{"id": num(host)}, http.StatusNoContent, "")
	// 移到其他組織需要那個組織的 add_inventory。
	e.status(e.AdminA, http.MethodPatch, v2+"inventories/"+inv+"/", obj{"organization": e.OrgB.ID}, http.StatusBadRequest, "object does not exist")
	e.status(admin, http.MethodPut, v2+"inventories/"+inv+"/", obj{"name": "inv2", "organization": e.OrgA.ID}, http.StatusOK, "inv2")

	// 看得到 inventory 就看得到它的 host 與 group 的紀錄，包括已經刪除的。
	e.status(admin, http.MethodDelete, v2+"hosts/"+host+"/", nil, http.StatusNoContent, "")
	acts := e.get(reader, "inventories/"+inv+"/activity_stream/?page_size=100")
	var ops []string
	for _, r := range acts["results"].([]any) {
		a := r.(obj)
		if a["object1"] == "user" { // 指派角色
			continue
		}
		ops = append(ops, a["operation"].(string)+" "+a["object1"].(string))
		if a["operation"] == "associate" && (a["object2"] != "host" || a["object_association"] != "hosts" || a["changes"].(obj)["relationship"] != "hosts") {
			t.Errorf("associate = %v", a)
		}
	}
	slices.Sort(ops)
	if got := strings.Join(ops, ","); got != "associate group,create group,create host,create inventory,delete host,update inventory" {
		t.Errorf("activity = %s", got)
	}
	if m := e.get(e.Outsider, "activity_stream/?object1=host"); m["count"] != 0.0 {
		t.Errorf("outsider sees %v", m)
	}
	e.status(admin, http.MethodDelete, v2+"inventories/"+inv+"/", nil, http.StatusNoContent, "")
	e.status(e.Super, http.MethodGet, v2+"groups/"+group+"/", nil, http.StatusNotFound, "")
}

func TestInventoryHostLimit(t *testing.T) {
	e := newInvEnv(t)
	inv, _ := e.post(e.AdminA, "inventories/", obj{"name": "inv", "organization": e.OrgA.ID})
	want(t, e.Do(&e.Super, http.MethodPatch, v2+"organizations/"+id(e.OrgA.ID)+"/", obj{"max_hosts": 1}), http.StatusOK)
	e.post(e.AdminA, "inventories/"+inv+"/hosts/", obj{"name": "h"})
	e.status(e.Super, http.MethodPost, v2+"inventories/"+inv+"/hosts/", obj{"name": "h2"}, http.StatusForbidden, "maximum number of 1 hosts")
}

// 檢查權限之後、鎖住之前 inventory 移到其他組織時，以新的組織重新檢查。
func TestInventoryRecheckAfterMove(t *testing.T) {
	e := newInvEnv(t)
	inv, _ := e.post(e.Super, "inventories/", obj{"name": "inv", "organization": e.OrgA.ID})
	host, _ := e.post(e.Super, "inventories/"+inv+"/hosts/", obj{"name": "h"})
	tx, err := e.Pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(t.Context(), "SELECT 1 FROM inventories FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), "UPDATE inventories SET organization_id = $1", e.OrgB.ID); err != nil {
		t.Fatal(err)
	}
	patch := e.Async(&e.AdminA, http.MethodPatch, v2+"hosts/"+host+"/", obj{"enabled": false})
	del := e.Async(&e.AdminA, http.MethodDelete, v2+"inventories/"+inv+"/", nil)
	e.WaitForLockWaiters(2)
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, done := range []<-chan *httptest.ResponseRecorder{patch, del} {
		if rec := e.Await(done); rec.Code != http.StatusForbidden {
			t.Errorf("status = %d %s, want 403", rec.Code, rec.Body)
		}
	}
	if m := e.get(e.Super, "hosts/"+host+"/"); m["enabled"] != true {
		t.Errorf("host = %v", m)
	}
}

// 指派團隊的角色時先鎖團隊、再鎖 inventory，與刪除組織的順序相同。
func TestTeamGrantLockOrder(t *testing.T) {
	e := newInvEnv(t)
	inv, _ := e.post(e.Super, "inventories/", obj{"name": "inv", "organization": e.OrgA.ID})
	team := e.Team("T", e.OrgA)
	roles := e.get(e.Super, "role_definitions/?name=Inventory+Read")
	tx, err := e.Pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(t.Context(), "SELECT 1 FROM teams FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	done := e.Async(&e.Super, http.MethodPost, v2+"role_team_assignments/", obj{
		"role_definition": roles["results"].([]any)[0].(obj)["id"], "team": team.ID, "object_id": inv,
	})
	e.WaitForLockWaiters(1)
	if _, err := tx.Exec(t.Context(), "SELECT 1 FROM inventories FOR UPDATE NOWAIT"); err != nil {
		t.Fatalf("the inventory is locked before the team: %v", err)
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	want(t, e.Await(done), http.StatusCreated)
}
