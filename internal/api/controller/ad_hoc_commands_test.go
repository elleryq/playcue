package controller_test

import (
	"context"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/elleryq/playcue/internal/api/apitest"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/settings"
)

const commandsURL = v2 + "ad_hoc_commands/"

func (e *jobEnv) run(u identity.User, extra obj) (string, obj) {
	e.T.Helper()
	body := obj{"inventory": num(e.inventory), "module_name": "ping"}
	maps.Copy(body, extra)
	return e.post(u, "ad_hoc_commands/", body)
}

func TestAdHocRepresentation(t *testing.T) {
	e := newJobEnv(t)
	c := e.machine("m", obj{"username": "u"})
	rec := e.Do(&e.AdminA, http.MethodPost, commandsURL, obj{
		"inventory": num(e.inventory), "credential": c, "module_args": "uptime", "limit": "web", "forks": 3, "verbosity": 1, "extra_vars": "a: 1\n",
		"become_enabled": true,
	})
	m := want(t, rec, http.StatusCreated)
	if got := keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, strings.Fields(`id type url related summary_fields created modified name
		launch_type status execution_environment failed started finished canceled_on elapsed job_args job_cwd job_env job_explanation execution_node
		result_traceback event_processing_finished launched_by work_unit_id job_type inventory limit credential module_name module_args forks
		verbosity extra_vars become_enabled diff_mode host_status_counts`)) {
		t.Errorf("keys = %v", got)
	}
	if got := relatedKeys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, strings.Fields("created_by stdout inventory credential events activity_stream cancel relaunch")) {
		t.Errorf("related = %v", got)
	}
	for k, v := range map[string]any{
		"name": "command", "module_name": "command", "module_args": "uptime", "job_type": "run", "status": "pending", "launch_type": "manual",
		"limit": "web", "forks": 3.0, "verbosity": 1.0, "extra_vars": "a: 1\n", "become_enabled": true, "diff_mode": false, "credential": float64(c),
	} {
		if !reflect.DeepEqual(m[k], v) {
			t.Errorf("%s = %v, want %v", k, m[k], v)
		}
	}
	key := id(int64(m["id"].(float64)))
	sum := m["summary_fields"].(obj)
	if sum["inventory"].(obj)["name"] != "i" || sum["credential"].(obj)["name"] != "m" || sum["created_by"] == nil {
		t.Errorf("summary_fields = %v", sum)
	}

	e.exec("INSERT INTO inventories (name, organization_id) VALUES ('other', $1)", e.OrgA.ID)
	if got := e.get(e.AdminA, "ad_hoc_commands/?inventory__name=i&module_name=command&search=uptime&created_by__username=adminA"); got["count"] != 1.0 {
		t.Errorf("list = %v", got)
	}
	if got := e.get(e.AdminA, "inventories/"+e.inventory+"/ad_hoc_commands/"); got["count"] != 1.0 {
		t.Errorf("inventory list = %v", got)
	}
	_, sub := e.post(e.AdminA, "inventories/"+e.inventory+"/ad_hoc_commands/", obj{"module_name": "ping", "inventory": 9999})
	if sub["inventory"] != float64(num(e.inventory)) {
		t.Errorf("created under inventory = %v", sub["inventory"])
	}
	// 稽核紀錄有參數的內容，沒有 extra_vars 的內容。
	act := e.get(e.AdminA, "ad_hoc_commands/"+key+"/activity_stream/")["results"].([]any)[0].(obj)
	changes := act["changes"].(obj)
	if changes["module_args"] != "uptime" || strings.Contains(string(apitest.MustJSON(t, act)), "a: 1") || act["summary_fields"].(obj)["ad_hoc_command"] == nil {
		t.Errorf("activity = %v", act)
	}
	if _, ok := changes["extra_vars"]; !ok {
		t.Errorf("extra_vars is not recorded: %v", changes)
	}
}

func TestAdHocValidation(t *testing.T) {
	e := newJobEnv(t)
	vault := func() int64 {
		typ := e.get(e.Super, "credential_types/?namespace=vault")["results"].([]any)[0].(obj)["id"]
		c, _ := e.post(e.Super, "credentials/", obj{"name": "v", "credential_type": typ, "organization": e.OrgA.ID, "inputs": obj{"vault_password": "x"}})
		return num(c)
	}()
	e.Setting(settings.MaxForks, 10)
	for _, c := range []struct {
		body  obj
		field string
	}{
		{obj{"inventory": nil}, "inventory"},
		{obj{"inventory": 9999}, "inventory"},
		{obj{"job_type": "scan"}, "job_type"},
		{obj{"module_name": "raw"}, "module_name"},
		{obj{"module_name": ""}, "module_name"},
		{obj{"module_name": "ansible.builtin.ping"}, "module_name"},
		{obj{"module_name": "command"}, "module_args"},
		{obj{"module_name": "shell", "module_args": ""}, "module_args"},
		{obj{"module_args": "{{ lookup('env', 'HOME') }}"}, "module_args"},
		{obj{"module_args": `{"data": "\u007b\u007b x }}"}`}, "module_args"},
		{obj{"limit": "web,@/etc/passwd"}, "limit"},
		{obj{"forks": 11}, "forks"},
		{obj{"forks": -1}, "forks"},
		{obj{"verbosity": 6}, "verbosity"},
		{obj{"extra_vars": "["}, "extra_vars"},
		{obj{"extra_vars": "ansible_host: evil"}, "extra_vars"},
		{obj{"extra_vars": `{"inventory_hostname": "evil"}`}, "extra_vars"},
		{obj{"credential": vault}, "credential"},
		{obj{"credential": 9999}, "credential"},
		{obj{"execution_environment": 9999}, "execution_environment"},
	} {
		body := obj{"inventory": num(e.inventory), "module_name": "ping"}
		maps.Copy(body, c.body)
		m := want(t, e.Do(&e.Super, http.MethodPost, commandsURL, body), http.StatusBadRequest)
		if m[c.field] == nil || len(m) != 1 {
			t.Errorf("%v: errors = %v, want %s", c.body, m, c.field)
		}
	}
	e.Setting(settings.AllowJinjaInExtraVars, "always")
	e.run(e.AdminA, obj{"module_args": "data={{ x }}"})
	e.Setting(settings.AdHocCommands, []string{"raw"})
	e.run(e.AdminA, obj{"module_name": "raw", "module_args": "id"})
	if rec := e.Do(&e.Super, http.MethodPatch, commandsURL+"1/", obj{"limit": "x"}); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("PATCH = %d", rec.Code)
	}

	e.exec("INSERT INTO hosts (name, inventory_id) SELECT 'h' || n, $1 FROM generate_series(1, 2) n", num(e.inventory))
	e.exec("UPDATE organizations SET max_hosts = 1 WHERE id = $1", e.OrgA.ID)
	want(t, e.Do(&e.AdminA, http.MethodPost, commandsURL, obj{"inventory": num(e.inventory), "module_name": "raw"}), http.StatusForbidden)
}

func TestAdHocPermissions(t *testing.T) {
	e := newJobEnv(t)
	inv := num(e.inventory)
	c := e.machine("m", obj{"username": "u"})
	reader, runner := e.User("reader", false), e.User("runner", false)
	e.Assign(rbac.InventoryRead, reader, &inv)
	e.Assign(rbac.InventoryUse, reader, &inv)
	e.Assign(rbac.InventoryAdhoc, runner, &inv)
	status := func(u identity.User, method, path string, body any, code int) {
		t.Helper()
		if rec := e.Do(&u, method, v2+path, body); rec.Code != code {
			t.Errorf("%s %s as %s = %d, want %d: %s", method, path, u.Username, rec.Code, code, rec.Body)
		}
	}
	ping := obj{"inventory": inv, "module_name": "ping"}
	list := "inventories/" + e.inventory + "/ad_hoc_commands/"
	status(reader, http.MethodPost, "ad_hoc_commands/", ping, 403)
	status(reader, http.MethodPost, "ad_hoc_commands/", obj{}, 403)
	status(reader, http.MethodPost, list, obj{"module_name": "ping"}, 403)
	status(e.Outsider, http.MethodPost, "ad_hoc_commands/", ping, 400) // 看不到的 inventory 與不存在相同
	status(e.Outsider, http.MethodPost, list, ping, 404)
	status(e.Auditor, http.MethodPost, "ad_hoc_commands/", ping, 403)
	status(runner, http.MethodPost, "ad_hoc_commands/", obj{"inventory": inv, "module_name": "ping", "credential": c}, 400)
	typ := rbac.TypeCredential
	view, err := e.RBAC.CreateRoleDefinition(t.Context(), nil, rbac.RoleDefinition{Name: "view", ContentType: &typ, Permissions: []string{rbac.ViewCredential}})
	if err != nil {
		t.Fatal(err)
	}
	e.Assign(view.Name, e.MemberA, &c)
	e.Assign(rbac.InventoryAdhoc, e.MemberA, &inv)
	status(e.MemberA, http.MethodPost, "ad_hoc_commands/", obj{"inventory": inv, "module_name": "ping", "credential": c}, 403)
	status(e.MemberA, http.MethodPost, list, obj{"module_name": "ping", "credential": c}, 403)

	admins, _ := e.run(e.AdminA, obj{"credential": c})
	own, _ := e.run(runner, nil)
	status(reader, http.MethodGet, "ad_hoc_commands/"+own+"/", nil, 200)
	status(e.Outsider, http.MethodGet, "ad_hoc_commands/"+own+"/", nil, 404)
	status(reader, http.MethodPost, "ad_hoc_commands/"+own+"/relaunch/", obj{}, 403)
	status(runner, http.MethodPost, "ad_hoc_commands/"+admins+"/relaunch/", obj{}, 403) // 沒有 credential 的權限
	status(reader, http.MethodPost, "ad_hoc_commands/"+own+"/cancel/", nil, 403)
	status(runner, http.MethodPost, "ad_hoc_commands/"+admins+"/cancel/", nil, 403)
	status(runner, http.MethodPost, "ad_hoc_commands/"+own+"/cancel/", nil, 202)
	status(runner, http.MethodPost, "ad_hoc_commands/"+own+"/cancel/", nil, 405)
	status(runner, http.MethodDelete, "ad_hoc_commands/"+own+"/", nil, 403)
	status(e.AdminA, http.MethodDelete, "ad_hoc_commands/"+own+"/", nil, 204)

	// 還沒結束時，使用的物件與紀錄都不能刪除。
	for _, p := range []string{"ad_hoc_commands/" + admins + "/", "inventories/" + e.inventory + "/", "credentials/" + id(c) + "/", "organizations/" + id(e.OrgA.ID) + "/"} {
		status(e.Super, http.MethodDelete, p, nil, 409)
	}
	e.finish("successful")
	status(e.Super, http.MethodDelete, "credentials/"+id(c)+"/", nil, 204)
	m := want(t, e.Do(&e.AdminA, http.MethodPost, commandsURL+admins+"/relaunch/", obj{}), http.StatusBadRequest)
	if m["credential"] == nil {
		t.Errorf("relaunch without the credential = %v", m)
	}
	status(e.Super, http.MethodDelete, "inventories/"+e.inventory+"/", nil, 204)
	status(runner, http.MethodGet, "ad_hoc_commands/"+admins+"/", nil, 404)
	status(e.AdminA, http.MethodPost, "ad_hoc_commands/"+admins+"/relaunch/", obj{}, 400)
	status(e.AdminA, http.MethodGet, "ad_hoc_commands/"+admins+"/", nil, 200)
	status(e.AdminA, http.MethodDelete, "ad_hoc_commands/"+admins+"/", nil, 204)
}

func TestAdHocPasswordsAndRelaunch(t *testing.T) {
	e := newJobEnv(t)
	c := e.machine("ask", obj{"username": "u", "password": "ASK", "become_password": "ASK"})
	body := obj{"inventory": num(e.inventory), "module_name": "ping", "credential": c, "ssh_password": "hunter2"}
	m := want(t, e.Do(&e.AdminA, http.MethodPost, commandsURL, body), http.StatusBadRequest)
	if !reflect.DeepEqual(m["passwords_needed_to_start"], []any{"become_password"}) {
		t.Errorf("errors = %v", m)
	}
	body["become_password"] = "b3come"
	rec := e.Do(&e.AdminA, http.MethodPost, commandsURL, body)
	want(t, rec, http.StatusCreated)
	if s := rec.Body.String(); strings.Contains(s, "hunter2") || strings.Contains(s, "b3come") {
		t.Errorf("response contains a password: %s", s)
	}
	stored := func() (n int) {
		t.Helper()
		if err := e.Pool.QueryRow(t.Context(), "SELECT count(*) FROM job_passwords").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if stored() != 1 {
		t.Errorf("job_passwords = %d", stored())
	}
	e.finish("successful")
	if stored() != 0 {
		t.Error("passwords were not deleted when the command finished")
	}

	old := id(int64(e.get(e.AdminA, "ad_hoc_commands/")["results"].([]any)[0].(obj)["id"].(float64)))
	if got := e.get(e.AdminA, "ad_hoc_commands/"+old+"/relaunch/"); !reflect.DeepEqual(got, obj{"passwords_needed_to_start": []any{"become_password", "ssh_password"}}) {
		t.Errorf("relaunch info = %v", got)
	}
	want(t, e.Do(&e.AdminA, http.MethodPost, commandsURL+old+"/relaunch/", obj{}), http.StatusBadRequest)
	rec = e.Do(&e.AdminA, http.MethodPost, commandsURL+old+"/relaunch/", obj{"ssh_password": "x", "become_password": "y", "module_args": "ignored"})
	m = want(t, rec, http.StatusCreated)
	if m["ad_hoc_command"] != m["id"] || id(int64(m["id"].(float64))) == old || m["module_args"] != "" || !strings.HasSuffix(rec.Header().Get("Location"), "/ad_hoc_commands/"+id(int64(m["id"].(float64)))+"/") {
		t.Errorf("relaunch = %v, Location = %s", m, rec.Header().Get("Location"))
	}
	e.Setting(settings.AdHocCommands, []string{"setup"})
	m = want(t, e.Do(&e.AdminA, http.MethodPost, commandsURL+old+"/relaunch/", obj{"ssh_password": "x", "become_password": "y"}), http.StatusBadRequest)
	if m["module_name"] == nil {
		t.Errorf("relaunch with a module that is no longer allowed = %v", m)
	}
}

// 刪除組織時先鎖住組織，再鎖住它的 credential；同時啟動 ad hoc command 或 job 時不可以 deadlock。
func TestLaunchWhileDeletingOrganization(t *testing.T) {
	e := newJobEnv(t)
	c := e.machine("m", obj{"username": "u"})
	tpl := e.template(nil)
	want(t, e.Do(&e.AdminA, http.MethodPost, templates+tpl+"/credentials/", obj{"id": c}), http.StatusNoContent)
	orphan := jobID(e.launch(e.AdminA, tpl, nil))
	e.exec("UPDATE jobs SET job_template_id = NULL")
	for _, r := range []struct {
		path string
		body obj
	}{
		{commandsURL, obj{"inventory": num(e.inventory), "module_name": "ping", "credential": c}},
		{templates + tpl + "/launch/", obj{}},
		{jobsURL + orphan + "/relaunch/", obj{}},
	} {
		ctx := t.Context()
		tx, err := e.Pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, "SELECT 1 FROM organizations WHERE id = $1 FOR UPDATE", e.OrgA.ID); err != nil {
			t.Fatal(err)
		}
		done := e.Async(&e.AdminA, http.MethodPost, r.path, r.body)
		e.WaitForLockWaiters(1)
		if _, err := tx.Exec(ctx, "SELECT 1 FROM credentials WHERE id = $1 FOR UPDATE", c); err != nil {
			t.Errorf("%s: lock the credential: %v", r.path, err)
		}
		if err := tx.Rollback(context.WithoutCancel(ctx)); err != nil {
			t.Fatal(err)
		}
		if rec := e.Await(done); rec.Code != http.StatusCreated {
			t.Errorf("%s = %d %s", r.path, rec.Code, rec.Body)
		}
	}
}
