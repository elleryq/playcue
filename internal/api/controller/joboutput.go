package controller

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

// maxStdoutDisplay 是 stdout/ 直接顯示的上限（位元組），超過時只能下載；AWX 的 STDOUT_MAX_BYTES_DISPLAY。
const maxStdoutDisplay = 1 << 20

// jobOutput 描述一種工作的事件與輸出端點（ADR 0049）。
type jobOutput[P any] struct {
	Type job.Type
	// Name 出現在 OPTIONS，例如 "Job"。
	Name string
	// Parent 是工作的資源，例如 jobs；它的 id 是 unified job 的 id。看得到工作就看得到它的事件與輸出。
	Parent *resource.Resource[P]
	Job    func(P) job.Job
}

// registerJobOutput 掛上一種工作的 stdout/ 與事件：
//
//   - job：job_events/、job_host_summaries/，以及 job_events/<id>/、job_events/<id>/children/、job_host_summaries/<id>/
//   - project update：events/
//   - ad hoc command：events/，以及 ad_hoc_command_events/<id>/
//
// 回傳事件與 host 結果的資源，給 host、group 的子端點使用；host 結果只有 job 有。
func registerJobOutput[P any](s *Server, mux *http.ServeMux, prefix string, o jobOutput[P]) (*resource.Resource[event], *resource.Resource[hostResult]) {
	resource.RegisterSubView(mux, s.api, prefix, &resource.SubView[P]{
		Name: o.Name + " Stdout", Parent: o.Parent, Path: "stdout",
		Serve: func(w http.ResponseWriter, r *http.Request, p P) error { return s.serveStdout(w, r, o.Job(p)) },
	})

	events := jobEvents(s, o)
	path := "events"
	if o.Type == job.TypeJob {
		path = "job_events"
	}
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[P, event]{
		Name: o.Name + " Events List", Parent: o.Parent, Child: events, Path: path, Limit: true,
		Filter: func(p P) query.Cond { return job.EventsOf(o.Job(p)) },
	})
	if events.Path != "" {
		resource.Register(mux, s.api, prefix, events)
	}
	if o.Type != job.TypeJob {
		return events, nil
	}
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[event, event]{
		Name: "Job Event Children List", Parent: events, Child: events, Path: "children",
		Filter: func(e event) query.Cond { return job.EventChildren(e.job.Job, e.UUID) },
	})
	summaries := jobHostSummaries(s, o)
	resource.Register(mux, s.api, prefix, summaries)
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[P, hostResult]{
		Name: "Job Host Summaries List", Parent: o.Parent, Child: summaries, Path: "job_host_summaries",
		Filter: func(p P) query.Cond { return job.HostSummarySchema.Eq("job", o.Job(p).ID) },
	})
	return events, summaries
}

// visibleThroughJob 是屬於工作的資料（有 job_id 欄位）的可見範圍：看得到工作就看得到。
func visibleThroughJob[P any](parent *resource.Resource[P]) func(context.Context) (query.Cond, error) {
	if parent.Visible == nil {
		return nil
	}
	rel := &query.Relation{
		Schema: parent.Schema, From: strings.ReplaceAll(parent.Schema.Table, "{t}", "{r}"), Where: "{r}.id = {t}.job_id",
	}
	return func(ctx context.Context) (query.Cond, error) {
		c, err := parent.Visible(ctx)
		if c == nil || err != nil {
			return nil, err
		}
		return query.Through(rel, c), nil
	}
}

// event 是事件與它的工作、host。
type event struct {
	job.Event
	job  relatedJob
	host *objectSummary
}

// objectSummary 是 AWX 的 DEFAULT_SUMMARY_FIELDS。
type objectSummary struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// jobSummary 是 summary_fields 中的工作，欄位同 AWX 的 SUMMARIZABLE_FK_FIELDS。
type jobSummary struct {
	objectSummary
	Status job.Status `json:"status"`
	Failed bool       `json:"failed"`
	// project update 的摘要沒有以下的欄位。
	*jobSummaryExtra
}

type jobSummaryExtra struct {
	Elapsed    float64    `json:"elapsed"`
	Type       job.Type   `json:"type"`
	CanceledOn *time.Time `json:"canceled_on"`
	// 沒有 job template（例如已經刪除）時省略。
	JobTemplateID   *int64  `json:"job_template_id,omitempty"`
	JobTemplateName *string `json:"job_template_name,omitempty"`
}

// relatedJob 是事件或 host 結果的工作與它的 job template。
type relatedJob struct {
	job.Job
	templateID   *int64
	templateName *string
}

func summarizeJob(j relatedJob) jobSummary {
	s := jobSummary{objectSummary: objectSummary{j.ID, j.Name, j.Description}, Status: j.Status, Failed: j.Failed}
	if j.Type == job.TypeJob {
		s.jobSummaryExtra = &jobSummaryExtra{j.Elapsed, j.Type, j.CanceledOn, j.templateID, j.templateName}
	}
	return s
}

type (
	eventHead struct {
		ID            int64          `json:"id"`
		Type          string         `json:"type"`
		URL           string         `json:"url"`
		Related       links          `json:"related"`
		SummaryFields map[string]any `json:"summary_fields"`
		Created       time.Time      `json:"created"`
		Modified      time.Time      `json:"modified"`
	}
	eventBody struct {
		Event        string          `json:"event"`
		Counter      int64           `json:"counter"`
		EventDisplay string          `json:"event_display"`
		EventData    json.RawMessage `json:"event_data"`
	}
	eventPlay struct {
		Playbook string `json:"playbook"`
		Play     string `json:"play"`
		Task     string `json:"task"`
		Role     string `json:"role"`
	}
	eventOutput struct {
		Stdout    string `json:"stdout"`
		StartLine int64  `json:"start_line"`
		EndLine   int64  `json:"end_line"`
		Verbosity int64  `json:"verbosity"`
	}
	// jobEventJSON 是 AWX JobEventSerializer 的欄位與順序。
	jobEventJSON struct {
		eventHead
		Job int64 `json:"job"`
		eventBody
		EventLevel int    `json:"event_level"`
		Failed     bool   `json:"failed"`
		Changed    bool   `json:"changed"`
		UUID       string `json:"uuid"`
		ParentUUID string `json:"parent_uuid"`
		Host       *int64 `json:"host"`
		HostName   string `json:"host_name"`
		eventPlay
		eventOutput
	}
	// projectUpdateEventJSON 是 AWX ProjectUpdateEventSerializer 的欄位與順序。
	projectUpdateEventJSON struct {
		eventHead
		eventBody
		EventLevel int    `json:"event_level"`
		Failed     bool   `json:"failed"`
		Changed    bool   `json:"changed"`
		UUID       string `json:"uuid"`
		HostName   string `json:"host_name"`
		eventPlay
		eventOutput
		ProjectUpdate int64 `json:"project_update"`
	}
	// adHocCommandEventJSON 是 AWX AdHocCommandEventSerializer 的欄位與順序。
	adHocCommandEventJSON struct {
		eventHead
		AdHocCommand int64 `json:"ad_hoc_command"`
		eventBody
		Failed   bool   `json:"failed"`
		Changed  bool   `json:"changed"`
		UUID     string `json:"uuid"`
		Host     *int64 `json:"host"`
		HostName string `json:"host_name"`
		eventOutput
	}
)

func jobEvents[P any](s *Server, o jobOutput[P]) *resource.Resource[event] {
	schema := job.EventSchema(o.Type)
	res := &resource.Resource[event]{
		DetailName: o.Name + " Event Detail", DetailOnly: true, Schema: schema, Fields: eventFields(o.Type),
		Visible: visibleThroughJob(o.Parent),
		Count:   s.count,
		ID:      func(e event) int64 { return e.ID },
		Render:  func(c *resource.Context, e event) any { return renderEvent(c, o.Parent.Path, e) },
	}
	switch o.Type {
	case job.TypeJob:
		res.Path = "job_events"
	case job.TypeAdHocCommand:
		res.Path = "ad_hoc_command_events"
	case job.TypeProjectUpdate: // 沒有詳細頁，同 AWX
	}
	list := func(ctx context.Context, q *query.Query, opts job.EventOptions, limit, offset int) ([]event, error) {
		items, err := job.ListEvents(ctx, s.DB, q, opts, limit, offset)
		if err != nil {
			return nil, err
		}
		jobs, hosts, err := s.jobsAndHosts(ctx, len(items), func(i int) (int64, *int64) { return items[i].JobID, items[i].HostID })
		if err != nil {
			return nil, err
		}
		out := make([]event, 0, len(items))
		for _, e := range items {
			if j, ok := jobs[e.JobID]; ok { // 查詢期間可能被刪除
				out = append(out, event{Event: e, job: j, host: hosts.get(e.HostID)})
			}
		}
		return out, nil
	}
	res.List = func(ctx context.Context, q *query.Query, limit, offset int) ([]event, error) {
		return list(ctx, q, job.EventOptions{Full: true}, limit, offset)
	}
	res.ListPage = func(r *http.Request, q *query.Query, limit, offset int) ([]event, error) {
		opts := job.EventOptions{Full: query.Last(r.URL.Query(), "no_truncate") != "", MaxBytes: job.EventPageBytes}
		return list(r.Context(), q, opts, limit, offset)
	}
	return res
}

func eventFields(t job.Type) []render.Field {
	name := map[job.Type][2]string{
		job.TypeJob: {"job event", "Job Event"}, job.TypeProjectUpdate: {"project update event", "Project Update Event"},
		job.TypeAdHocCommand: {"ad hoc command event", "Ad Hoc Command Event"},
	}[t]
	fields := commonFields(name[0], name[1], true)
	typ := &fields[1].Info // choices 是 type 的值，不是 verbose name
	typ.Choices = [][2]any{{job.EventSchema(t).Type, name[1]}}
	add := func(name, typ, label string, filterable bool) {
		fields = append(fields, readOnlyField(name, typ, label, "", filterable))
	}
	switch t {
	case job.TypeJob:
		add("job", "id", "Job", true)
	case job.TypeAdHocCommand:
		add("ad_hoc_command", "id", "Ad hoc command", true)
	case job.TypeProjectUpdate:
	}
	add("event", "string", "Event", true)
	add("counter", "integer", "Counter", true)
	add("event_display", "string", "Event display", false)
	add("event_data", "json", "Event data", false)
	if t != job.TypeAdHocCommand {
		add("event_level", "integer", "Event level", false)
	}
	add("failed", "boolean", "Failed", true)
	add("changed", "boolean", "Changed", true)
	add("uuid", "string", "Uuid", true)
	if t == job.TypeJob {
		add("parent_uuid", "string", "Parent uuid", true)
	}
	if t != job.TypeProjectUpdate {
		add("host", "id", "Host", true)
	}
	add("host_name", "string", "Host name", t != job.TypeProjectUpdate)
	if t != job.TypeAdHocCommand {
		add("playbook", "string", "Playbook", true)
		add("play", "string", "Play", true)
		add("task", "string", "Task", true)
		add("role", "string", "Role", true)
	}
	add("stdout", "string", "Stdout", true)
	add("start_line", "integer", "Start line", true)
	add("end_line", "integer", "End line", true)
	add("verbosity", "integer", "Verbosity", true)
	if t == job.TypeProjectUpdate {
		add("project_update", "id", "Project update", true)
	}
	return fields
}

func renderEvent(c *resource.Context, jobsPath string, e event) any {
	typ := string(e.job.Type) // related 與 summary_fields 中工作的 key
	head := eventHead{
		ID: e.ID, Type: job.EventSchema(e.job.Type).Type, Related: links{{typ, c.URL(jobsPath, e.JobID)}},
		SummaryFields: map[string]any{typ: summarizeJob(e.job)}, Created: e.Created, Modified: e.Modified,
	}
	if e.job.Type == job.TypeAdHocCommand {
		delete(head.SummaryFields, typ) // AWX 的 ad hoc command 沒有摘要
	}
	switch e.job.Type {
	case job.TypeJob:
		head.URL = c.URL("job_events", e.ID)
		head.Related = append(head.Related, link{"children", c.URL("job_events", e.ID, "children")})
	case job.TypeAdHocCommand:
		head.URL = c.URL("ad_hoc_command_events", e.ID)
	case job.TypeProjectUpdate:
	}
	if e.host != nil {
		head.SummaryFields["host"] = e.host
		head.Related = append(head.Related, link{"host", c.URL("hosts", e.host.ID)})
	}

	body := eventBody{Event: e.Event.Event, Counter: e.Counter, EventDisplay: e.Display(), EventData: e.Data}
	play := eventPlay{Playbook: e.Playbook, Play: e.Play, Task: e.Task, Role: e.Role}
	out := eventOutput{Stdout: e.Stdout, StartLine: e.StartLine, EndLine: e.EndLine, Verbosity: e.Verbosity}
	if e.StdoutCut {
		out.Stdout = truncateStdout(out.Stdout, job.StdoutPreview-1)
	}
	switch e.job.Type {
	case job.TypeProjectUpdate:
		return projectUpdateEventJSON{
			eventHead: head, eventBody: body, EventLevel: e.Level(), Failed: e.Failed, Changed: e.Changed, UUID: e.UUID,
			HostName: "localhost", eventPlay: play, eventOutput: out, ProjectUpdate: e.JobID,
		}
	case job.TypeAdHocCommand:
		body.EventDisplay = e.Label()
		return adHocCommandEventJSON{
			eventHead: head, AdHocCommand: e.JobID, eventBody: body, Failed: e.Failed, Changed: e.Changed, UUID: e.UUID,
			Host: e.HostID, HostName: e.HostName, eventOutput: out,
		}
	case job.TypeJob:
	}
	return jobEventJSON{
		eventHead: head, Job: e.JobID, eventBody: body, EventLevel: e.Level(), Failed: e.Failed, Changed: e.Changed,
		UUID: e.UUID, ParentUUID: e.ParentUUID, Host: e.HostID, HostName: e.HostName, eventPlay: play, eventOutput: out,
	}
}

var sgr = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// truncateStdout 只保留前 size 個字元，並結束還沒關閉的顏色，同 AWX 的 truncate_stdout。
func truncateStdout(s string, size int) string {
	if utf8.RuneCountInString(s) <= size {
		return s
	}
	s = string([]rune(s)[:size-1]) + "…"
	const reset = "\x1b[0m"
	open := 0
	for _, m := range sgr.FindAllString(s, -1) {
		if m == reset {
			open--
		} else {
			open++
		}
	}
	return s + strings.Repeat(reset, max(open, 0))
}

// hostResult 是 host 的結果與它的工作、host。
type hostResult struct {
	job.HostSummary
	job  relatedJob
	host *objectSummary
}

// hostResultJSON 是 AWX JobHostSummarySerializer 的欄位與順序。
type hostResultJSON struct {
	eventHead
	Job             int64  `json:"job"`
	Host            *int64 `json:"host"`
	ConstructedHost *int64 `json:"constructed_host"`
	HostName        string `json:"host_name"`
	Changed         int64  `json:"changed"`
	Dark            int64  `json:"dark"`
	Failures        int64  `json:"failures"`
	OK              int64  `json:"ok"`
	Processed       int64  `json:"processed"`
	Skipped         int64  `json:"skipped"`
	Failed          bool   `json:"failed"`
	Ignored         int64  `json:"ignored"`
	Rescued         int64  `json:"rescued"`
}

func jobHostSummaries[P any](s *Server, o jobOutput[P]) *resource.Resource[hostResult] {
	fields := commonFields("job host summary", "Job Host Summary", true)
	fields[1].Info.Choices = [][2]any{{job.HostSummarySchema.Type, "Job Host Summary"}}
	for _, f := range [][3]string{
		{"job", "id", "Job"}, {"host", "id", "Host"}, {"constructed_host", "id", "Constructed host"}, {"host_name", "string", "Host name"},
		{"changed", "integer", "Changed"}, {"dark", "integer", "Dark"}, {"failures", "integer", "Failures"}, {"ok", "integer", "Ok"},
		{"processed", "integer", "Processed"}, {"skipped", "integer", "Skipped"}, {"failed", "boolean", "Failed"},
		{"ignored", "integer", "Ignored"}, {"rescued", "integer", "Rescued"},
	} {
		fields = append(fields, readOnlyField(f[0], f[1], f[2], "", f[0] != "constructed_host"))
	}
	return &resource.Resource[hostResult]{
		DetailName: "Job Host Summary Detail", DetailOnly: true, Path: "job_host_summaries",
		Schema: job.HostSummarySchema, Fields: fields, Visible: visibleThroughJob(o.Parent),
		Count: s.count,
		ID:    func(h hostResult) int64 { return h.ID },
		List: func(ctx context.Context, q *query.Query, limit, offset int) ([]hostResult, error) {
			items, err := job.ListHostSummaries(ctx, s.DB, q, limit, offset)
			if err != nil {
				return nil, err
			}
			jobs, hosts, err := s.jobsAndHosts(ctx, len(items), func(i int) (int64, *int64) { return items[i].JobID, items[i].HostID })
			if err != nil {
				return nil, err
			}
			out := make([]hostResult, 0, len(items))
			for _, h := range items {
				if j, ok := jobs[h.JobID]; ok {
					out = append(out, hostResult{HostSummary: h, job: j, host: hosts.get(h.HostID)})
				}
			}
			return out, nil
		},
		Render: func(c *resource.Context, h hostResult) any {
			head := eventHead{
				ID: h.ID, Type: job.HostSummarySchema.Type, URL: c.URL("job_host_summaries", h.ID),
				Related: links{{"job", c.URL(o.Parent.Path, h.JobID)}}, SummaryFields: map[string]any{"job": summarizeJob(h.job)},
				Created: h.Created, Modified: h.Modified,
			}
			if h.host != nil {
				head.Related = append(head.Related, link{"host", c.URL("hosts", h.host.ID)})
				head.SummaryFields["host"] = h.host
			}
			return hostResultJSON{
				eventHead: head, Job: h.JobID, Host: h.HostID, HostName: h.HostName, Changed: h.Changed, Dark: h.Dark, Failures: h.Failures,
				OK: h.OK, Processed: h.Processed, Skipped: h.Skipped, Failed: h.Failed, Ignored: h.Ignored, Rescued: h.Rescued,
			}
		},
	}
}

func (s *Server) count(ctx context.Context, q *query.Query) (int64, error) {
	return store.Count(ctx, s.DB, q)
}

type hostSummaries map[int64]objectSummary

// get 回傳 host 的摘要，沒有或已被刪除時是 nil。
func (m hostSummaries) get(id *int64) *objectSummary {
	if id == nil {
		return nil
	}
	if h, ok := m[*id]; ok {
		return &h
	}
	return nil
}

// jobsAndHosts 回傳 n 筆資料的工作與 host。
func (s *Server) jobsAndHosts(ctx context.Context, n int, ids func(int) (jobID int64, hostID *int64)) (map[int64]relatedJob, hostSummaries, error) {
	var jobIDs, hostIDs []int64
	seen := map[int64]bool{}
	for i := range n {
		j, h := ids(i)
		if !seen[j] {
			seen[j] = true
			jobIDs = append(jobIDs, j)
		}
		if h != nil {
			hostIDs = append(hostIDs, *h)
		}
	}
	found, err := job.ByID(ctx, s.DB, jobIDs)
	if err != nil {
		return nil, nil, err
	}
	templates, err := db.New(s.DB).ListJobTemplatesOfJobs(ctx, jobIDs)
	if err != nil {
		return nil, nil, err
	}
	jobs := make(map[int64]relatedJob, len(found))
	for id, j := range found {
		jobs[id] = relatedJob{Job: j}
	}
	for _, t := range templates {
		j := jobs[t.JobID]
		j.templateID, j.templateName = &t.ID, &t.Name
		jobs[t.JobID] = j
	}
	rows, err := db.New(s.DB).ListHostNames(ctx, hostIDs)
	hosts := make(hostSummaries, len(rows))
	for _, h := range rows {
		hosts[h.ID] = objectSummary{h.ID, h.Name, h.Description}
	}
	return jobs, hosts, err
}

var ansiEscape = regexp.MustCompile(`\x1b[^m]*m`)

// stdoutJSON 是 ?format=json 的回應。
type stdoutJSON struct {
	Range   stdoutRange `json:"range"`
	Content string      `json:"content"`
}

type stdoutRange struct {
	Start       int `json:"start"`
	End         int `json:"end"`
	AbsoluteEnd int `json:"absolute_end"`
}

// serveStdout 寫出工作的輸出，格式由 ?format= 決定，沒有時依 Accept（預設 json），同 AWX 的 UnifiedJobStdout。不支援
// AWX 給瀏覽器的 html 與 api。
func (s *Server) serveStdout(w http.ResponseWriter, r *http.Request, j job.Job) error {
	format := query.Last(r.URL.Query(), "format")
	if format == "" {
		format = acceptedFormat(r.Header.Get("Accept"))
	}
	switch format {
	case "json", "txt", "ansi":
	case "txt_download", "ansi_download":
		return s.downloadStdout(w, r, j, format == "ansi_download")
	default:
		return resource.ErrNotFound // 同 DRF
	}

	var start, end *int
	if format == "json" {
		var err error
		if start, err = lineParam(r, "start_line"); err != nil {
			return err
		}
		if end, err = lineParam(r, "end_line"); err != nil {
			return err
		}
	}
	size, err := job.StdoutSize(r.Context(), s.DB, j)
	if err != nil {
		return err
	}
	var b strings.Builder
	if size > maxStdoutDisplay {
		fmt.Fprintf(&b, "Standard Output too large to display (%d bytes), only download supported for sizes over %d bytes.", size, maxStdoutDisplay)
		if format == "json" {
			render.JSON(w, http.StatusOK, stdoutJSON{Range: stdoutRange{0, 1, 1}, Content: b.String()})
			return nil
		}
	} else if err := job.ReadStdout(r.Context(), s.DB, j, func(text string) error {
		if format == "txt" {
			text = ansiEscape.ReplaceAllString(text, "")
		}
		b.WriteString(text)
		return nil
	}); err != nil {
		return err
	}
	if format != "json" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, b.String()) // 用戶端中斷連線
		return nil
	}
	out := stdoutLines(b.String(), start, end)
	if r.URL.Query().Get("content_encoding") == "base64" {
		out.Content = base64.StdEncoding.EncodeToString([]byte(out.Content))
	}
	render.JSON(w, http.StatusOK, out)
	return nil
}

// stdoutLines 取出 text 的第 start 行到第 end 行之前，規則同 AWX 的 _result_stdout_raw_limited：start 是負數時從最後面
// 算起。
func stdoutLines(text string, start, end *int) stdoutJSON {
	lines := strings.SplitAfter(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	n := len(lines)
	from, to := 0, n
	if start != nil {
		from = *start
	}
	rng := stdoutRange{Start: from, End: n, AbsoluteEnd: n}
	if end != nil {
		to = *end
	}
	if from < 0 {
		rng.Start = n + from
	} else if end != nil {
		rng.End = min(to, n)
	}
	// Python 的 slice。
	index := func(i int) int {
		if i < 0 {
			i += n
		}
		return min(max(i, 0), n)
	}
	a, z := index(from), index(to)
	return stdoutJSON{Range: rng, Content: strings.Join(lines[a:max(a, z)], "")}
}

func lineParam(r *http.Request, name string) (*int, error) {
	s := query.Last(r.URL.Query(), name)
	if s == "" {
		return nil, nil
	}
	n, err := strconv.ParseInt(s, 10, 32)
	if err != nil {
		return nil, &resource.BadRequestError{Detail: name + " must be an integer."} // AWX 是 500
	}
	return new(int(n)), nil
}

// acceptedFormat 依 Accept 選擇格式：第一個可以提供的，沒有時是 json。
func acceptedFormat(accept string) string {
	for part := range strings.SplitSeq(accept, ",") {
		switch t, _, _ := mime.ParseMediaType(part); t {
		case "text/plain":
			return "txt"
		case "application/json", "*/*":
			return "json"
		}
	}
	return "json"
}

// downloadStdout 以附件寫出全部的輸出，不限制大小，分次從資料庫讀取。
func (s *Server) downloadStdout(w http.ResponseWriter, r *http.Request, j job.Job, ansi bool) error {
	name := string(j.Type) + "_" + strconv.FormatInt(j.ID, 10)
	if ansi {
		name += ".ansi"
	}
	started := false
	begin := func() {
		if !started {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.txt"`)
			w.WriteHeader(http.StatusOK)
			started = true
		}
	}
	err := job.ReadStdout(r.Context(), s.DB, j, func(text string) error {
		begin()
		if !ansi {
			text = ansiEscape.ReplaceAllString(text, "")
		}
		_, err := io.WriteString(w, text)
		return err
	})
	if err != nil && started {
		if r.Context().Err() == nil {
			s.Logger.ErrorContext(r.Context(), "download job output", "job_id", j.ID, "error", err)
		}
		panic(http.ErrAbortHandler) // 中斷連線，讓用戶端知道內容不完整
	}
	if err == nil {
		begin()
	}
	return err
}
