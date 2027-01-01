package controller_test

import (
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
)

const (
	projectsPath = v2 + "projects/"
	updatesPath  = v2 + "project_updates/"
	repoURL      = "https://git.example.com/r.git"
)

type projectEnv struct{ *invEnv }

func newProjectEnv(t *testing.T) *projectEnv { return &projectEnv{newInvEnv(t)} }

func (e *projectEnv) body(extra obj) obj {
	out := obj{"name": "p", "organization": e.OrgA.ID, "scm_type": "git", "scm_url": repoURL}
	maps.Copy(out, extra)
	return out
}

func (e *projectEnv) create(u identity.User, extra obj) (string, obj) {
	e.T.Helper()
	return e.post(u, "projects/", e.body(extra))
}

// finish 結束所有的 update，因為測試中沒有 worker。
func (e *projectEnv) finish(status string) {
	e.T.Helper()
	if _, err := e.Pool.Exec(e.T.Context(), "UPDATE unified_jobs SET status = $1, finished = now() WHERE finished IS NULL", status); err != nil {
		e.T.Fatal(err)
	}
}

// launched 回傳 project 的 update 的數量。
func (e *projectEnv) launched(project string) int {
	e.T.Helper()
	return int(e.get(e.Super, "projects/"+project+"/project_updates/")["count"].(float64))
}

func (e *projectEnv) scm(org int64) int64 {
	e.T.Helper()
	typ := e.get(e.Super, "credential_types/?namespace=scm")["results"].([]any)[0].(obj)["id"]
	c, _ := e.post(e.Super, "credentials/", obj{
		"name": "scm", "credential_type": typ, "organization": org, "inputs": obj{"username": "u", "password": "s3cret"},
	})
	return num(c)
}

func (e *projectEnv) assign(role string, u identity.User, id string) {
	e.T.Helper()
	n := num(id)
	e.Assign(role, u, &n)
}

func TestProjectRepresentation(t *testing.T) {
	e := newProjectEnv(t)
	c := e.scm(e.OrgA.ID)
	env, _ := e.ee(e.AdminA, nil)
	rec := e.Do(&e.AdminA, http.MethodPost, projectsPath, e.body(obj{"credential": c, "default_environment": num(env), "scm_branch": "main"}))
	m := want(t, rec, http.StatusCreated)
	if got := keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, strings.Fields(`id type url related summary_fields created modified name description
		local_path scm_type scm_url scm_branch scm_refspec scm_clean scm_track_submodules scm_delete_on_update credential timeout scm_revision
		last_job_run last_job_failed next_job_run status organization scm_update_on_launch scm_update_cache_timeout allow_override
		custom_virtualenv default_environment signature_validation_credential last_update_failed last_updated`)) {
		t.Errorf("keys = %v", got)
	}
	// 建立時立即啟動 update。
	if m["type"] != "project" || m["status"] != "pending" || m["scm_revision"] != "" || m["last_job_run"] != nil {
		t.Errorf("created = %v", m)
	}
	sum := m["summary_fields"].(obj)
	if sum["current_update"].(obj)["status"] != "pending" || sum["last_update"] != nil || sum["credential"].(obj)["kind"] != "scm" ||
		sum["resolved_environment"].(obj)["name"] != "ee" {
		t.Errorf("summary = %v", sum)
	}
	e.finish("failed")
	p := id(int64(m["id"].(float64)))
	m = e.get(e.AdminA, "projects/"+p+"/")
	if m["status"] != "failed" || m["last_job_failed"] != true || m["last_updated"] == nil || m["summary_fields"].(obj)["last_job"].(obj)["status"] != "failed" {
		t.Errorf("after the update = %v", m)
	}
	for name, u := range m["related"].(obj) {
		if rec := e.Do(&e.Super, http.MethodGet, u.(string), nil); rec.Code != http.StatusOK {
			t.Errorf("related %s = %d", name, rec.Code)
		}
	}
	for q, n := range map[string]float64{
		"?status=failed": 1, "?status=never+updated": 0, "?scm_url__contains=example": 1, "?organization__name=A": 1, "?credential__name=scm": 1,
		"?last_job_failed=true": 1, "?name__in=p,x": 1,
	} {
		if got := e.get(e.AdminA, "projects/"+q)["count"]; got != n {
			t.Errorf("%s: count = %v, want %v", q, got, n)
		}
	}
	// 不可以經過關聯猜出看不到的內容。
	for _, q := range []string{"?credential__inputs__contains=s", "?created_by__email__startswith=a", "?organization__teams__name=x"} {
		e.status(e.AdminA, http.MethodGet, projectsPath+q, nil, http.StatusBadRequest, "")
	}
	if got := e.get(e.AdminA, "projects/p++A/")["id"]; got != m["id"] {
		t.Errorf("named URL = %v", got)
	}
	if rec := e.Do(&e.AdminA, http.MethodGet, projectsPath+p+"/playbooks/", nil); strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Errorf("playbooks = %s", rec.Body)
	}
	if _, err := e.Pool.Exec(t.Context(), "UPDATE projects SET playbook_files = '{a.yml,b/c.yml}'"); err != nil {
		t.Fatal(err)
	}
	if rec := e.Do(&e.AdminA, http.MethodGet, projectsPath+p+"/playbooks/", nil); strings.TrimSpace(rec.Body.String()) != `["a.yml","b/c.yml"]` {
		t.Errorf("playbooks = %s", rec.Body)
	}
	actions := want(t, e.Do(&e.AdminA, http.MethodOptions, projectsPath, nil), http.StatusOK)["actions"].(obj)
	if post := actions["POST"].(obj); post["scm_url"].(obj)["required"] != true || post["scm_revision"] != nil {
		t.Errorf("OPTIONS POST = %v", post)
	}
	if a := want(t, e.Do(&e.Outsider, http.MethodOptions, projectsPath, nil), http.StatusOK)["actions"].(obj); a["POST"] != nil {
		t.Error("OPTIONS of a user without add_project must not have POST")
	}
}

func TestProjectValidation(t *testing.T) {
	e := newProjectEnv(t)
	for _, tt := range []struct {
		body     obj
		contains string
	}{
		{obj{"scm_url": "https://u:s3cret@git.example.com/r"}, "must not contain a password"},
		{obj{"scm_url": "https://s3cret@git.example.com/r"}, "without a credential"},
		{obj{"scm_url": ""}, "scm_url"},
		{obj{"scm_url": "/etc"}, "scm_url"},
		{obj{"scm_url": "file:///etc"}, "scm_url"},
		{obj{"scm_type": ""}, "scm_type"},
		{obj{"scm_type": "svn"}, "Only git projects are supported."},
		{obj{"scm_track_submodules": true}, "scm_track_submodules"},
		{obj{"local_path": "x"}, "local_path"},
		{obj{"custom_virtualenv": "/venv"}, "custom_virtualenv"},
		{obj{"signature_validation_credential": 1}, "signature_validation_credential"},
		{obj{"timeout": -1}, "timeout"},
		{obj{"scm_update_cache_timeout": 1 << 40}, "scm_update_cache_timeout"},
		{obj{"credential": 9999}, "credential"},
		{obj{"default_environment": 9999}, "default_environment"},
		{obj{"name": ""}, "name"},
	} {
		rec := e.Do(&e.Super, http.MethodPost, projectsPath, e.body(tt.body))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tt.contains) || strings.Contains(rec.Body.String(), "s3cret") {
			t.Errorf("%v = %d %s", tt.body, rec.Code, rec.Body)
		}
	}
	// AWX 接受的空值。
	p, _ := e.create(e.Super, obj{"local_path": "", "custom_virtualenv": nil, "signature_validation_credential": nil, "scm_track_submodules": false, "credential": nil})
	e.status(e.Super, http.MethodPost, projectsPath, e.body(nil), http.StatusBadRequest, "already exists")
	e.status(e.Super, http.MethodPost, projectsPath, obj{"name": "x", "scm_type": "git", "scm_url": repoURL}, http.StatusBadRequest, "organization")

	// credential 的類型要是 scm。
	machine := e.get(e.Super, "credential_types/?namespace=ssh")["results"].([]any)[0].(obj)["id"]
	c, _ := e.post(e.Super, "credentials/", obj{"name": "m", "credential_type": machine, "organization": e.OrgA.ID, "inputs": obj{}})
	e.status(e.Super, http.MethodPatch, projectsPath+p+"/", obj{"credential": num(c)}, http.StatusBadRequest, "must be 'scm'")
}

func TestProjectUpdateFields(t *testing.T) {
	e := newProjectEnv(t)
	c := e.scm(e.OrgA.ID)
	p, _ := e.create(e.AdminA, obj{"credential": c, "scm_branch": "main", "description": "d", "timeout": 9})
	path := projectsPath + p + "/"
	if n := e.launched(p); n != 1 {
		t.Fatalf("updates after create = %d", n)
	}
	// 與內容來源無關的修改不啟動 update。
	want(t, e.Do(&e.AdminA, http.MethodPatch, path, obj{"description": "x", "scm_update_on_launch": true}), http.StatusOK)
	if n := e.launched(p); n != 1 {
		t.Errorf("updates after an unrelated change = %d", n)
	}
	want(t, e.Do(&e.AdminA, http.MethodPatch, path, obj{"scm_branch": "dev"}), http.StatusOK)
	if n := e.launched(p); n != 2 {
		t.Errorf("updates after a new branch = %d", n)
	}
	// PUT 沒有送出的關聯保留，其他設為預設值。
	m := want(t, e.Do(&e.AdminA, http.MethodPut, path, obj{"name": "q", "scm_type": "git", "scm_url": repoURL}), http.StatusOK)
	if m["credential"] != float64(c) || m["organization"] != float64(e.OrgA.ID) || m["timeout"] != 0.0 || m["scm_branch"] != "" || m["scm_update_on_launch"] != false {
		t.Errorf("PUT = %v", m)
	}
}

func TestProjectPermissions(t *testing.T) {
	e := newProjectEnv(t)
	c := e.scm(e.OrgA.ID)
	p, _ := e.create(e.AdminA, obj{"credential": c})
	other, _ := e.create(e.Super, obj{"name": "other", "organization": e.OrgB.ID})
	path := projectsPath + p + "/"
	e.finish("successful")

	e.status(e.MemberA, http.MethodPost, projectsPath, e.body(obj{"name": "x"}), http.StatusForbidden, "")
	e.status(e.AdminA, http.MethodPost, projectsPath, e.body(obj{"name": "x", "organization": e.OrgB.ID}), http.StatusBadRequest, "Organization matching query")
	e.status(e.AdminA, http.MethodGet, projectsPath+other+"/", nil, http.StatusNotFound, "")
	e.status(e.AdminA, http.MethodPost, projectsPath+other+"/update/", nil, http.StatusNotFound, "")
	e.status(e.AdminA, http.MethodPatch, path, obj{"organization": e.OrgB.ID}, http.StatusBadRequest, "organization")
	e.status(e.Auditor, http.MethodPost, path+"update/", nil, http.StatusForbidden, "")
	e.status(e.Auditor, http.MethodDelete, path, nil, http.StatusForbidden, "")

	use, update, admin := e.User("use", false), e.User("update", false), e.User("admin", false)
	e.assign(rbac.ProjectUse, use, p)
	e.assign(rbac.ProjectUpdate, update, p)
	e.assign(rbac.ProjectAdmin, admin, p)
	if got := e.names(use, "projects/"); !slices.Equal(got, []string{"p"}) {
		t.Errorf("visible projects = %v", got)
	}
	e.status(use, http.MethodPost, path+"update/", nil, http.StatusForbidden, "")
	e.status(update, http.MethodPatch, path, obj{"description": "x"}, http.StatusForbidden, "")
	e.status(update, http.MethodPost, path+"update/", nil, http.StatusAccepted, "")
	e.finish("successful")

	// 網址中有帳號時需要 credential；credential 被刪除之後仍可以修改其他欄位。
	named, _ := e.create(e.Super, obj{"name": "named", "scm_url": "https://org@git.example.com/r", "credential": c})
	e.status(e.Super, http.MethodPatch, projectsPath+named+"/", obj{"credential": nil}, http.StatusBadRequest, "without a credential")
	if _, err := e.Pool.Exec(t.Context(), "UPDATE projects SET credential_id = NULL WHERE id = $1", num(named)); err != nil {
		t.Fatal(err)
	}
	want(t, e.Do(&e.Super, http.MethodPatch, projectsPath+named+"/", obj{"description": "x"}), http.StatusOK)

	// 不能使用 credential 的人不能把它送到其他網址，移除之後也不能加回來。
	want(t, e.Do(&admin, http.MethodPatch, path, obj{"description": "x", "scm_branch": "dev", "credential": c}), http.StatusOK)
	e.status(admin, http.MethodPatch, path, obj{"scm_url": "https://evil.example.com/r.git"}, http.StatusForbidden, "")
	env, _ := e.ee(e.Super, obj{"name": "global", "organization": nil})
	e.status(admin, http.MethodPatch, path, obj{"default_environment": num(env)}, http.StatusForbidden, "")
	want(t, e.Do(&admin, http.MethodPatch, path, obj{"scm_url": "https://other.example.com/r.git", "credential": nil}), http.StatusOK)
	e.status(admin, http.MethodPatch, path, obj{"credential": c}, http.StatusBadRequest, "credential") // 看不到
	e.assign(rbac.CredentialUse, admin, fmt.Sprint(c))
	want(t, e.Do(&admin, http.MethodPatch, path, obj{"credential": c}), http.StatusOK)
	want(t, e.Do(&admin, http.MethodPatch, path, obj{"default_environment": num(env)}), http.StatusOK)
}

// 移動 project 會讓新組織的管理者得到 job template 的執行權限。
func TestProjectMoveWithTemplates(t *testing.T) {
	e := newProjectEnv(t)
	p, _ := e.create(e.Super, nil)
	path := projectsPath + p + "/"
	e.finish("successful")
	typ := e.get(e.Super, "credential_types/?namespace=ssh")["results"].([]any)[0].(obj)["id"]
	cred, _ := e.post(e.Super, "credentials/", obj{"name": "m", "credential_type": typ, "organization": e.OrgA.ID, "inputs": obj{}})
	inv, _ := e.post(e.Super, "inventories/", obj{"name": "i", "organization": e.OrgA.ID})
	var tpl int64
	if err := e.Pool.QueryRow(t.Context(), `INSERT INTO job_templates (name, organization_id, project_id, inventory_id, playbook)
		VALUES ('t', $1, $2, $3, 'a.yml') RETURNING id`, e.OrgA.ID, num(p), num(inv)).Scan(&tpl); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Pool.Exec(t.Context(), "INSERT INTO job_template_credentials (job_template_id, credential_id) VALUES ($1, $2)", tpl, num(cred)); err != nil {
		t.Fatal(err)
	}
	mover := e.User("mover", false)
	e.assign(rbac.ProjectAdmin, mover, p)
	e.assign(rbac.OrganizationAdmin, mover, id(e.OrgB.ID))
	move := obj{"organization": e.OrgB.ID}
	organization := func() (org int64) {
		if err := e.Pool.QueryRow(t.Context(), "SELECT organization_id FROM job_templates WHERE id = $1", tpl).Scan(&org); err != nil {
			t.Fatal(err)
		}
		return org
	}
	// 三個權限少了任何一個都不行。其中 change_job_template 在移動之後會因為新組織的角色而有，所以要在移動之前檢查。
	grants := []struct{ role, id string }{{rbac.JobTemplateAdmin, id(tpl)}, {rbac.InventoryUse, inv}, {rbac.CredentialUse, cred}}
	for i, missing := range grants {
		u := e.User(fmt.Sprintf("mover%d", i), false)
		e.assign(rbac.ProjectAdmin, u, p)
		e.assign(rbac.OrganizationAdmin, u, id(e.OrgB.ID))
		for _, g := range grants {
			if g != missing {
				e.assign(g.role, u, g.id)
			}
		}
		e.status(u, http.MethodPatch, path, move, http.StatusForbidden, "")
		if organization() != e.OrgA.ID {
			t.Fatalf("the job template was moved without %s", missing.role)
		}
	}
	for _, g := range grants {
		e.assign(g.role, mover, g.id)
	}
	want(t, e.Do(&mover, http.MethodPatch, path, move), http.StatusOK)
	if organization() != e.OrgB.ID {
		t.Error("the job template was not moved")
	}
}

func TestProjectUpdateLaunch(t *testing.T) {
	e := newProjectEnv(t)
	p, _ := e.create(e.AdminA, nil)
	path := projectsPath + p + "/"
	if m := e.get(e.AdminA, "projects/"+p+"/update/"); m["can_update"] != true {
		t.Errorf("GET update = %v", m)
	}
	// 還沒結束時不能刪除 project 或它的組織。
	for _, u := range []string{path, v2 + "organizations/" + id(e.OrgA.ID) + "/"} {
		e.status(e.Super, http.MethodDelete, u, nil, http.StatusConflict, `"active_jobs"`)
	}
	rec := e.Do(&e.AdminA, http.MethodPost, path+"update/", nil)
	m := want(t, rec, http.StatusAccepted)
	u := id(int64(m["project_update"].(float64)))
	if got := rec.Header().Get("Location"); got != updatesPath+u+"/" {
		t.Errorf("Location = %q", got)
	}
	if got := keys(t, rec.Body.Bytes()); got[0] != "project_update" || got[1] != "id" || m["status"] != "pending" || m["launch_type"] != "manual" ||
		m["launched_by"].(obj)["name"] != "adminA" {
		t.Errorf("launched = %v", m)
	}

	rec = e.Do(&e.AdminA, http.MethodGet, updatesPath+u+"/", nil)
	m = want(t, rec, http.StatusOK)
	if got := keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, strings.Fields(`id type url related summary_fields created modified name description
		unified_job_template launch_type status execution_environment failed started finished canceled_on elapsed job_args job_cwd job_env
		job_explanation execution_node result_traceback event_processing_finished launched_by work_unit_id
		local_path scm_type scm_url scm_branch scm_refspec scm_clean scm_track_submodules scm_delete_on_update credential timeout scm_revision
		project job_type job_tags host_status_counts playbook_counts`)) {
		t.Errorf("detail keys = %v", got)
	}
	for name, l := range m["related"].(obj) {
		if rec := e.Do(&e.Super, http.MethodGet, l.(string), nil); rec.Code != http.StatusOK {
			t.Errorf("related %s = %d", name, rec.Code)
		}
	}
	for q, n := range map[string]float64{"?project=" + p: 2, "?project__name=p&status=pending": 2, "?created_by__username=adminA": 2, "?unified_job_template=0": 0} {
		if got := e.get(e.AdminA, "project_updates/"+q)["count"]; got != n {
			t.Errorf("%s: count = %v, want %v", q, got, n)
		}
	}
	e.status(e.Outsider, http.MethodGet, updatesPath+u+"/", nil, http.StatusNotFound, "")

	// 啟動它的人或能修改 project 的人可以取消。
	other, starter := e.User("other", false), e.User("starter", false)
	e.assign(rbac.ProjectUpdate, other, p)
	e.assign(rbac.ProjectUpdate, starter, p)
	mine := want(t, e.Do(&starter, http.MethodPost, path+"update/", nil), http.StatusAccepted)
	started := updatesPath + id(int64(mine["id"].(float64))) + "/"
	e.status(other, http.MethodPost, started+"cancel/", nil, http.StatusForbidden, "")
	e.status(starter, http.MethodPost, updatesPath+u+"/cancel/", nil, http.StatusForbidden, "")
	e.status(starter, http.MethodPost, started+"cancel/", nil, http.StatusAccepted, "")
	if m := e.get(starter, strings.TrimPrefix(started, v2)); m["status"] != "canceled" {
		t.Errorf("canceled = %v", m["status"])
	}
	if m := e.get(starter, strings.TrimPrefix(started, v2)+"cancel/"); m["can_cancel"] != false {
		t.Errorf("GET cancel = %v", m)
	}
	e.status(starter, http.MethodPost, started+"cancel/", nil, http.StatusMethodNotAllowed, "")

	e.status(starter, http.MethodDelete, started, nil, http.StatusForbidden, "")
	e.status(e.AdminA, http.MethodDelete, updatesPath+u+"/", nil, http.StatusConflict, `"active_jobs"`)
	e.finish("successful")
	e.status(e.AdminA, http.MethodDelete, updatesPath+u+"/", nil, http.StatusNoContent, "")
	e.status(e.AdminA, http.MethodGet, updatesPath+u+"/", nil, http.StatusNotFound, "")
	e.status(e.AdminA, http.MethodDelete, path, nil, http.StatusNoContent, "")
	if n := e.get(e.Super, "project_updates/")["count"]; n != 0.0 {
		t.Errorf("updates after deleting the project = %v", n)
	}
}
