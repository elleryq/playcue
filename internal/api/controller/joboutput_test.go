package controller_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/api/apitest"
	"github.com/elleryq/playcue/internal/api/controller"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core/adhoc"
	"github.com/elleryq/playcue/internal/core/executionenv"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/inventory"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/core/jobtemplate"
	"github.com/elleryq/playcue/internal/core/project"
	"github.com/elleryq/playcue/internal/core/rbac"
)

type outputEnv struct {
	*apitest.Env
	mux      *http.ServeMux
	workerID int64
	hosts    map[string]int64
}

func newOutputEnv(t *testing.T) *outputEnv {
	t.Helper()
	e := &outputEnv{Env: apitest.New(t), mux: http.NewServeMux(), hosts: map[string]int64{}}
	s := &controller.Server{
		DB: e.Pool, RBAC: e.RBAC, Users: e.IDs, Settings: e.Settings, Credentials: e.Credentials,
		Projects: project.New(e.Pool), Environments: executionenv.New(e.Pool, e.Credentials, e.Settings), Logger: slog.New(slog.DiscardHandler),
		AdHocCommands: adhoc.New(e.Pool, nil, e.Settings),
		JobTemplates:  jobtemplate.New(e.Pool, nil, e.Settings), Inventories: inventory.New(e.Pool),
	}
	s.Register(e.mux, "/api/v2/")
	e.scan(&e.workerID, "INSERT INTO workers (name) VALUES ('w') RETURNING id")
	var web int64
	e.scan(&web, `WITH i AS (INSERT INTO inventories (name, organization_id) VALUES ('inv', $1) RETURNING id)
		INSERT INTO hosts (name, description, inventory_id) SELECT 'web', 'd', id FROM i RETURNING id`, e.OrgA.ID)
	e.hosts["web"] = web
	return e
}

func (e *outputEnv) scan(dst any, sql string, args ...any) {
	e.T.Helper()
	if err := e.Pool.QueryRow(e.T.Context(), sql, args...).Scan(dst); err != nil {
		e.T.Fatal(err)
	}
}

// run 建立組織 A 執行中的工作並寫入 inputs，再結束它。
func (e *outputEnv) run(typ job.Type, inputs ...job.EventInput) job.Job {
	e.T.Helper()
	ctx := e.T.Context()
	var j job.Job
	err := pgx.BeginFunc(ctx, e.Pool, func(tx pgx.Tx) (err error) {
		if j, err = job.Create(ctx, tx, nil, job.Params{Type: typ, Name: "demo", OrganizationID: &e.OrgA.ID}); err != nil {
			return err
		}
		if typ == job.TypeProjectUpdate {
			if _, err = tx.Exec(ctx, `WITH p AS (INSERT INTO projects (name, organization_id, scm_url) VALUES ('demo', $2, 'https://git.example.com/r')
				RETURNING *) INSERT INTO project_updates (id, project_id, scm_type, scm_url, scm_branch, scm_refspec, scm_clean, scm_delete_on_update, timeout)
				SELECT $1, id, scm_type, scm_url, scm_branch, scm_refspec, scm_clean, scm_delete_on_update, timeout FROM p`, j.ID, e.OrgA.ID); err != nil {
				return err
			}
		}
		if typ == job.TypeJob {
			if _, err = tx.Exec(ctx, `INSERT INTO jobs (id, job_type, playbook, scm_branch, forks, host_limit, verbosity, extra_vars, job_tags,
				skip_tags, start_at_task, force_handlers, become_enabled, diff_mode, allow_simultaneous, timeout, credential_count)
				VALUES ($1, 'run', 'site.yml', '', 0, '', 0, '', '', '', '', false, false, false, false, 0, 0)`, j.ID); err != nil {
				return err
			}
		}
		if typ == job.TypeAdHocCommand {
			if _, err = tx.Exec(ctx, `INSERT INTO ad_hoc_commands (id, job_type, inventory_id, has_credential, host_limit, module_name, module_args,
				forks, verbosity, extra_vars, become_enabled, diff_mode)
				SELECT $1, 'run', min(id), false, '', 'ping', '', 0, 0, '', false, false FROM inventories`, j.ID); err != nil {
				return err
			}
		}
		if err = job.Start(ctx, tx, j.ID); err != nil {
			return err
		}
		return job.Assign(ctx, tx, j, "exec", e.workerID, "w")
	})
	if err == nil {
		j, err = job.Claim(ctx, e.Pool, j.ID, e.workerID, "u"+apitest.ID(j.ID))
	}
	if err == nil {
		err = job.PrepareEvents(ctx, e.Pool, j)
	}
	events := make([]job.Event, len(inputs))
	for i, in := range inputs {
		if err == nil {
			in.Counter, in.Created = int64(i+1), time.Now()
			in.StartLine, in.EndLine = int64(i), int64(i+1)
			events[i], err = job.NewEvent(in, e.hosts)
		}
	}
	if err == nil {
		err = job.SaveEvents(ctx, e.Pool, j, e.workerID, events)
	}
	if err == nil {
		err = job.Finish(ctx, e.Pool, j.ID, e.workerID, job.Outcome{Status: job.Successful}, nil)
	}
	if err != nil {
		e.T.Fatal(err)
	}
	return j
}

func (e *outputEnv) get(u identity.User, path string, headers ...string) *httptest.ResponseRecorder {
	return e.do(http.MethodGet, u, path, headers...)
}

func (e *outputEnv) do(method string, u identity.User, path string, headers ...string) *httptest.ResponseRecorder {
	e.T.Helper()
	r := httptest.NewRequestWithContext(auth.NewContext(e.T.Context(), auth.State{Identity: &auth.Identity{User: u}}), method, path, nil)
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, r)
	return rec
}

func playbookRun() []job.EventInput {
	long := "\x1b[0;32m" + strings.Repeat("x", 2000) + "\x1b[0m"
	n := json.Number("1")
	return []job.EventInput{
		{Event: "playbook_on_play_start", UUID: "play", Stdout: long, Data: map[string]any{"play": "all"}},
		{Event: "playbook_on_task_start", UUID: "task", ParentUUID: "play", Stdout: "TASK\r\nx", Data: map[string]any{"task": "t"}},
		{Event: "runner_on_ok", UUID: "ok", ParentUUID: "task", Stdout: long, Data: map[string]any{"host": "web", "res": map[string]any{"changed": true}}},
		{Event: "playbook_on_stats", UUID: "stats", Data: map[string]any{"ok": map[string]any{"web": n, "gone": n}}},
	}
}

func TestJobEvents(t *testing.T) {
	e := newOutputEnv(t)
	j := e.run(job.TypeJob, playbookRun()...)
	other := e.run(job.TypeJob, playbookRun()...)
	base := "/api/v2/jobs/" + apitest.ID(j.ID)

	m := apitest.Want(t, e.get(e.AdminA, base+"/job_events/"), http.StatusOK)
	if got := apitest.Names(t, m, "event"); m["count"] != 4.0 || !slices.Equal(got, []string{"playbook_on_play_start", "playbook_on_task_start", "runner_on_ok", "playbook_on_stats"}) {
		t.Fatalf("events = %v, %v", m["count"], got)
	}
	results := m["results"].([]any)
	play, ok := results[0].(map[string]any), results[2].(map[string]any)
	if len(play["stdout"].(string)) < 2000 {
		t.Error("stdout of playbook_on_* must not be truncated")
	}
	if s := ok["stdout"].(string); !strings.HasSuffix(s, "x…\x1b[0m") || len([]rune(s)) != 1024+4 {
		t.Errorf("truncated stdout = %q", s[len(s)-20:])
	}
	if play["event_display"] != "Play Started (all)" || play["event_level"] != 1.0 || ok["host_name"] != "web" || ok["changed"] != true {
		t.Errorf("events = %v, %v", play, ok)
	}
	path := ok["url"].(string)
	rec := e.get(e.AdminA, path)
	detail := apitest.Want(t, rec, http.StatusOK)
	if len(detail["stdout"].(string)) < 2000 || detail["job"] != float64(j.ID) {
		t.Errorf("detail = %v", detail)
	}
	want := strings.Fields(`id type url related summary_fields created modified job event counter event_display event_data event_level failed
		changed uuid parent_uuid host host_name playbook play task role stdout start_line end_line verbosity`)
	if got := apitest.Keys(t, rec.Body.Bytes()); !slices.Equal(got, want) {
		t.Errorf("fields = %v", got)
	}
	if rel := detail["related"].(map[string]any); rel["job"] != base+"/" || rel["children"] != path+"children/" || rel["host"] != "/api/v2/hosts/"+apitest.ID(e.hosts["web"])+"/" {
		t.Errorf("related = %v", rel)
	}
	if sum := detail["summary_fields"].(map[string]any); sum["job"].(map[string]any)["status"] != "successful" || sum["host"].(map[string]any)["name"] != "web" {
		t.Errorf("summary = %v", sum)
	}

	full := apitest.Want(t, e.get(e.AdminA, base+"/job_events/?no_truncate=1&event=runner_on_ok"), http.StatusOK)
	if s := full["results"].([]any)[0].(map[string]any)["stdout"]; s != detail["stdout"] {
		t.Errorf("no_truncate stdout = %q", s)
	}

	// 只走到同一個工作的下一層，另一個工作有相同的 uuid。
	children := results[1].(map[string]any)["related"].(map[string]any)["children"].(string)
	m = apitest.Want(t, e.get(e.AdminA, children), http.StatusOK)
	if got := apitest.Names(t, m, "uuid"); !slices.Equal(got, []string{"ok"}) {
		t.Errorf("children = %v", got)
	}

	for q, n := range map[string]int{
		"event=runner_on_ok": 1, "event__startswith=playbook": 3, "host__name=web": 1, "changed=true": 2, "search=TASK": 1, "counter__gt=2": 2,
		"parent_uuid=play": 1, "no_truncate=1&host_name=web": 1, "limit=2": 2, "limit=x": 4,
	} {
		m := apitest.Want(t, e.get(e.AdminA, base+"/job_events/?"+q), http.StatusOK)
		if got := len(m["results"].([]any)); got != n {
			t.Errorf("?%s = %d events, want %d", q, got, n)
		}
		if _, hasCount := m["count"]; hasCount == strings.HasPrefix(q, "limit") {
			t.Errorf("?%s: count present = %v", q, hasCount)
		}
	}
	if rec := e.get(e.AdminA, base+"/job_events/?host__inventory=1"); rec.Code != http.StatusBadRequest {
		t.Errorf("filter through host = %d", rec.Code)
	}

	summaries := apitest.Want(t, e.get(e.AdminA, base+"/job_host_summaries/?order_by=host_name"), http.StatusOK)
	if got := apitest.Names(t, summaries, "host_name"); !slices.Equal(got, []string{"gone", "web"}) {
		t.Errorf("host summaries = %v", got)
	}
	web := summaries["results"].([]any)[1].(map[string]any)
	if web["ok"] != 1.0 || web["host"] != float64(e.hosts["web"]) || web["failed"] != false {
		t.Errorf("host summary = %v", web)
	}

	// 看不到工作就看不到它的內容。
	var otherEvent int64
	e.scan(&otherEvent, "SELECT id FROM job_events WHERE job_id = $1 LIMIT 1", other.ID)
	for _, p := range []string{
		base + "/job_events/", base + "/job_host_summaries/", base + "/stdout/?format=txt", path, path + "children/", web["url"].(string),
		"/api/v2/job_events/" + apitest.ID(otherEvent) + "/",
	} {
		if rec := e.get(e.Outsider, p); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s as outsider = %d", p, rec.Code)
		}
		if rec := e.get(e.Auditor, p); rec.Code != http.StatusOK {
			t.Errorf("GET %s as auditor = %d", p, rec.Code)
		}
		if rec := e.do(http.MethodPost, e.Super, p); rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s = %d", p, rec.Code)
		}
		if rec := e.do(http.MethodOptions, e.AdminA, p); rec.Code != http.StatusOK {
			t.Errorf("OPTIONS %s = %d", p, rec.Code)
		}
	}
	for _, p := range []string{"/api/v2/job_events/", "/api/v2/job_host_summaries/", base + "/events/"} {
		if rec := e.get(e.Super, p); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", p, rec.Code)
		}
	}
}

func TestOtherJobEvents(t *testing.T) {
	e := newOutputEnv(t)
	update := e.run(job.TypeProjectUpdate, playbookRun()...)
	command := e.run(job.TypeAdHocCommand, playbookRun()...)
	m := apitest.Want(t, e.get(e.AdminA, "/api/v2/project_updates/"+apitest.ID(update.ID)+"/"), http.StatusOK)
	if c := m["playbook_counts"].(map[string]any); c["play_count"] != 1.0 || c["task_count"] != 1.0 {
		t.Errorf("playbook_counts = %v", c)
	}

	for _, p := range []string{"/api/v2/project_updates/" + apitest.ID(update.ID), "/api/v2/ad_hoc_commands/" + apitest.ID(command.ID)} {
		for _, sub := range []string{"/events/", "/stdout/?format=txt"} {
			if rec := e.get(e.Outsider, p+sub); rec.Code != http.StatusNotFound {
				t.Errorf("GET %s as outsider = %d", p+sub, rec.Code)
			}
		}
	}

	rec := e.get(e.AdminA, "/api/v2/project_updates/"+apitest.ID(update.ID)+"/events/")
	var list struct{ Results []json.RawMessage }
	apitest.Want(t, rec, http.StatusOK)
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if got := apitest.Keys(t, list.Results[2]); !slices.Equal(got, strings.Fields(`id type url related summary_fields created modified event counter
		event_display event_data event_level failed changed uuid host_name playbook play task role stdout start_line end_line verbosity project_update`)) {
		t.Errorf("project update event fields = %v", got)
	}

	rec = e.get(e.AdminA, "/api/v2/ad_hoc_commands/"+apitest.ID(command.ID)+"/events/")
	m = apitest.Want(t, rec, http.StatusOK)
	last := m["results"].([]any)[3].(map[string]any) // 預設由新到舊
	if last["event"] != "playbook_on_play_start" || len(last["stdout"].(string)) > 1100 {
		t.Errorf("first ad hoc event = %v", last)
	}
	ok := m["results"].([]any)[1].(map[string]any)
	rec = e.get(e.AdminA, ok["url"].(string))
	apitest.Want(t, rec, http.StatusOK)
	if rec := e.get(e.Outsider, ok["url"].(string)); rec.Code != http.StatusNotFound {
		t.Errorf("ad hoc event as outsider = %d", rec.Code)
	}
	if got := apitest.Keys(t, rec.Body.Bytes()); !slices.Equal(got, strings.Fields(`id type url related summary_fields created modified ad_hoc_command
		event counter event_display event_data failed changed uuid host host_name stdout start_line end_line verbosity`)) {
		t.Errorf("ad hoc event fields = %v", got)
	}
}

func TestStdout(t *testing.T) {
	e := newOutputEnv(t)
	j := e.run(job.TypeJob, []job.EventInput{
		{Event: "verbose", Stdout: "\x1b[0;32mone\x1b[0m\r\ntwo"}, {Event: "verbose"}, {Event: "verbose", Stdout: "three 中"},
	}...)
	base := "/api/v2/jobs/" + apitest.ID(j.ID) + "/stdout/"
	const ansi, txt = "\x1b[0;32mone\x1b[0m\ntwo\nthree 中\n", "one\ntwo\nthree 中\n"
	name := "job_" + apitest.ID(j.ID)
	for _, tt := range []struct{ query, accept, body, disposition string }{
		{"?format=txt", "", txt, ""},
		{"?format=ansi", "", ansi, ""},
		{"", "text/plain", txt, ""},
		{"?format=txt_download", "", txt, `attachment; filename="` + name + `.txt"`},
		{"?format=ansi_download", "", ansi, `attachment; filename="` + name + `.ansi.txt"`},
	} {
		rec := e.get(e.AdminA, base+tt.query, "Accept", tt.accept)
		if rec.Code != http.StatusOK || rec.Body.String() != tt.body || rec.Header().Get("Content-Disposition") != tt.disposition ||
			rec.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
			t.Errorf("%+v: %d %v %q", tt, rec.Code, rec.Header(), rec.Body)
		}
	}
	for q, want := range map[string]struct {
		content         string
		start, end, abs float64
	}{
		"":                             {ansi, 0, 3, 3},
		"&start_line=1&end_line=2":     {"two\n", 1, 2, 3},
		"&start_line=-1":               {"three 中\n", 2, 3, 3},
		"&start_line=1&end_line=99":    {"two\nthree 中\n", 1, 3, 3},
		"&start_line=9":                {"", 9, 3, 3},
		"&start_line=-9&end_line=1":    {"\x1b[0;32mone\x1b[0m\n", -6, 3, 3},
		"&start_line=2&end_line=1":     {"", 2, 1, 3},
		"&start_line=-1000000&dark=1":  {ansi, 3 - 1000000, 3, 3},
		"&content_encoding=base64&x=1": {base64.StdEncoding.EncodeToString([]byte(ansi)), 0, 3, 3},
	} {
		m := apitest.Want(t, e.get(e.AdminA, base+"?format=json"+q), http.StatusOK)
		rng := m["range"].(map[string]any)
		if m["content"] != want.content || rng["start"] != want.start || rng["end"] != want.end || rng["absolute_end"] != want.abs {
			t.Errorf("json%s = %v", q, m)
		}
	}
	if rec := e.get(e.AdminA, base+"?format=json&start_line=x"); rec.Code != http.StatusBadRequest {
		t.Errorf("invalid start_line = %d", rec.Code)
	}
	if rec := e.get(e.AdminA, base+"?format=html"); rec.Code != http.StatusNotFound {
		t.Errorf("html = %d", rec.Code)
	}

	// 下載途中失敗時中斷連線，不可看起來像完整的內容。
	func() {
		defer func() {
			if v := recover(); v != http.ErrAbortHandler { //nolint:errorlint // panic 的值
				t.Errorf("recovered %v, want ErrAbortHandler", v)
			}
		}()
		r := httptest.NewRequestWithContext(auth.NewContext(t.Context(), auth.State{Identity: &auth.Identity{User: e.AdminA}}), http.MethodGet, base+"?format=txt_download", nil)
		e.mux.ServeHTTP(&brokenWriter{ResponseWriter: httptest.NewRecorder()}, r)
	}()

	empty := e.run(job.TypeAdHocCommand)
	if rec := e.get(e.AdminA, "/api/v2/ad_hoc_commands/"+apitest.ID(empty.ID)+"/stdout/?format=txt_download"); rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Errorf("empty output = %d %q", rec.Code, rec.Body)
	}

	// 太大時只能下載。
	big := e.run(job.TypeJob, job.EventInput{Event: "verbose", Stdout: strings.Repeat("y", 1<<20)})
	base = "/api/v2/jobs/" + apitest.ID(big.ID) + "/stdout/"
	const message = "Standard Output too large to display (1048577 bytes), only download supported for sizes over 1048576 bytes."
	if rec := e.get(e.AdminA, base+"?format=txt"); rec.Body.String() != message {
		t.Errorf("big txt = %.200s", rec.Body)
	}
	if m := apitest.Want(t, e.get(e.AdminA, base+"?format=json"), http.StatusOK); m["content"] != message {
		t.Errorf("big json = %v", m["range"])
	}
	if rec := e.get(e.AdminA, base+"?format=txt_download"); rec.Body.Len() != 1<<20+1 {
		t.Errorf("big download = %d bytes", rec.Body.Len())
	}
}

// brokenWriter 在第二次寫入時失敗。
type brokenWriter struct {
	http.ResponseWriter
	n int
}

func (w *brokenWriter) Write(p []byte) (int, error) {
	if w.n++; w.n > 1 {
		return 0, errors.New("broken")
	}
	return w.ResponseWriter.Write(p)
}

// host 與 group 的事件與結果只有它們有結果的 job，看不到的 job 不列出。
func TestHostJobOutput(t *testing.T) {
	e := newOutputEnv(t)
	j := e.run(job.TypeJob, playbookRun()...)
	last := e.run(job.TypeJob, playbookRun()...)
	other := e.run(job.TypeJob, job.EventInput{Event: "verbose", Stdout: "x"})
	web := e.hosts["web"]
	var parent int64
	e.scan(&parent, `WITH i AS (SELECT inventory_id AS id FROM hosts WHERE id = $1),
		p AS (INSERT INTO groups (name, inventory_id) SELECT 'parent', id FROM i RETURNING id),
		c AS (INSERT INTO groups (name, inventory_id) SELECT 'child', id FROM i RETURNING id),
		m AS (INSERT INTO group_hosts (group_id, host_id) SELECT id, $1 FROM c),
		n AS (INSERT INTO group_children (parent_id, child_id) SELECT p.id, c.id FROM p, c) SELECT id FROM p`, web)
	for _, path := range []string{"hosts/" + apitest.ID(web), "groups/" + apitest.ID(parent)} {
		for sub, n := range map[string]float64{"job_events/": 2, "job_host_summaries/": 2, "job_events/?job=" + apitest.ID(j.ID): 1, "job_events/?job=" + apitest.ID(other.ID): 0} {
			if m := apitest.Want(t, e.get(e.AdminA, "/api/v2/"+path+"/"+sub), http.StatusOK); m["count"] != n {
				t.Errorf("%s/%s count = %v, want %v", path, sub, m["count"], n)
			}
		}
	}
	h := apitest.Want(t, e.get(e.AdminA, "/api/v2/hosts/"+apitest.ID(web)+"/"), http.StatusOK)
	sum := h["summary_fields"].(map[string]any)
	if h["last_job"] != float64(last.ID) || h["last_job_host_summary"] == nil || h["has_active_failures"] != false ||
		sum["last_job"].(map[string]any)["status"] != "successful" || len(sum["recent_jobs"].([]any)) != 2 {
		t.Errorf("host = %v", h)
	}

	// 可以使用 inventory，但看不到 job 的人。
	inv := int64(h["inventory"].(float64))
	e.Assign(rbac.InventoryUse, e.Outsider, &inv)
	for _, sub := range []string{"job_events/", "job_host_summaries/"} {
		if m := apitest.Want(t, e.get(e.Outsider, "/api/v2/hosts/"+apitest.ID(web)+"/"+sub), http.StatusOK); m["count"] != 0.0 {
			t.Errorf("%s of an invisible job: count = %v", sub, m["count"])
		}
	}
	h = apitest.Want(t, e.get(e.Outsider, "/api/v2/hosts/"+apitest.ID(web)+"/"), http.StatusOK)
	sum = h["summary_fields"].(map[string]any)
	if h["last_job"] != nil || h["last_job_host_summary"] != nil || sum["last_job"] != nil || len(sum["recent_jobs"].([]any)) != 0 ||
		h["related"].(map[string]any)["last_job"] != nil {
		t.Errorf("host shows invisible jobs: %v", h)
	}

	// 只看得到其中一個 job 時，列出的是那一個，不是最新的。
	var tpl int64
	e.scan(&tpl, `WITH t AS (INSERT INTO job_templates (name, organization_id, playbook) SELECT 'visible', organization_id, 'site.yml' FROM unified_jobs WHERE id = $1 RETURNING id)
		UPDATE jobs SET job_template_id = t.id FROM t WHERE jobs.id = $1 RETURNING t.id`, j.ID)
	e.Assign(rbac.JobTemplateExecute, e.Outsider, &tpl)
	h = apitest.Want(t, e.get(e.Outsider, "/api/v2/hosts/"+apitest.ID(web)+"/"), http.StatusOK)
	if h["last_job"] != float64(j.ID) || len(h["summary_fields"].(map[string]any)["recent_jobs"].([]any)) != 1 {
		t.Errorf("host with one visible job = %v", h)
	}
}
