package activityapi_test

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/elleryq/playcue/internal/api/apitest"
	"github.com/elleryq/playcue/internal/api/endpoint"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
)

type obj = map[string]any

// write 是一個寫入請求與預期的紀錄（"<操作> <物件類型>"，依寫入的順序）。prepare 建立請求需要的物件，
// 回傳路徑中的 key（路徑沒有 {key} 時忽略）與請求內容。
type write struct {
	prepare func(f *fixture) (key string, body any)
	want    []string
}

// fixture 提供每個案例自己的物件。
type fixture struct {
	*apitest.Env
	n int
}

func (f *fixture) name() string { f.n++; return fmt.Sprintf("x%d", f.n) }

func (f *fixture) user() identity.User        { f.T.Helper(); return f.User(f.name(), false) }
func (f *fixture) org() identity.Organization { f.T.Helper(); return f.Org(f.name()) }
func (f *fixture) team() identity.Team        { f.T.Helper(); return f.Team(f.name(), f.OrgA) }
func (f *fixture) role(name string) int64     { f.T.Helper(); return f.roleDefinition(name).ID }

func (f *fixture) memberID(org int64) int64 {
	f.T.Helper()
	u := f.user()
	f.Assign(rbac.OrganizationMember, u, &org)
	return u.ID
}

func (f *fixture) roleDefinition(name string) rbac.RoleDefinition {
	f.T.Helper()
	rd, err := f.RBAC.GetRoleDefinitionByName(f.T.Context(), name)
	if err != nil {
		f.T.Fatal(err)
	}
	return rd
}

func (f *fixture) customRole() rbac.RoleDefinition {
	f.T.Helper()
	org := rbac.TypeOrganization
	rd, err := f.RBAC.CreateRoleDefinition(f.T.Context(), nil, rbac.RoleDefinition{
		Name: f.name(), ContentType: &org, Permissions: []string{rbac.ViewOrganization},
	})
	if err != nil {
		f.T.Fatal(err)
	}
	return rd
}

func (f *fixture) token() string {
	f.T.Helper()
	id, _, err := auth.NewTokens(f.Pool, f.Settings).Create(f.T.Context(), &auth.Identity{User: f.Super}, auth.ScopeWrite, "")
	if err != nil {
		f.T.Fatal(err)
	}
	return apitest.ID(id)
}

// machine 是建立 Machine credential 的請求內容。
func (f *fixture) machine() obj {
	f.T.Helper()
	var typ int64
	if err := f.Pool.QueryRow(f.T.Context(), "SELECT id FROM credential_types WHERE namespace = 'ssh'").Scan(&typ); err != nil {
		f.T.Fatal(err)
	}
	return obj{"name": f.name(), "credential_type": typ, "inputs": obj{"password": "s3cret"}}
}

func (f *fixture) credential() (string, obj) {
	f.T.Helper()
	body := f.machine()
	body["organization"] = f.OrgA.ID
	if rec := f.Do(&f.Super, http.MethodPost, "/api/v2/credentials/", body); rec.Code != http.StatusCreated {
		f.T.Fatalf("create credential = %d %s", rec.Code, rec.Body)
	}
	return f.lastID("credentials"), body
}

// create 以 superuser 建立物件並回傳它的 id。
func (f *fixture) create(path string, body obj) string {
	f.T.Helper()
	m := apitest.Want(f.T, f.Do(&f.Super, http.MethodPost, "/api/v2/"+path+"/", body), http.StatusCreated)
	return apitest.ID(int64(m["id"].(float64)))
}

func (f *fixture) inventory() string {
	f.T.Helper()
	return f.create("inventories", obj{"name": f.name(), "organization": f.OrgA.ID})
}

func (f *fixture) ee(org int64) string {
	f.T.Helper()
	return f.create("execution_environments", obj{"name": f.name(), "image": "x", "organization": org})
}

func (f *fixture) group(inventory int64) string {
	f.T.Helper()
	return f.create("groups", obj{"name": f.name(), "inventory": inventory})
}

// project 建立 project 並結束自動啟動的 update。
func (f *fixture) project(org int64) string {
	f.T.Helper()
	p := f.create("projects", obj{"name": f.name(), "organization": org, "scm_type": "git", "scm_url": "https://git.example.com/r.git"})
	f.finishJobs()
	return p
}

func (f *fixture) finishJobs() {
	f.T.Helper()
	if _, err := f.Pool.Exec(f.T.Context(), "UPDATE unified_jobs SET status = 'successful', finished = now() WHERE finished IS NULL"); err != nil {
		f.T.Fatal(err)
	}
}

// projectUpdate 啟動新的 update 並回傳它的 id。
func (f *fixture) projectUpdate() string {
	f.T.Helper()
	p := f.project(f.OrgA.ID)
	apitest.Want(f.T, f.Do(&f.Super, http.MethodPost, "/api/v2/projects/"+p+"/update/", nil), http.StatusAccepted)
	return f.lastID("project_updates")
}

// template 建立使用新的 project 與 inventory 的 job template。
func (f *fixture) template(org int64) string {
	f.T.Helper()
	p := f.project(org)
	if _, err := f.Pool.Exec(f.T.Context(), "UPDATE projects SET playbook_files = '{site.yml}', scm_revision = 'abc' WHERE id = "+p); err != nil {
		f.T.Fatal(err)
	}
	return f.create("job_templates", obj{"name": f.name(), "project": num(p), "inventory": num(f.inventory()), "playbook": "site.yml"})
}

// job 啟動新的 job 並回傳它的 id。
func (f *fixture) job() string {
	f.T.Helper()
	apitest.Want(f.T, f.Do(&f.Super, http.MethodPost, "/api/v2/job_templates/"+f.template(f.OrgA.ID)+"/launch/", nil), http.StatusCreated)
	return f.lastID("jobs")
}

// command 執行新的 ad hoc command 並回傳它的 id。
func (f *fixture) command() string {
	f.T.Helper()
	return f.create("ad_hoc_commands", obj{"inventory": num(f.inventory()), "module_name": "ping"})
}

type hostKeys struct {
	host      string
	inventory int64
}

func (f *fixture) host() hostKeys {
	f.T.Helper()
	inv := f.inventory()
	return hostKeys{f.create("inventories/"+inv+"/hosts", obj{"name": f.name()}), num(inv)}
}

func num(id string) int64 { n, _ := strconv.ParseInt(id, 10, 64); return n }

// setting 回傳 settings/<分類>/ 的分類與改變設定的內容，每次的值都不同。
func (f *fixture) setting() (string, any) {
	f.n++
	return "jobs", obj{"MAX_CONCURRENT_JOBS": 100 + f.n}
}

// changedSetting 先修改設定，讓恢復預設值有改變。
func (f *fixture) changedSetting() (string, any) {
	f.T.Helper()
	category, body := f.setting()
	apitest.Want(f.T, f.Do(&f.Super, http.MethodPatch, "/api/v2/settings/"+category+"/", body), http.StatusOK)
	return category, nil
}

func (f *fixture) lastID(table string) string {
	f.T.Helper()
	var id int64
	if err := f.Pool.QueryRow(f.T.Context(), "SELECT max(id) FROM "+table).Scan(&id); err != nil {
		f.T.Fatal(err)
	}
	return apitest.ID(id)
}

func noKey(body func(f *fixture) any) func(*fixture) (string, any) {
	return func(f *fixture) (string, any) { return "", body(f) }
}

func renamed(id func(f *fixture) int64) func(*fixture) (string, any) {
	return func(f *fixture) (string, any) { return apitest.ID(id(f)), obj{"name": f.name(), "description": "d"} }
}

func deleted(id func(f *fixture) int64) func(*fixture) (string, any) {
	return func(f *fixture) (string, any) { return apitest.ID(id(f)), nil }
}

var (
	userID = func(f *fixture) int64 { return f.user().ID }
	orgID  = func(f *fixture) int64 { return f.org().ID }
	teamID = func(f *fixture) int64 { return f.team().ID }
	roleID = func(f *fixture) int64 { return f.customRole().ID }
)

// writes 是所有會寫入資料的端點（"<方法> <不含前綴的路徑>"）。兩套 API 的路徑相同時行為也相同，共用
// 一個案例；變體以 "#" 區分。
var writes = map[string]write{
	"POST users/": {noKey(func(f *fixture) any { return obj{"username": f.name(), "password": "pw"} }), []string{"create user"}},
	"PUT users/{key}/": {func(f *fixture) (string, any) {
		return apitest.ID(f.user().ID), obj{"username": f.name(), "email": "x@example.com"}
	}, []string{"update user"}},
	"PATCH users/{key}/": {func(f *fixture) (string, any) { return apitest.ID(f.user().ID), obj{"first_name": "X"} }, []string{"update user"}},
	"PATCH users/{key}/#password": {func(f *fixture) (string, any) {
		return apitest.ID(f.user().ID), obj{"last_name": "Y", "password": "new"}
	}, []string{"update user"}},
	"DELETE users/{key}/": {deleted(userID), []string{"delete user"}},

	"PUT settings/{category}/":    {(*fixture).setting, []string{"update setting"}},
	"PATCH settings/{category}/":  {(*fixture).setting, []string{"update setting"}},
	"DELETE settings/{category}/": {(*fixture).changedSetting, []string{"update setting"}},

	"POST organizations/":         {noKey(func(f *fixture) any { return obj{"name": f.name()} }), []string{"create organization"}},
	"PUT organizations/{key}/":    {renamed(orgID), []string{"update organization"}},
	"PATCH organizations/{key}/":  {renamed(orgID), []string{"update organization"}},
	"DELETE organizations/{key}/": {deleted(orgID), []string{"delete organization"}},
	"DELETE organizations/{key}/#teams": {func(f *fixture) (string, any) {
		o := f.org()
		f.Team("a", o)
		f.Team("b", o)
		return apitest.ID(o.ID), nil
	}, []string{"delete team", "delete team", "delete organization"}},

	"POST teams/": {noKey(func(f *fixture) any { return obj{"name": f.name(), "organization": f.OrgA.ID} }), []string{"create team"}},
	"PUT teams/{key}/": {func(f *fixture) (string, any) {
		return apitest.ID(f.team().ID), obj{"name": f.name(), "organization": f.OrgB.ID}
	}, []string{"update team"}},
	"PATCH teams/{key}/":  {renamed(teamID), []string{"update team"}},
	"DELETE teams/{key}/": {deleted(teamID), []string{"delete team"}},

	"POST tokens/":         {noKey(func(*fixture) any { return obj{"description": "t"} }), []string{"create token"}},
	"PUT tokens/{key}/":    {func(f *fixture) (string, any) { return f.token(), obj{"description": "new"} }, []string{"update token"}},
	"PATCH tokens/{key}/":  {func(f *fixture) (string, any) { return f.token(), obj{"scope": "read"} }, []string{"update token"}},
	"DELETE tokens/{key}/": {func(f *fixture) (string, any) { return f.token(), nil }, []string{"delete token"}},
	"POST users/{key}/tokens/": {func(f *fixture) (string, any) {
		return apitest.ID(f.Super.ID), obj{}
	}, []string{"create token"}},
	"POST users/{key}/personal_tokens/": {func(f *fixture) (string, any) {
		return apitest.ID(f.Super.ID), obj{}
	}, []string{"create token"}},

	"POST organizations/{key}/teams/": {func(f *fixture) (string, any) {
		return apitest.ID(f.OrgA.ID), obj{"name": f.name()}
	}, []string{"create team"}},
	"POST organizations/{key}/users/": {func(f *fixture) (string, any) {
		return apitest.ID(f.OrgA.ID), obj{"username": f.name(), "password": "pw"}
	}, []string{"create user", "associate user"}},
	"POST organizations/{key}/users/#associate": {func(f *fixture) (string, any) {
		return apitest.ID(f.OrgA.ID), obj{"id": f.user().ID}
	}, []string{"associate user"}},
	"POST organizations/{key}/users/#disassociate": {func(f *fixture) (string, any) {
		return apitest.ID(f.OrgA.ID), obj{"id": f.memberID(f.OrgA.ID), "disassociate": true}
	}, []string{"disassociate user"}},
	"POST organizations/{key}/admins/": {func(f *fixture) (string, any) {
		return apitest.ID(f.OrgA.ID), obj{"id": f.user().ID}
	}, []string{"associate user"}},
	"POST teams/{key}/users/": {func(f *fixture) (string, any) {
		return apitest.ID(f.team().ID), obj{"id": f.user().ID}
	}, []string{"associate user"}},

	"POST organizations/{key}/users/associate/":  {associate(orgID), []string{"associate user", "associate user"}},
	"POST organizations/{key}/admins/associate/": {associate(orgID), []string{"associate user", "associate user"}},
	"POST teams/{key}/users/associate/":          {associate(teamID), []string{"associate user", "associate user"}},
	"POST teams/{key}/admins/associate/":         {associate(teamID), []string{"associate user", "associate user"}},

	"POST organizations/{key}/users/disassociate/":  {disassociate(orgID, rbac.OrganizationMember), []string{"disassociate user"}},
	"POST organizations/{key}/admins/disassociate/": {disassociate(orgID, rbac.OrganizationAdmin), []string{"disassociate user"}},
	"POST teams/{key}/users/disassociate/":          {disassociate(teamID, rbac.TeamMember), []string{"disassociate user"}},
	"POST teams/{key}/admins/disassociate/":         {disassociate(teamID, rbac.TeamAdmin), []string{"disassociate user"}},

	"POST role_definitions/": {noKey(func(f *fixture) any {
		return obj{"name": f.name(), "content_type": "shared.organization", "permissions": []string{"shared.view_organization"}}
	}), []string{"create role_definition"}},
	"PUT role_definitions/{key}/": {func(f *fixture) (string, any) {
		return apitest.ID(roleID(f)), obj{"name": f.name(), "permissions": []string{"shared.view_organization", "shared.change_organization"}}
	}, []string{"update role_definition"}},
	"PATCH role_definitions/{key}/":  {renamed(roleID), []string{"update role_definition"}},
	"DELETE role_definitions/{key}/": {deleted(roleID), []string{"delete role_definition"}},

	"POST role_user_assignments/": {noKey(func(f *fixture) any {
		return obj{"role_definition": f.role(rbac.PlatformAuditor), "user": f.user().ID}
	}), []string{"associate user"}},
	"DELETE role_user_assignments/{key}/": {func(f *fixture) (string, any) {
		f.memberID(f.OrgA.ID)
		return f.lastID("role_user_assignments"), nil
	}, []string{"disassociate user"}},
	"POST role_team_assignments/": {noKey(func(f *fixture) any {
		return obj{"role_definition": f.customRole().ID, "team": f.team().ID, "object_id": apitest.ID(f.OrgB.ID)}
	}), []string{"associate team"}},
	"DELETE role_team_assignments/{key}/": {func(f *fixture) (string, any) {
		if _, err := f.RBAC.AssignTeam(f.T.Context(), nil, f.customRole().ID, f.team().ID, &f.OrgB.ID); err != nil {
			f.T.Fatal(err)
		}
		return f.lastID("role_team_assignments"), nil
	}, []string{"disassociate team"}},

	"POST credentials/": {noKey(func(f *fixture) any {
		body := f.machine()
		body["organization"] = f.OrgA.ID
		return body
	}), []string{"create credential"}},
	"POST credentials/#user": {noKey(func(f *fixture) any {
		body := f.machine()
		body["user"] = f.user().ID
		return body
	}), []string{"create credential", "associate user"}},
	"PUT credentials/{key}/": {func(f *fixture) (string, any) {
		key, body := f.credential()
		body["inputs"] = obj{"password": "new"}
		return key, body
	}, []string{"update credential"}},
	"PATCH credentials/{key}/": {func(f *fixture) (string, any) {
		key, _ := f.credential()
		return key, obj{"name": f.name()}
	}, []string{"update credential"}},
	"DELETE credentials/{key}/": {func(f *fixture) (string, any) {
		key, _ := f.credential()
		return key, nil
	}, []string{"delete credential"}},
	"DELETE organizations/{key}/#credentials": {func(f *fixture) (string, any) {
		body, o := f.machine(), f.org()
		body["organization"] = o.ID
		if rec := f.Do(&f.Super, http.MethodPost, "/api/v2/credentials/", body); rec.Code != http.StatusCreated {
			f.T.Fatalf("create credential = %d %s", rec.Code, rec.Body)
		}
		return apitest.ID(o.ID), nil
	}, []string{"delete credential", "delete organization"}},
	"POST organizations/{key}/credentials/": {func(f *fixture) (string, any) {
		return apitest.ID(f.OrgA.ID), f.machine()
	}, []string{"create credential"}},
	"POST teams/{key}/credentials/": {func(f *fixture) (string, any) {
		return apitest.ID(f.team().ID), f.machine()
	}, []string{"create credential", "associate team"}},
	"POST users/{key}/credentials/": {func(f *fixture) (string, any) {
		return apitest.ID(f.user().ID), f.machine()
	}, []string{"create credential", "associate user"}},

	"POST execution_environments/": {noKey(func(f *fixture) any { return obj{"name": f.name(), "image": "x"} }), []string{"create execution_environment"}},
	"PUT execution_environments/{key}/": {func(f *fixture) (string, any) {
		return f.ee(f.OrgA.ID), obj{"name": f.name(), "image": "y"}
	}, []string{"update execution_environment"}},
	"PATCH execution_environments/{key}/":  {func(f *fixture) (string, any) { return f.ee(f.OrgA.ID), obj{"pull": "never"} }, []string{"update execution_environment"}},
	"DELETE execution_environments/{key}/": {func(f *fixture) (string, any) { return f.ee(f.OrgA.ID), nil }, []string{"delete execution_environment"}},
	"DELETE organizations/{key}/#execution_environments": {func(f *fixture) (string, any) {
		o := f.org()
		f.ee(o.ID)
		return apitest.ID(o.ID), nil
	}, []string{"delete execution_environment", "delete organization"}},
	"PATCH organizations/{key}/#default_environment": {func(f *fixture) (string, any) {
		return apitest.ID(f.org().ID), obj{"default_environment": num(f.ee(f.OrgA.ID)), "description": "x"} // gateway 沒有 default_environment
	}, []string{"update organization"}},

	"POST projects/": {noKey(func(f *fixture) any {
		return obj{"name": f.name(), "organization": f.OrgA.ID, "scm_type": "git", "scm_url": "https://git.example.com/r.git"}
	}), []string{"create project"}},
	"PUT projects/{key}/": {func(f *fixture) (string, any) {
		return f.project(f.OrgA.ID), obj{"name": f.name(), "scm_type": "git", "scm_url": "https://git.example.com/new.git"}
	}, []string{"update project"}},
	"PATCH projects/{key}/":       {func(f *fixture) (string, any) { return f.project(f.OrgA.ID), obj{"name": f.name()} }, []string{"update project"}},
	"DELETE projects/{key}/":      {func(f *fixture) (string, any) { return f.project(f.OrgA.ID), nil }, []string{"delete project"}},
	"POST projects/{key}/update/": {func(f *fixture) (string, any) { return f.project(f.OrgA.ID), nil }, []string{"create project_update"}},
	"POST project_updates/{key}/cancel/": {func(f *fixture) (string, any) {
		return f.projectUpdate(), nil
	}, []string{"update project_update"}},
	"DELETE project_updates/{key}/": {func(f *fixture) (string, any) {
		u := f.projectUpdate()
		f.finishJobs()
		return u, nil
	}, []string{"delete project_update"}},
	"POST job_templates/": {noKey(func(f *fixture) any {
		p := f.project(f.OrgA.ID)
		if _, err := f.Pool.Exec(f.T.Context(), "UPDATE projects SET playbook_files = '{site.yml}' WHERE id = "+p); err != nil {
			f.T.Fatal(err)
		}
		return obj{"name": f.name(), "project": num(p), "inventory": num(f.inventory()), "playbook": "site.yml"}
	}), []string{"create job_template"}},
	"PUT job_templates/{key}/": {func(f *fixture) (string, any) {
		return f.template(f.OrgA.ID), obj{"name": f.name(), "extra_vars": "a: 1"}
	}, []string{"update job_template"}},
	"PATCH job_templates/{key}/":  {func(f *fixture) (string, any) { return f.template(f.OrgA.ID), obj{"name": f.name()} }, []string{"update job_template"}},
	"DELETE job_templates/{key}/": {func(f *fixture) (string, any) { return f.template(f.OrgA.ID), nil }, []string{"delete job_template"}},
	"POST job_templates/{key}/credentials/": {func(f *fixture) (string, any) {
		c, _ := f.credential()
		return f.template(f.OrgA.ID), obj{"id": num(c)}
	}, []string{"associate job_template"}},
	"POST job_templates/{key}/credentials/#remove": {func(f *fixture) (string, any) {
		c, _ := f.credential()
		t := f.template(f.OrgA.ID)
		if rec := f.Do(&f.Super, http.MethodPost, "/api/v2/job_templates/"+t+"/credentials/", obj{"id": num(c)}); rec.Code != http.StatusNoContent {
			f.T.Fatalf("add credential = %d %s", rec.Code, rec.Body)
		}
		return t, obj{"id": num(c), "disassociate": true}
	}, []string{"disassociate job_template"}},
	"POST job_templates/{key}/launch/": {func(f *fixture) (string, any) { return f.template(f.OrgA.ID), nil }, []string{"create job"}},
	"POST jobs/{key}/cancel/":          {func(f *fixture) (string, any) { return f.job(), nil }, []string{"update job"}},
	"POST jobs/{key}/relaunch/":        {func(f *fixture) (string, any) { return f.job(), nil }, []string{"create job"}},
	"DELETE jobs/{key}/": {func(f *fixture) (string, any) {
		j := f.job()
		f.finishJobs()
		return j, nil
	}, []string{"delete job"}},
	"POST ad_hoc_commands/": {noKey(func(f *fixture) any {
		return obj{"inventory": num(f.inventory()), "module_args": "uptime"}
	}), []string{"create ad_hoc_command"}},
	"POST inventories/{key}/ad_hoc_commands/": {func(f *fixture) (string, any) {
		return f.inventory(), obj{"module_name": "ping"}
	}, []string{"create ad_hoc_command"}},
	"POST ad_hoc_commands/{key}/cancel/":   {func(f *fixture) (string, any) { return f.command(), nil }, []string{"update ad_hoc_command"}},
	"POST ad_hoc_commands/{key}/relaunch/": {func(f *fixture) (string, any) { return f.command(), nil }, []string{"create ad_hoc_command"}},
	"DELETE ad_hoc_commands/{key}/": {func(f *fixture) (string, any) {
		c := f.command()
		f.finishJobs()
		return c, nil
	}, []string{"delete ad_hoc_command"}},
	"DELETE organizations/{key}/#job_templates": {func(f *fixture) (string, any) {
		o := f.org()
		f.template(o.ID)
		return apitest.ID(o.ID), nil
	}, []string{"delete project", "delete job_template", "delete organization"}},
	"DELETE organizations/{key}/#projects": {func(f *fixture) (string, any) {
		o := f.org()
		f.project(o.ID)
		return apitest.ID(o.ID), nil
	}, []string{"delete project", "delete organization"}},

	"POST inventories/": {noKey(func(f *fixture) any { return obj{"name": f.name(), "organization": f.OrgA.ID} }), []string{"create inventory"}},
	"PUT inventories/{key}/": {func(f *fixture) (string, any) {
		return f.inventory(), obj{"name": f.name(), "organization": f.OrgB.ID}
	}, []string{"update inventory"}},
	"PATCH inventories/{key}/":  {func(f *fixture) (string, any) { return f.inventory(), obj{"name": f.name()} }, []string{"update inventory"}},
	"DELETE inventories/{key}/": {func(f *fixture) (string, any) { return apitest.ID(f.host().inventory), nil }, []string{"delete inventory"}},
	"DELETE organizations/{key}/#inventories": {func(f *fixture) (string, any) {
		o := f.org()
		f.create("inventories", obj{"name": f.name(), "organization": o.ID})
		return apitest.ID(o.ID), nil
	}, []string{"delete inventory", "delete organization"}},
	"PUT inventories/{key}/variable_data/":   {func(f *fixture) (string, any) { return f.inventory(), obj{"a": 1} }, []string{"update inventory"}},
	"PATCH inventories/{key}/variable_data/": {func(f *fixture) (string, any) { return f.inventory(), obj{"a": 1} }, []string{"update inventory"}},
	"POST inventories/{key}/hosts/":          {func(f *fixture) (string, any) { return f.inventory(), obj{"name": f.name()} }, []string{"create host"}},
	"POST inventories/{key}/groups/":         {func(f *fixture) (string, any) { return f.inventory(), obj{"name": f.name()} }, []string{"create group"}},

	"POST hosts/": {noKey(func(f *fixture) any { return obj{"name": f.name(), "inventory": num(f.inventory())} }), []string{"create host"}},
	"PUT hosts/{key}/": {func(f *fixture) (string, any) {
		h := f.host()
		return h.host, obj{"name": f.name(), "inventory": h.inventory}
	}, []string{"update host"}},
	"PATCH hosts/{key}/":               {func(f *fixture) (string, any) { return f.host().host, obj{"enabled": false} }, []string{"update host"}},
	"DELETE hosts/{key}/":              {func(f *fixture) (string, any) { return f.host().host, nil }, []string{"delete host"}},
	"PUT hosts/{key}/variable_data/":   {func(f *fixture) (string, any) { return f.host().host, obj{"a": 1} }, []string{"update host"}},
	"PATCH hosts/{key}/variable_data/": {func(f *fixture) (string, any) { return f.host().host, obj{"a": 1} }, []string{"update host"}},
	"POST hosts/{key}/groups/":         {func(f *fixture) (string, any) { return f.host().host, obj{"name": f.name()} }, []string{"create group", "associate group"}},
	"POST hosts/{key}/groups/#associate": {func(f *fixture) (string, any) {
		h := f.host()
		return h.host, obj{"id": num(f.group(h.inventory))}
	}, []string{"associate group"}},

	"POST groups/": {noKey(func(f *fixture) any { return obj{"name": f.name(), "inventory": num(f.inventory())} }), []string{"create group"}},
	"PUT groups/{key}/": {func(f *fixture) (string, any) {
		inv := num(f.inventory())
		return f.group(inv), obj{"name": f.name(), "inventory": inv}
	}, []string{"update group"}},
	"PATCH groups/{key}/":               {func(f *fixture) (string, any) { return f.group(num(f.inventory())), obj{"name": f.name()} }, []string{"update group"}},
	"PUT groups/{key}/variable_data/":   {func(f *fixture) (string, any) { return f.group(num(f.inventory())), obj{"a": 1} }, []string{"update group"}},
	"PATCH groups/{key}/variable_data/": {func(f *fixture) (string, any) { return f.group(num(f.inventory())), obj{"a": 1} }, []string{"update group"}},
	"DELETE groups/{key}/": {func(f *fixture) (string, any) {
		h := f.host()
		g := f.group(h.inventory)
		f.create("groups/"+g+"/children", obj{"name": f.name()})
		f.create("groups/"+g+"/hosts", obj{"name": f.name()})
		return g, nil
	}, []string{"delete host", "delete group", "delete group"}},
	"POST groups/{key}/hosts/": {func(f *fixture) (string, any) { return f.group(num(f.inventory())), obj{"name": f.name()} }, []string{"create host", "associate group"}},
	"POST groups/{key}/hosts/#disassociate": {func(f *fixture) (string, any) {
		g := f.group(num(f.inventory()))
		return g, obj{"id": num(f.create("groups/"+g+"/hosts", obj{"name": f.name()})), "disassociate": true}
	}, []string{"disassociate group"}},
	"POST groups/{key}/children/": {func(f *fixture) (string, any) { return f.group(num(f.inventory())), obj{"name": f.name()} }, []string{"create group", "associate group"}},
	"POST groups/{key}/children/#disassociate": {func(f *fixture) (string, any) {
		g := f.group(num(f.inventory()))
		return g, obj{"id": num(f.create("groups/"+g+"/children", obj{"name": f.name()})), "disassociate": true}
	}, []string{"disassociate group"}},
}

func associate(object func(*fixture) int64) func(*fixture) (string, any) {
	return func(f *fixture) (string, any) {
		return apitest.ID(object(f)), obj{"instances": []int64{f.user().ID, f.user().ID}}
	}
}

func disassociate(object func(*fixture) int64, role string) func(*fixture) (string, any) {
	return func(f *fixture) (string, any) {
		id, u := object(f), f.user()
		f.Assign(role, u, &id)
		return apitest.ID(id), obj{"instances": []int64{u.ID}}
	}
}

// exempt 是不需要記錄的寫入端點與原因。
var exempt = map[string]string{
	"POST session/": "延長 session 的到期時間，不是資料的變更",
}

func isWrite(method string) bool { return method != http.MethodGet }

// writeEndpoints 建立測試環境，並回傳所有寫入的端點（"<方法> <路徑>" → 提供它的前綴）。只看得到經過
// endpoint.Register 的端點；直接掛在 mux 上的寫入路徑（目前只有登入與登出）要另外測試。
func writeEndpoints(t *testing.T) (*fixture, map[string][]string) {
	t.Helper()
	prefixes := []string{"/api/gateway/v1/", "/api/controller/v2/", "/api/v2/"}
	found := map[string][]string{}
	stop := endpoint.Observe(func(pattern string, methods []string) {
		for _, prefix := range prefixes {
			if path, ok := strings.CutPrefix(pattern, prefix); ok {
				for _, m := range slices.DeleteFunc(slices.Clone(methods), func(m string) bool { return !isWrite(m) }) {
					key := m + " " + strings.TrimSuffix(path, "{$}")
					found[key] = append(found[key], prefix)
				}
				return
			}
		}
		t.Errorf("endpoint %s has an unknown prefix", pattern)
	})
	defer stop()
	f := &fixture{Env: apitest.New(t)}
	stop()
	if len(found) < 30 {
		t.Fatalf("only %d write endpoints were observed", len(found))
	}
	return f, found
}

// 每個會寫入資料的端點都要有稽核紀錄（ADR 0033）。新增端點時要在 writes 或 exempt 加上它。
func TestEveryWriteIsRecorded(t *testing.T) {
	f, found := writeEndpoints(t)
	used := map[string]bool{}
	for _, key := range slices.Sorted(maps.Keys(found)) {
		if exempt[key] != "" {
			used[key] = true
			continue
		}
		var cases []string
		for name := range writes {
			if base, _, _ := strings.Cut(name, "#"); base == key {
				cases = append(cases, name)
				used[name] = true
			}
		}
		if len(cases) == 0 {
			t.Errorf("%s (%v) has no activity stream test", key, found[key])
		}
		slices.Sort(cases)
		for _, name := range cases {
			for _, prefix := range found[key] {
				t.Run(name+" "+prefix, func(t *testing.T) {
					f.T = t
					checkWrite(t, f, prefix, key, writes[name])
				})
			}
		}
	}
	for name := range writes {
		if !used[name] {
			t.Errorf("%s is not an endpoint", name)
		}
	}
	for name := range exempt {
		if !used[name] {
			t.Errorf("exempt %s is not an endpoint", name)
		}
	}
}

func checkWrite(t *testing.T, f *fixture, prefix, endpoint string, w write) {
	t.Helper()
	key, body := w.prepare(f)
	method, path, _ := strings.Cut(endpoint, " ")
	after := f.maxID()
	rec := f.Do(&f.Super, method, prefix+strings.NewReplacer("{key}", key, "{category}", key).Replace(path), body)
	if rec.Code >= 300 {
		t.Fatalf("status = %d; body = %s", rec.Code, rec.Body)
	}
	if got := f.recorded(after, f.Super.ID); !slices.Equal(got, w.want) {
		t.Errorf("activity = %v, want %v", got, w.want)
	}
}

func (f *fixture) maxID() int64 {
	f.T.Helper()
	var id int64
	if err := f.Pool.QueryRow(f.T.Context(), "SELECT COALESCE(max(id), 0) FROM activity_stream").Scan(&id); err != nil {
		f.T.Fatal(err)
	}
	return id
}

// recorded 回傳 id 大於 after 的紀錄，並確認操作者是 actor、節點是處理請求的節點。
func (f *fixture) recorded(after, actor int64) []string {
	f.T.Helper()
	rows, err := f.Pool.Query(f.T.Context(), `SELECT operation || ' ' || object_type, COALESCE(actor_id, 0), node
		FROM activity_stream WHERE id > $1 ORDER BY id`, after)
	if err != nil {
		f.T.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var what, node string
		var by int64
		if err := rows.Scan(&what, &by, &node); err != nil {
			f.T.Fatal(err)
		}
		if by != actor || node != "n" {
			f.T.Errorf("%s: actor = %d, node = %q", what, by, node)
		}
		out = append(out, what)
	}
	if err := rows.Err(); err != nil {
		f.T.Fatal(err)
	}
	return out
}

// 登入與登出不是 endpoint，另外檢查每個前綴。
func TestLoginAndLogoutAreRecorded(t *testing.T) {
	f := &fixture{Env: apitest.New(t)}
	login := func(prefix string, u identity.User, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		form := url.Values{"username": {u.Username}, "password": {apitest.Password}}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, prefix+"login/", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.RemoteAddr = "192.0.2.7:1234"
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		f.H.ServeHTTP(rec, req)
		if rec.Code != http.StatusFound {
			t.Fatalf("login = %d %s", rec.Code, rec.Body)
		}
		return rec
	}
	check := func(what string, after, actor int64, want ...string) {
		t.Helper()
		if got := f.recorded(after, actor); !slices.Equal(got, want) {
			t.Errorf("%s: activity = %v, want %v", what, got, want)
		}
	}
	for _, prefix := range []string{"/api/", "/api/controller/", "/api/gateway/v1/"} {
		after := f.maxID()
		cookie := login(prefix, f.MemberA).Result().Cookies()[0]
		check(prefix+" login", after, f.MemberA.ID, "create session")
		var addr string
		var subject int64
		if err := f.Pool.QueryRow(t.Context(), "SELECT changes->>'remote_addr', subject_user_id FROM activity_stream ORDER BY id DESC LIMIT 1").Scan(&addr, &subject); err != nil {
			t.Fatal(err)
		}
		if addr != "192.0.2.7:1234" || subject != f.MemberA.ID {
			t.Errorf("%s: remote_addr = %q, subject = %d", prefix, addr, subject)
		}

		// 重新登入時，舊的 session 等同登出。
		after = f.maxID()
		cookie = login(prefix, f.MemberA, cookie).Result().Cookies()[0]
		check(prefix+" login again", after, f.MemberA.ID, "create session", "delete session")

		after = f.maxID()
		logout := func() {
			t.Helper()
			if rec := f.Do(nil, http.MethodPost, prefix+"logout/", nil, "Cookie: "+cookie.Name+"="+cookie.Value); rec.Code != http.StatusFound {
				t.Fatalf("logout = %d", rec.Code)
			}
		}
		logout()
		check(prefix+" logout", after, f.MemberA.ID, "delete session")
		after = f.maxID()
		logout() // session 已經不存在
		check(prefix+" logout again", after, f.MemberA.ID)

		// 過期的 session 不算登出。
		cookie = login(prefix, f.MemberA).Result().Cookies()[0]
		if _, err := f.Pool.Exec(t.Context(), "UPDATE sessions SET expires = now() - interval '1 second'"); err != nil {
			t.Fatal(err)
		}
		after = f.maxID()
		logout()
		check(prefix+" expired logout", after, f.MemberA.ID)
	}
	// 登入失敗與 Basic 驗證不記錄。
	after := f.maxID()
	if rec := f.Do(nil, http.MethodPost, "/api/login/", obj{"username": "super", "password": "wrong"}); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong password = %d", rec.Code)
	}
	f.Do(&f.Super, http.MethodGet, "/api/v2/me/", nil)
	check("failed login", after, 0)
}

// 沒有改變任何內容的請求不記錄。
func TestNoChangeIsNotRecorded(t *testing.T) {
	f := &fixture{Env: apitest.New(t)}
	tm, token := f.team(), f.token()
	role := f.customRole()
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{"PATCH", "users/" + apitest.ID(f.MemberA.ID), obj{"username": "memberA"}},
		{"PATCH", "organizations/" + apitest.ID(f.OrgA.ID), obj{"name": "A"}},
		{"PATCH", "teams/" + apitest.ID(tm.ID), obj{"organization": f.OrgA.ID}},
		{"PATCH", "tokens/" + token, obj{"scope": "write"}},
		{"PATCH", "role_definitions/" + apitest.ID(role.ID), obj{"permissions": []string{"shared.view_organization"}}},
		{"POST", "organizations/" + apitest.ID(f.OrgA.ID) + "/users", obj{"id": f.MemberA.ID}},
		{"POST", "organizations/" + apitest.ID(f.OrgA.ID) + "/users", obj{"id": f.Outsider.ID, "disassociate": true}},
		{"POST", "role_user_assignments", obj{"role_definition": f.role(rbac.PlatformAuditor), "user": f.Auditor.ID}},
		{"PATCH", "users/" + apitest.ID(f.Auditor.ID), obj{"is_system_auditor": true}},
	} {
		after := f.maxID()
		if rec := f.Do(&f.Super, c.method, "/api/v2/"+c.path+"/", c.body); rec.Code >= 300 {
			t.Errorf("%s %s = %d %s", c.method, c.path, rec.Code, rec.Body)
		}
		if got := f.recorded(after, f.Super.ID); len(got) != 0 {
			t.Errorf("%s %s: activity = %v", c.method, c.path, got)
		}
	}
}

// 紀錄寫不進去時，變更也失敗：對 writes 的每個端點，以及不在其中的寫入路徑各執行一次。
func TestWriteFailsWithoutActivity(t *testing.T) {
	f, found := writeEndpoints(t)
	tables := []string{
		"users", "organizations", "execution_environments", "teams", "role_definitions", "role_definition_permissions", "role_user_assignments",
		"role_team_assignments", "tokens", "sessions", "credentials", "settings", "projects", "project_updates", "unified_jobs",
		"job_templates", "job_template_credentials", "jobs", "ad_hoc_commands",
	}
	snapshot := func() string {
		t.Helper()
		var all strings.Builder
		for _, table := range tables {
			var s *string
			if err := f.Pool.QueryRow(t.Context(), "SELECT string_agg(x::text, ',' ORDER BY x::text) FROM "+table+" x").Scan(&s); err != nil {
				t.Fatal(err)
			}
			if s != nil {
				all.WriteString(table + ": " + *s + "\n")
			}
		}
		return all.String()
	}
	exec := func(sql string) {
		t.Helper()
		if _, err := f.Pool.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	// check 在物件準備好之後執行：do 送出請求，期間寫不進任何紀錄。
	check := func(what string, do func() *httptest.ResponseRecorder) {
		t.Helper()
		before := snapshot()
		exec("ALTER TABLE activity_stream ADD CONSTRAINT broken CHECK (false) NOT VALID")
		rec := do()
		exec("ALTER TABLE activity_stream DROP CONSTRAINT broken")
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("%s = %d %s", what, rec.Code, rec.Body)
		}
		if got := snapshot(); got != before {
			t.Errorf("%s changed data without activity:\n%s\n%s", what, before, got)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(writes)) {
		base, _, _ := strings.Cut(name, "#")
		method, path, _ := strings.Cut(base, " ")
		key, body := writes[name].prepare(f)
		for _, prefix := range found[base] {
			check(name+" "+prefix, func() *httptest.ResponseRecorder {
				return f.Do(&f.Super, method, prefix+strings.NewReplacer("{key}", key, "{category}", key).Replace(path), body)
			})
		}
	}
	for _, on := range []bool{true, false} {
		u := f.user()
		if !on {
			f.Assign(rbac.PlatformAuditor, u, nil)
		}
		check(fmt.Sprintf("is_system_auditor %v", on), func() *httptest.ResponseRecorder {
			return f.Do(&f.Super, http.MethodPatch, "/api/v2/users/"+apitest.ID(u.ID)+"/", obj{"is_system_auditor": on})
		})
	}
	login := func() *httptest.ResponseRecorder {
		return f.Do(nil, http.MethodPost, "/api/login/", obj{"username": "super", "password": apitest.Password})
	}
	check("login", login)
	rec := login()
	if rec.Code != http.StatusFound {
		t.Fatalf("login = %d", rec.Code)
	}
	cookie := rec.Result().Cookies()[0]
	check("logout", func() *httptest.ResponseRecorder {
		return f.Do(nil, http.MethodPost, "/api/logout/", nil, "Cookie: "+cookie.Name+"="+cookie.Value)
	})
}

// concurrently 在另一個交易中執行 sql 後送出請求，等請求被它擋住才 commit，回傳請求的紀錄。
func (f *fixture) concurrently(method, path string, body any, sql string, args ...any) []string {
	f.T.Helper()
	after := f.maxID()
	tx, err := f.Pool.Begin(f.T.Context())
	if err != nil {
		f.T.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(f.T.Context(), sql, args...); err != nil {
		f.T.Fatal(err)
	}
	done := f.Async(&f.Super, method, path, body)
	f.WaitForLockWaiters(1)
	if err := tx.Commit(f.T.Context()); err != nil {
		f.T.Fatal(err)
	}
	if rec := f.Await(done); rec.Code >= 300 {
		f.T.Fatalf("%s %s = %d %s", method, path, rec.Code, rec.Body)
	}
	return f.recorded(after, f.Super.ID)
}

// 刪除組織時，同時移到其他組織的團隊沒有被刪除，不能留下刪除的紀錄。
func TestDeleteOrganizationWhileTeamMoves(t *testing.T) {
	f := &fixture{Env: apitest.New(t)}
	o := f.org()
	f.Team("stays", o)
	moved := f.Team("moves", o)
	got := f.concurrently("DELETE", "/api/v2/organizations/"+apitest.ID(o.ID)+"/", nil,
		"UPDATE teams SET organization_id = $1 WHERE id = $2", f.OrgB.ID, moved.ID)
	if want := []string{"delete team", "delete organization"}; !slices.Equal(got, want) {
		t.Errorf("activity = %v, want %v", got, want)
	}
}

// 舊值是鎖住之後讀出的：等待另一個修改完成後，記錄的是它寫入的值。
func TestOldValueIsReadAfterLock(t *testing.T) {
	f := &fixture{Env: apitest.New(t)}
	o, tm, u, role := f.org(), f.team(), f.user(), f.customRole()
	for _, c := range []struct{ path, table, column, id string }{
		{"tokens", "tokens", "description", f.token()},
		{"organizations", "organizations", "description", apitest.ID(o.ID)},
		{"teams", "teams", "description", apitest.ID(tm.ID)},
		{"users", "users", "first_name", apitest.ID(u.ID)},
		{"role_definitions", "role_definitions", "description", apitest.ID(role.ID)},
	} {
		f.concurrently("PATCH", "/api/v2/"+c.path+"/"+c.id+"/", obj{c.column: "after"}, "UPDATE "+c.table+" SET "+c.column+" = 'before' WHERE id = "+c.id)
		var got string
		if err := f.Pool.QueryRow(t.Context(), "SELECT changes::text FROM activity_stream ORDER BY id DESC LIMIT 1").Scan(&got); err != nil {
			t.Fatal(err)
		}
		if want := `{"` + c.column + `": ["before", "after"]}`; got != want {
			t.Errorf("%s changes = %s, want %s", c.path, got, want)
		}
	}
}

// 組織的管理者在組織下建立使用者，使用者離開組織或被刪除之後仍看得到建立的紀錄。
func TestCreatedInOrganization(t *testing.T) {
	f := &fixture{Env: apitest.New(t)}
	f.Setting("MANAGE_ORGANIZATION_AUTH", true)
	for _, path := range []string{"users/", "admins/"} {
		users := "/api/v2/organizations/" + apitest.ID(f.OrgA.ID) + "/" + path
		u := apitest.Want(t, f.Do(&f.Super, http.MethodPost, users, obj{"username": f.name(), "password": "pw"}), http.StatusCreated)
		id := apitest.ID(int64(u["id"].(float64)))
		for _, after := range []struct {
			method, path string
			body         any
		}{{"POST", users, obj{"id": u["id"], "disassociate": true}}, {"DELETE", "/api/v2/users/" + id + "/", nil}} {
			if rec := f.Do(&f.Super, after.method, after.path, after.body); rec.Code != http.StatusNoContent {
				t.Fatalf("%s %s = %d %s", after.method, after.path, rec.Code, rec.Body)
			}
			if got := f.list(f.AdminA, "/api/v2/activity_stream/?operation=create&user="+id); len(got) != 1 {
				t.Errorf("%s: after %s admin sees %d create entries, want 1", path, after.method, len(got))
			}
		}
	}
}

// 重設別人的密碼時撤銷的 token 各有一筆紀錄。
func TestPasswordResetRecordsTokens(t *testing.T) {
	f := &fixture{Env: apitest.New(t)}
	tokens := auth.NewTokens(f.Pool, f.Settings)
	for range 2 {
		if _, _, err := tokens.Create(t.Context(), &auth.Identity{User: f.MemberA}, auth.ScopeRead, "ci"); err != nil {
			t.Fatal(err)
		}
	}
	after := f.maxID()
	apitest.Want(t, f.Do(&f.Super, "PATCH", "/api/v2/users/"+strconv.FormatInt(f.MemberA.ID, 10)+"/", obj{"password": "new"}), http.StatusOK)
	if got, want := f.recorded(after, f.Super.ID), []string{"update user", "delete token", "delete token"}; !slices.Equal(got, want) {
		t.Errorf("activity = %v, want %v", got, want)
	}
}
