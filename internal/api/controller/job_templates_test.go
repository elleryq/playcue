package controller_test

import (
	"encoding/json"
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
	templates = v2 + "job_templates/"
	jobsURL   = v2 + "jobs/"
)

type jobEnv struct {
	*projectEnv
	project, inventory string
}

// newJobEnv 建立組織 A 已經同步過的 project 與 inventory。
func newJobEnv(t *testing.T) *jobEnv {
	e := &jobEnv{projectEnv: newProjectEnv(t)}
	e.project, _ = e.create(e.AdminA, nil)
	e.finish("successful")
	e.exec("UPDATE projects SET playbook_files = '{site.yml,other.yml}', scm_revision = 'abc'")
	e.inventory, _ = e.post(e.AdminA, "inventories/", obj{"name": "i", "organization": e.OrgA.ID})
	return e
}

func (e *jobEnv) exec(sql string, args ...any) {
	e.T.Helper()
	if _, err := e.Pool.Exec(e.T.Context(), sql, args...); err != nil {
		e.T.Fatal(err)
	}
}

func (e *jobEnv) body(extra obj) obj {
	out := obj{"name": "t", "project": num(e.project), "inventory": num(e.inventory), "playbook": "site.yml"}
	maps.Copy(out, extra)
	return out
}

func (e *jobEnv) template(extra obj) string {
	e.T.Helper()
	k, _ := e.post(e.AdminA, "job_templates/", e.body(extra))
	return k
}

func (e *jobEnv) machine(name string, inputs obj) int64 {
	e.T.Helper()
	typ := e.get(e.Super, "credential_types/?namespace=ssh")["results"].([]any)[0].(obj)["id"]
	c, _ := e.post(e.Super, "credentials/", obj{"name": name, "credential_type": typ, "organization": e.OrgA.ID, "inputs": inputs})
	return num(c)
}

func (e *jobEnv) launch(u identity.User, template string, body obj) obj {
	e.T.Helper()
	if body == nil {
		body = obj{}
	}
	return want(e.T, e.Do(&u, http.MethodPost, templates+template+"/launch/", body), http.StatusCreated)
}

func jobID(m obj) string { return id(int64(m["job"].(float64))) }

func TestJobTemplateRepresentation(t *testing.T) {
	e := newJobEnv(t)
	c := e.machine("m", obj{"username": "u"})
	rec := e.Do(&e.AdminA, http.MethodPost, templates, e.body(obj{"extra_vars": "a: 1\n", "job_slice_count": 1, "webhook_credential": nil}))
	m := want(t, rec, http.StatusCreated)
	if got := keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, strings.Fields(`id type url related summary_fields created modified name description
		job_type inventory project playbook scm_branch forks limit verbosity extra_vars job_tags force_handlers skip_tags start_at_task timeout
		use_fact_cache organization last_job_run last_job_failed next_job_run status execution_environment host_config_key
		ask_scm_branch_on_launch ask_diff_mode_on_launch ask_variables_on_launch ask_limit_on_launch ask_tags_on_launch
		ask_skip_tags_on_launch ask_job_type_on_launch ask_verbosity_on_launch ask_inventory_on_launch ask_credential_on_launch
		ask_execution_environment_on_launch ask_labels_on_launch ask_forks_on_launch ask_job_slice_count_on_launch ask_timeout_on_launch
		ask_instance_groups_on_launch survey_enabled become_enabled diff_mode allow_simultaneous custom_virtualenv job_slice_count
		webhook_service webhook_credential prevent_instance_group_fallback`)) {
		t.Errorf("keys = %v", got)
	}
	if m["type"] != "job_template" || m["status"] != "never updated" || m["job_type"] != "run" || m["extra_vars"] != "a: 1\n" ||
		m["organization"] != float64(e.OrgA.ID) {
		t.Errorf("created = %v", m)
	}
	k := id(int64(m["id"].(float64)))
	e.status(e.AdminA, http.MethodPost, templates+k+"/credentials/", obj{"id": c}, http.StatusNoContent, "")
	j := e.launch(e.AdminA, k, nil)
	m = e.get(e.AdminA, "job_templates/"+k+"/")
	sum := m["summary_fields"].(obj)
	if m["status"] != "pending" || len(sum["recent_jobs"].([]any)) != 1 || sum["credentials"].([]any)[0].(obj)["kind"] != "ssh" ||
		sum["project"].(obj)["status"] != "successful" || sum["inventory"].(obj)["name"] != "i" || sum["resolved_environment"] == nil {
		t.Errorf("after launch = %v", m)
	}
	e.finish("failed")
	m = e.get(e.AdminA, "job_templates/"+k+"/")
	if m["status"] != "failed" || m["last_job_failed"] != true || m["summary_fields"].(obj)["last_job"].(obj)["id"] != j["job"] {
		t.Errorf("after the job = %v", m)
	}
	for name, u := range m["related"].(obj) {
		if rec := e.Do(&e.Super, http.MethodGet, u.(string), nil); rec.Code != http.StatusOK {
			t.Errorf("related %s = %d", name, rec.Code)
		}
	}
	for _, path := range []string{
		"job_templates/?status=failed", "job_templates/?project__name=p", "job_templates/?last_job_failed=true", "job_templates/" + k + "/jobs/",
		"inventories/" + e.inventory + "/job_templates/", "organizations/" + id(e.OrgA.ID) + "/job_templates/", "job_templates/" + k + "/credentials/",
	} {
		if got := e.get(e.AdminA, path)["count"]; got != 1.0 {
			t.Errorf("%s: count = %v", path, got)
		}
	}
	if got := e.get(e.AdminA, "job_templates/t++A/")["id"]; got != m["id"] {
		t.Errorf("named URL = %v", got)
	}
}

func TestJobTemplateValidation(t *testing.T) {
	e := newJobEnv(t)
	hidden, _ := e.post(e.Super, "inventories/", obj{"name": "b", "organization": e.OrgB.ID})
	for _, tt := range []struct {
		body     obj
		contains string
	}{
		{obj{"playbook": "missing.yml"}, "Playbook not found for project."},
		{obj{"playbook": ""}, "Must select playbook for project."},
		{obj{"project": nil}, "project"},
		{obj{"inventory": nil}, "You must either set a default value or ask to prompt on launch."},
		{obj{"scm_branch": "dev"}, "Project does not allow overriding branch."},
		{obj{"job_type": "scan"}, "is not a valid choice"},
		{obj{"job_type": nil}, "job_type"},
		{obj{"verbosity": 6}, "verbosity"},
		{obj{"forks": -1}, "forks"},
		{obj{"forks": 1 << 40}, "forks"},
		{obj{"timeout": -1 << 40}, "timeout"},
		{obj{"extra_vars": "[1]"}, "extra_vars"},
		{obj{"name": ""}, "name"},
		{obj{"survey_enabled": true}, "not supported"},
		{obj{"use_fact_cache": true}, "not supported"},
		{obj{"job_slice_count": 2}, "not supported"},
		{obj{"webhook_service": "github"}, "not supported"},
		{obj{"host_config_key": "x"}, "not supported"},
		{obj{"ask_labels_on_launch": true}, "not supported"},
	} {
		e.status(e.Super, http.MethodPost, templates, e.body(tt.body), http.StatusBadRequest, tt.contains)
	}
	e.status(e.AdminA, http.MethodPost, templates, e.body(obj{"inventory": num(hidden)}), http.StatusBadRequest, "does not exist")
	k := e.template(obj{"inventory": nil, "ask_inventory_on_launch": true, "timeout": -1})
	e.status(e.AdminA, http.MethodPost, templates, e.body(nil), http.StatusBadRequest, "already exists")
	// PUT 沒有送出的 project、playbook 保留，其他設為預設值。
	m := want(t, e.Do(&e.AdminA, http.MethodPut, templates+k+"/", obj{"name": "t2", "inventory": num(e.inventory)}), http.StatusOK)
	if m["project"] != float64(num(e.project)) || m["playbook"] != "site.yml" || m["timeout"] != 0.0 || m["ask_inventory_on_launch"] != false {
		t.Errorf("PUT = %v", m)
	}
}

// 有管理權限、但不能使用 credential 的人只能修改不影響執行內容的欄位（ADR 0053）。
func TestJobTemplatePermissions(t *testing.T) {
	e := newJobEnv(t)
	c := e.machine("m", obj{"username": "u"})
	k := e.template(nil)
	e.status(e.AdminA, http.MethodPost, templates+k+"/credentials/", obj{"id": c}, http.StatusNoContent, "")
	u := e.User("jt", false)
	e.status(u, http.MethodGet, templates+k+"/", nil, http.StatusNotFound, "")
	e.assign(rbac.JobTemplateExecute, u, k)
	e.status(u, http.MethodPatch, templates+k+"/", obj{"name": "x"}, http.StatusForbidden, "")
	e.status(u, http.MethodDelete, templates+k+"/", nil, http.StatusForbidden, "")
	e.assign(rbac.JobTemplateAdmin, u, k)
	e.status(u, http.MethodPatch, templates+k+"/", obj{"name": "x", "limit": "web", "ask_limit_on_launch": true}, http.StatusOK, "")
	content := []obj{{"playbook": "other.yml"}, {"extra_vars": "a: 1"}, {"ask_variables_on_launch": true}, {"ask_inventory_on_launch": true}, {"become_enabled": true}}
	for _, b := range content {
		e.status(u, http.MethodPatch, templates+k+"/", b, http.StatusForbidden, "")
	}
	e.assign(rbac.ProjectUse, u, e.project)
	e.assign(rbac.InventoryUse, u, e.inventory)
	e.status(u, http.MethodPatch, templates+k+"/", content[0], http.StatusForbidden, "")
	// 加入需要 use_credential；移除只需要管理權限，而且不需要看得到。
	e.status(u, http.MethodPost, templates+k+"/credentials/", obj{"id": c}, http.StatusBadRequest, "")
	e.status(u, http.MethodPost, templates+k+"/credentials/", obj{"id": c, "disassociate": true}, http.StatusNoContent, "")
	for _, b := range content {
		e.status(u, http.MethodPatch, templates+k+"/", b, http.StatusOK, "")
	}

	// 只有 use_project 的人可以建立，成為它的管理者。
	v := e.User("creator", false)
	e.assign(rbac.ProjectUse, v, e.project)
	e.status(v, http.MethodPost, templates, e.body(obj{"name": "mine"}), http.StatusBadRequest, "Inventory matching query")
	created := want(t, e.Do(&v, http.MethodPost, templates, obj{
		"name": "mine", "project": num(e.project), "playbook": "site.yml", "ask_inventory_on_launch": true,
	}), http.StatusCreated)
	e.status(v, http.MethodDelete, templates+id(int64(created["id"].(float64)))+"/", nil, http.StatusNoContent, "")
	e.status(e.Outsider, http.MethodPost, templates, e.body(nil), http.StatusBadRequest, "Project matching query")
}

func TestLaunch(t *testing.T) {
	e := newJobEnv(t)
	k := e.template(obj{"extra_vars": "a: 1\nb: 2"})
	info := e.get(e.AdminA, "job_templates/"+k+"/launch/")
	if info["can_start_without_user_input"] != true || info["inventory_needed_to_start"] != false ||
		info["defaults"].(obj)["inventory"].(obj)["name"] != "i" || info["defaults"].(obj)["credentials"] != nil {
		t.Errorf("launch info = %v", info)
	}
	// 沒有開放的欄位忽略，列在 ignored_fields。
	rec := e.Do(&e.AdminA, http.MethodPost, templates+k+"/launch/", obj{"limit": "web", "extra_vars": obj{"a": 3}, "labels": []int{1}, "instance_groups": []int{}})
	m := want(t, rec, http.StatusCreated)
	if got := keys(t, rec.Body.Bytes())[:3]; !slices.Equal(got, []string{"job", "ignored_fields", "id"}) {
		t.Errorf("keys = %v", got)
	}
	ignored := m["ignored_fields"].(obj)
	if len(ignored) != 3 || ignored["limit"] != "web" || m["limit"] != "" || rec.Header().Get("Location") != jobsURL+jobID(m)+"/" {
		t.Errorf("launch = %v, Location %s", m, rec.Header().Get("Location"))
	}
	e.status(e.AdminA, http.MethodPatch, templates+k+"/", obj{
		"ask_limit_on_launch": true, "ask_variables_on_launch": true, "ask_credential_on_launch": true, "ask_inventory_on_launch": true,
		"ask_execution_environment_on_launch": true, "ask_verbosity_on_launch": true,
	}, http.StatusOK, "")
	for body, contains := range map[string]string{
		`{"extra_vars": null}`: "null", `{"extra_vars": [1]}`: "extra_vars", `{"extra_vars": "a: ["}`: "extra_vars", `{"extra_vars": {"a": ["\u0000"]}}`: "Null characters",
		`{"verbosity": 9}`: "verbosity", `{"credentials": [999]}`: "does not exist", `{"inventory": 999}`: "does not exist", `{"credentials": 1}`: "credentials",
		`{"credential_passwords": "s3cret"}`: "dictionary",
	} {
		rec := e.Do(&e.AdminA, http.MethodPost, templates+k+"/launch/", json.RawMessage(body))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), contains) || strings.Contains(rec.Body.String(), "s3cret") {
			t.Errorf("%s = %d %s", body, rec.Code, rec.Body)
		}
	}
	m = e.launch(e.AdminA, k, obj{"limit": "web", "extra_vars": "a: 3", "verbosity": 2})
	if m["limit"] != "web" || m["extra_vars"] != `{"a":3,"b":2}` || m["verbosity"] != 2.0 || len(m["ignored_fields"].(obj)) != 0 {
		t.Errorf("prompted = %v", m)
	}

	// 只有執行權限的人不能使用自己沒有權限的 inventory 與 credential。
	c := e.machine("ask", obj{"username": "u", "password": "ASK"})
	other, _ := e.post(e.AdminA, "inventories/", obj{"name": "other", "organization": e.OrgA.ID})
	u := e.User("runner", false)
	e.assign(rbac.JobTemplateExecute, u, k)
	e.launch(u, k, obj{"inventory_id": num(e.inventory)})
	e.status(u, http.MethodPost, templates+k+"/launch/", obj{"inventory": num(other)}, http.StatusBadRequest, "does not exist")
	e.status(u, http.MethodPost, templates+k+"/launch/", obj{"credentials": []int64{c}}, http.StatusBadRequest, "does not exist")
	e.status(e.Outsider, http.MethodPost, templates+k+"/launch/", nil, http.StatusNotFound, "")
	e.status(e.Auditor, http.MethodPost, templates+k+"/launch/", nil, http.StatusForbidden, "")
	e.status(e.Auditor, http.MethodPost, templates+k+"/launch/", obj{"inventory": num(other)}, http.StatusForbidden, "")

	// 啟動時輸入的密碼，兩種格式都接受，回應與紀錄中都沒有。
	e.status(e.AdminA, http.MethodPost, templates+k+"/launch/", obj{"credentials": []int64{c}}, http.StatusBadRequest, "ssh_password")
	for _, body := range []obj{{"credential_passwords": obj{"ssh_password": "s3cret"}}, {"ssh_password": "s3cret"}} {
		body["credentials"] = []int64{c}
		rec := e.Do(&e.AdminA, http.MethodPost, templates+k+"/launch/", body)
		m := want(t, rec, http.StatusCreated)
		if strings.Contains(rec.Body.String(), "s3cret") || !reflect.DeepEqual(m["passwords_needed_to_start"], []any{"ssh_password"}) {
			t.Errorf("launch with password = %s", rec.Body)
		}
	}
	var leaked int
	if err := e.Pool.QueryRow(t.Context(), "SELECT count(*) FROM activity_stream WHERE changes::text LIKE '%s3cret%'").Scan(&leaked); err != nil || leaked > 0 {
		t.Errorf("activity contains the password: %d, %v", leaked, err)
	}
}

func TestJobRepresentationAndCancel(t *testing.T) {
	e := newJobEnv(t)
	k := e.template(nil)
	u := e.User("runner", false)
	e.assign(rbac.JobTemplateExecute, u, k)
	j := jobID(e.launch(u, k, nil))
	rec := e.Do(&u, http.MethodGet, jobsURL+j+"/", nil)
	m := want(t, rec, http.StatusOK)
	if got := keys(t, rec.Body.Bytes()); !reflect.DeepEqual(got, strings.Fields(`id type url related summary_fields created modified name description
		unified_job_template launch_type status execution_environment failed started finished canceled_on elapsed job_args job_cwd job_env
		job_explanation execution_node result_traceback event_processing_finished launched_by work_unit_id job_type inventory project playbook
		scm_branch forks limit verbosity extra_vars job_tags force_handlers skip_tags start_at_task timeout use_fact_cache organization
		job_template passwords_needed_to_start allow_simultaneous artifacts scm_revision instance_group diff_mode job_slice_number
		job_slice_count webhook_service webhook_credential webhook_guid host_status_counts playbook_counts custom_virtualenv`)) {
		t.Errorf("keys = %v", got)
	}
	if m["type"] != "job" || m["launch_type"] != "manual" || m["job_template"] != float64(num(k)) || m["unified_job_template"] != float64(num(k)) {
		t.Errorf("job = %v", m)
	}
	for name, link := range m["related"].(obj) {
		if rec := e.Do(&e.Super, http.MethodGet, link.(string), nil); rec.Code != http.StatusOK {
			t.Errorf("related %s = %d", name, rec.Code)
		}
	}
	for _, q := range []string{"?status=pending", "?job_template=" + k, "?project__name=p", "?created_by__username=runner", "?name=t&order_by=-finished"} {
		if got := e.get(e.AdminA, "jobs/"+q)["count"]; got != 1.0 {
			t.Errorf("%s: count = %v", q, got)
		}
	}
	e.exec(`UPDATE jobs SET artifacts = '{"x": 1, "_ansible_no_log": true}'`)
	if got := e.get(u, "jobs/"+j+"/")["artifacts"]; got != "$hidden due to Ansible no_log flag$" {
		t.Errorf("artifacts = %v", got)
	}

	v := e.User("other", false)
	e.status(v, http.MethodGet, jobsURL+j+"/", nil, http.StatusNotFound, "")
	e.assign(rbac.JobTemplateExecute, v, k)
	e.status(v, http.MethodPost, jobsURL+j+"/cancel/", nil, http.StatusForbidden, "") // 不是啟動它的人
	e.status(e.AdminA, http.MethodDelete, jobsURL+j+"/", nil, http.StatusConflict, "")
	e.status(e.AdminA, http.MethodDelete, templates+k+"/", nil, http.StatusConflict, "")
	e.status(u, http.MethodPost, jobsURL+j+"/cancel/", nil, http.StatusAccepted, "")
	e.finish("canceled")
	e.status(u, http.MethodPost, jobsURL+j+"/cancel/", nil, http.StatusMethodNotAllowed, "")
	if got := e.get(u, "jobs/"+j+"/cancel/")["can_cancel"]; got != false {
		t.Errorf("can_cancel = %v", got)
	}
	e.status(u, http.MethodDelete, jobsURL+j+"/", nil, http.StatusForbidden, "")

	// job template 刪除之後由組織層級的權限決定。
	e.status(e.AdminA, http.MethodDelete, templates+k+"/", nil, http.StatusNoContent, "")
	e.status(u, http.MethodGet, jobsURL+j+"/", nil, http.StatusNotFound, "")
	adminB := e.User("adminB", false)
	e.Assign(rbac.OrganizationAdmin, adminB, &e.OrgB.ID)
	e.status(adminB, http.MethodGet, jobsURL+j+"/", nil, http.StatusNotFound, "")
	if m := e.get(e.AdminA, "jobs/"+j+"/"); m["job_template"] != nil || m["related"].(obj)["job_template"] != nil {
		t.Errorf("orphaned job = %v", m)
	}
	e.status(e.AdminA, http.MethodDelete, jobsURL+j+"/", nil, http.StatusNoContent, "")
}

func TestRelaunch(t *testing.T) {
	e := newJobEnv(t)
	k := e.template(obj{"ask_limit_on_launch": true, "ask_inventory_on_launch": true})
	other, _ := e.post(e.AdminA, "inventories/", obj{"name": "other", "organization": e.OrgA.ID})
	j := jobID(e.launch(e.AdminA, k, obj{"limit": "web", "inventory": num(other)}))
	if m := e.get(e.AdminA, "jobs/"+j+"/relaunch/"); m["retry_counts"] != "Relaunch by host status not available until job finishes running." {
		t.Errorf("relaunch info = %v", m)
	}
	e.status(e.AdminA, http.MethodPost, jobsURL+j+"/relaunch/", obj{"hosts": "failed"}, http.StatusBadRequest, "Wait until job finishes")
	e.status(e.AdminA, http.MethodPost, jobsURL+j+"/relaunch/", obj{"hosts": "x"}, http.StatusBadRequest, "is not a valid choice")
	e.finish("failed")
	if m := e.get(e.AdminA, "jobs/"+j+"/relaunch/"); !reflect.DeepEqual(m["retry_counts"], obj{"all": 0.0, "failed": 0.0}) {
		t.Errorf("relaunch info = %v", m)
	}
	m := want(t, e.Do(&e.AdminA, http.MethodPost, jobsURL+j+"/relaunch/", obj{"hosts": "all"}), http.StatusCreated)
	if m["launch_type"] != "relaunch" || m["limit"] != "web" || m["inventory"] != float64(num(other)) || m["ignored_fields"] != nil || jobID(m) == j {
		t.Errorf("relaunch = %v", m)
	}
	// 別人提供的 inventory 也要有使用權限；欄位不再開放時需要 change_job_template。
	u := e.User("runner", false)
	e.assign(rbac.JobTemplateExecute, u, k)
	e.status(u, http.MethodPost, jobsURL+j+"/relaunch/", nil, http.StatusForbidden, "")
	e.assign(rbac.InventoryUse, u, other)
	e.status(u, http.MethodPost, jobsURL+j+"/relaunch/", nil, http.StatusCreated, "")
	e.status(e.AdminA, http.MethodPatch, templates+k+"/", obj{"ask_limit_on_launch": false}, http.StatusOK, "")
	e.status(u, http.MethodPost, jobsURL+j+"/relaunch/", nil, http.StatusForbidden, "")
	e.status(e.AdminA, http.MethodPost, jobsURL+j+"/relaunch/", nil, http.StatusCreated, "")

	// job template 刪除之後複製原本的 job，需要組織層級的權限與使用內容的權限。
	e.finish("failed")
	e.status(e.AdminA, http.MethodDelete, templates+k+"/", nil, http.StatusNoContent, "")
	v := e.User("org-jt", false)
	e.Assign(rbac.OrganizationJobTemplateAdmin, v, &e.OrgA.ID)
	e.status(v, http.MethodPost, jobsURL+j+"/relaunch/", nil, http.StatusForbidden, "")
	e.assign(rbac.InventoryUse, v, other)
	e.status(v, http.MethodPost, jobsURL+j+"/relaunch/", nil, http.StatusForbidden, "")
	e.assign(rbac.ProjectUse, v, e.project)
	e.status(v, http.MethodPost, jobsURL+j+"/relaunch/", nil, http.StatusCreated, "")
}
