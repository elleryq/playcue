package resource_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/storetest"
)

// 測試用的資源：organization、team（屬於 organization，named URL 為 <name>++<organization.name>）、
// user（以 team_members 與 team 多對多）。

type org struct {
	ID          int64  `db:"id"`
	Name        string `db:"name"`
	Description string `db:"description"`
}

type team struct {
	ID      int64   `db:"id"`
	Name    string  `db:"name"`
	OrgID   *int64  `db:"organization_id"`
	OrgName *string `db:"org_name"`
}

type user struct {
	ID       int64  `db:"id"`
	Username string `db:"username"`
}

var (
	orgSchema = &query.Schema{
		Model: "Organization", Type: "organization", Table: "organizations {t}",
		Fields: []query.Field{
			{Name: "id", Column: "{t}.id", Type: query.Int},
			{Name: "name", Column: "{t}.name", Type: query.String},
			{Name: "description", Column: "{t}.description", Type: query.String},
			{Name: "secret", Column: "{t}.secret", Type: query.String, Private: true},
		},
		Search: []string{"name", "description"},
		Order:  []string{"name"},
	}
	teamSchema = &query.Schema{
		Model: "Team", Type: "team", Table: "teams {t}",
		Fields: []query.Field{
			{Name: "id", Column: "{t}.id", Type: query.Int},
			{Name: "name", Column: "{t}.name", Type: query.String},
			{Name: "organization", Column: "{t}.organization_id", Type: query.Ref, Relation: &query.Relation{
				Schema: orgSchema, From: "organizations {r}", Where: "{r}.id = {t}.organization_id",
			}},
		},
		Order: []string{"name"},
	}
	userSchema = &query.Schema{
		Model: "User", Type: "user", Table: "users {t}",
		Fields: []query.Field{
			{Name: "id", Column: "{t}.id", Type: query.Int},
			{Name: "username", Column: "{t}.username", Type: query.String},
		},
		Order: []string{"username"},
	}
)

const fixture = `
CREATE TABLE organizations (id bigserial PRIMARY KEY, name text NOT NULL UNIQUE, description text NOT NULL DEFAULT '', secret text);
CREATE TABLE teams (id bigserial PRIMARY KEY, name text NOT NULL, organization_id bigint REFERENCES organizations ON DELETE CASCADE);
CREATE TABLE users (id bigserial PRIMARY KEY, username text NOT NULL);
CREATE TABLE team_members (team_id bigint REFERENCES teams ON DELETE CASCADE, user_id bigint REFERENCES users, PRIMARY KEY (team_id, user_id));
INSERT INTO organizations (name, description) VALUES ('Default', 'default org'), ('Acme', '');
INSERT INTO teams (name, organization_id) VALUES ('ops', 1), ('dev', 1), ('ops', 2), ('a+b/c', 2), ('orphan', NULL);
INSERT INTO users (username) VALUES ('alice'), ('bob');
-- 看不到的物件（Visible 排除）。明確指定 id，不影響序號。
INSERT INTO organizations (id, name) VALUES (100, 'Hidden');
INSERT INTO teams (id, name, organization_id) VALUES (100, 'hid', 100);
INSERT INTO users (id, username) VALUES (100, 'ghost');
INSERT INTO team_members VALUES (1, 1);
`

type orgRender struct {
	ID          int64             `json:"id"`
	Type        string            `json:"type"`
	URL         string            `json:"url"`
	Related     map[string]string `json:"related"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
}

type teamRender struct {
	ID           int64             `json:"id"`
	Type         string            `json:"type"`
	URL          string            `json:"url"`
	Related      map[string]string `json:"related"`
	Name         string            `json:"name"`
	Organization *int64            `json:"organization"`
}

func newServer(t *testing.T) (*httptest.Server, *pgxpool.Pool) {
	t.Helper()
	ctx := t.Context()
	pool, err := store.Open(ctx, storetest.NewDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, fixture); err != nil {
		t.Fatal(err)
	}

	orgs := &resource.Resource[org]{
		ListName: "Organization List", DetailName: "Organization Detail", Path: "organizations",
		Schema: orgSchema,
		Fields: []render.Field{
			{Name: "id", Info: render.FieldInfo{Type: "integer", Label: "ID", ReadOnly: true}},
			{Name: "name", Info: render.FieldInfo{Type: "string", Label: "Name", Required: true, MaxLength: new(512)}},
		},
		List: func(ctx context.Context, q *query.Query, limit, offset int) ([]org, error) {
			return store.List[org](ctx, pool, q, "{t}.id, {t}.name, {t}.description", limit, offset)
		},
		Count:   func(ctx context.Context, q *query.Query) (int64, error) { return store.Count(ctx, pool, q) },
		Visible: hide("Hidden"),
		ID:      func(o org) int64 { return o.ID },
		Render: func(c *resource.Context, o org) any {
			return orgRender{
				ID: o.ID, Type: "organization", URL: c.URL("organizations", o.ID),
				Related: map[string]string{"teams": c.URL("organizations", o.ID, "teams")},
				Name:    o.Name, Description: o.Description,
			}
		},
		Create: func(ctx context.Context, p *resource.Payload) (org, error) {
			name, _ := p.String("name", resource.StringField{Required: true, MaxLength: 512})
			desc, _ := p.String("description", resource.StringField{AllowBlank: true})
			if err := p.Err(); err != nil {
				return org{}, err
			}
			var o org
			err := pool.QueryRow(ctx, `INSERT INTO organizations (name, description) VALUES ($1, $2) RETURNING id, name, description`, name, desc).
				Scan(&o.ID, &o.Name, &o.Description)
			return o, uniqueError(err)
		},
		Update: func(ctx context.Context, o org, p *resource.Payload) (org, error) {
			if v, ok := p.String("name", resource.StringField{Required: true, MaxLength: 512}); ok {
				o.Name = v
			}
			if v, ok := p.String("description", resource.StringField{AllowBlank: true}); ok {
				o.Description = v
			}
			if err := p.Err(); err != nil {
				return org{}, err
			}
			_, err := pool.Exec(ctx, `UPDATE organizations SET name = $2, description = $3 WHERE id = $1`, o.ID, o.Name, o.Description)
			return o, uniqueError(err)
		},
		Delete: func(ctx context.Context, o org) error {
			if o.Name == "Default" {
				return resource.ErrPermissionDenied
			}
			_, err := pool.Exec(ctx, `DELETE FROM organizations WHERE id = $1`, o.ID)
			return err
		},
	}
	teams := &resource.Resource[team]{
		ListName: "Team List", DetailName: "Team Detail", Path: "teams",
		Schema: teamSchema,
		List: func(ctx context.Context, q *query.Query, limit, offset int) ([]team, error) {
			return store.List[team](ctx, pool, q,
				"{t}.id, {t}.name, {t}.organization_id, (SELECT o.name FROM organizations o WHERE o.id = {t}.organization_id) AS org_name", limit, offset)
		},
		Count: func(ctx context.Context, q *query.Query) (int64, error) { return store.Count(ctx, pool, q) },
		ID:    func(tm team) int64 { return tm.ID },
		Render: func(c *resource.Context, tm team) any {
			var orgSeg []string
			if tm.OrgName != nil {
				orgSeg = []string{*tm.OrgName}
			}
			return teamRender{
				ID: tm.ID, Type: "team", URL: c.URL("teams", tm.ID),
				Related: map[string]string{"named_url": c.Prefix + "teams/" + resource.NamedURL([]string{tm.Name}, orgSeg) + "/"},
				Name:    tm.Name, Organization: tm.OrgID,
			}
		},
		NamedURL: [][]string{{"name"}, {"organization__name"}},
	}
	users := &resource.Resource[user]{
		ListName: "User List", DetailName: "User Detail", Path: "users",
		Schema: userSchema,
		List: func(ctx context.Context, q *query.Query, limit, offset int) ([]user, error) {
			return store.List[user](ctx, pool, q, "{t}.id, {t}.username", limit, offset)
		},
		Count: func(ctx context.Context, q *query.Query) (int64, error) { return store.Count(ctx, pool, q) },
		Visible: func(context.Context) (query.Cond, error) {
			return query.Not(userSchema.Eq("username", "ghost")), nil
		},
		ID:     func(u user) int64 { return u.ID },
		Render: func(_ *resource.Context, u user) any { return u },
	}

	mux := http.NewServeMux()
	a := resource.ControllerAPI(nil)
	for _, prefix := range []string{"/api/v2/", "/api/controller/v2/"} {
		resource.Register(mux, a, prefix, orgs)
		resource.Register(mux, a, prefix, teams)
		resource.Register(mux, a, prefix, users)
		resource.RegisterSubList(mux, a, prefix, &resource.SubList[org, team]{
			Name: "Organization Teams List", Parent: orgs, Child: teams, Path: "teams",
			Filter: func(o org) query.Cond { return teamSchema.Eq("organization", o.ID) },
			Create: func(ctx context.Context, o org, p *resource.Payload) (team, error) {
				name, _ := p.String("name", resource.StringField{Required: true})
				if err := p.Err(); err != nil {
					return team{}, err
				}
				tm := team{Name: name, OrgID: &o.ID, OrgName: &o.Name}
				err := pool.QueryRow(ctx, `INSERT INTO teams (name, organization_id) VALUES ($1, $2) RETURNING id`, name, o.ID).Scan(&tm.ID)
				return tm, err
			},
		})
		resource.RegisterSubList(mux, a, prefix, &resource.SubList[team, user]{
			Name: "Team Users List", Parent: teams, Child: users, Path: "users",
			Filter: func(tm team) query.Cond {
				return query.SQL(func(arg func(any) string, t string) string {
					return t + ".id IN (SELECT user_id FROM team_members WHERE team_id = " + arg(tm.ID) + ")"
				})
			},
			Associate: func(ctx context.Context, tm team, u user) error {
				_, err := pool.Exec(ctx, `INSERT INTO team_members VALUES ($1, $2) ON CONFLICT DO NOTHING`, tm.ID, u.ID)
				return err
			},
			Disassociate: func(ctx context.Context, tm team, u user) error {
				_, err := pool.Exec(ctx, `DELETE FROM team_members WHERE team_id = $1 AND user_id = $2`, tm.ID, u.ID)
				return err
			},
		})
	}
	// 以已驗證的使用者通過 endpoint 的驗證檢查（驗證本身在 internal/api 測試）。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := auth.State{Identity: &auth.Identity{User: identity.User{ID: 1, Username: "admin"}, Method: auth.MethodBasic}}
		mux.ServeHTTP(w, r.WithContext(auth.NewContext(r.Context(), st)))
	}))
	t.Cleanup(srv.Close)
	return srv, pool
}

// hide 回傳排除某個組織的可見範圍。
func hide(name string) func(context.Context) (query.Cond, error) {
	return func(context.Context) (query.Cond, error) { return query.Not(orgSchema.Eq("name", name)), nil }
}

// uniqueError 把名稱重複轉成與 Django 相同的驗證錯誤。
func uniqueError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return resource.FieldError("name", "Organization with this Name already exists.")
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return resource.ErrNotFound
	}
	return err
}

type response struct {
	status int
	header http.Header
	body   string
}

func do(t *testing.T, srv *httptest.Server, method, path, body string) response {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, r)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response{status: resp.StatusCode, header: resp.Header, body: string(b)}
}

// expect 比較狀態碼與 JSON 內容（以 JSON 比較，不受空白影響）。want 為空字串時只比較狀態碼。
func expect(t *testing.T, got response, status int, want string) {
	t.Helper()
	if got.status != status {
		t.Errorf("status = %d, want %d; body %s", got.status, status, got.body)
		return
	}
	if want == "" {
		return
	}
	var g, w any
	if err := json.Unmarshal([]byte(got.body), &g); err != nil {
		t.Fatalf("response is not JSON: %s", got.body)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("bad want: %v", err)
	}
	gb, _ := json.Marshal(g)
	wb, _ := json.Marshal(w)
	if string(gb) != string(wb) {
		t.Errorf("body =\n%s\nwant\n%s", gb, wb)
	}
}

func TestList(t *testing.T) {
	srv, _ := newServer(t)

	expect(t, do(t, srv, http.MethodGet, "/api/v2/organizations/", ""), 200, `{
		"count": 2, "next": null, "previous": null, "results": [
		{"id":2,"type":"organization","url":"/api/v2/organizations/2/","related":{"teams":"/api/v2/organizations/2/teams/"},"name":"Acme","description":""},
		{"id":1,"type":"organization","url":"/api/v2/organizations/1/","related":{"teams":"/api/v2/organizations/1/teams/"},"name":"Default","description":"default org"}]}`)

	// 物件的 url 使用請求所在的前綴。
	r := do(t, srv, http.MethodGet, "/api/controller/v2/organizations/?name=Acme", "")
	expect(t, r, 200, "")
	if !strings.Contains(r.body, `"url":"/api/controller/v2/organizations/2/"`) {
		t.Errorf("body = %s", r.body)
	}

	// ansible.platform 的 get_one：?or__id=N&or__name=N
	r = do(t, srv, http.MethodGet, "/api/v2/teams/?or__id=1&or__name=1&page_size=1", "")
	expect(t, r, 200, "")
	if !strings.Contains(r.body, `"count":1,`) {
		t.Errorf("body = %s", r.body)
	}

	// 分頁
	expect(t, do(t, srv, http.MethodGet, "/api/v2/teams/?page_size=2&page=2&order_by=id", ""), 200, `{
		"count": 6, "next": "/api/v2/teams/?order_by=id&page=3&page_size=2", "previous": "/api/v2/teams/?order_by=id&page=1&page_size=2",
		"results": [
		{"id":3,"type":"team","url":"/api/v2/teams/3/","related":{"named_url":"/api/v2/teams/ops++Acme/"},"name":"ops","organization":2},
		{"id":4,"type":"team","url":"/api/v2/teams/4/","related":{"named_url":"/api/v2/teams/a[+]b%2Fc++Acme/"},"name":"a+b/c","organization":2}]}`)
	expect(t, do(t, srv, http.MethodGet, "/api/v2/teams/?page=9", ""), 404, `{"detail":"Invalid page."}`)
	expect(t, do(t, srv, http.MethodGet, "/api/v2/users/?count_disabled=1", ""), 200,
		`{"results":[{"ID":1,"Username":"alice"},{"ID":2,"Username":"bob"}]}`)

	// 查詢參數的錯誤
	expect(t, do(t, srv, http.MethodGet, "/api/v2/organizations/?nope=1", ""), 400, `{"detail":"Organization has no field named 'nope'"}`)
	expect(t, do(t, srv, http.MethodGet, "/api/v2/organizations/?secret__startswith=a", ""), 403, `{"detail":"Filtering on field secret is not allowed."}`)
	expect(t, do(t, srv, http.MethodGet, "/api/v2/organizations/?name__regex=(", ""), 400, "")
	// 跨關聯篩選；search 比對 Schema.Search 的欄位
	r = do(t, srv, http.MethodGet, "/api/v2/teams/?organization__name=Default", "")
	if r.status != 200 || !strings.Contains(r.body, `"count":2,`) {
		t.Errorf("organization__name: %d %s", r.status, r.body)
	}
	r = do(t, srv, http.MethodGet, "/api/v2/organizations/?search=default+org", "")
	if r.status != 200 || !strings.Contains(r.body, `"count":1,`) || !strings.Contains(r.body, `"name":"Default"`) {
		t.Errorf("search: %d %s", r.status, r.body)
	}
	// Schema 沒有搜尋欄位時，search 不影響結果（與 DRF 的 SearchFilter 相同）。
	r = do(t, srv, http.MethodGet, "/api/v2/teams/?search=nothing", "")
	if r.status != 200 || !strings.Contains(r.body, `"count":6,`) {
		t.Errorf("search without fields: %d %s", r.status, r.body)
	}
}

func TestDetail(t *testing.T) {
	srv, _ := newServer(t)
	expect(t, do(t, srv, http.MethodGet, "/api/v2/organizations/1/", ""), 200,
		`{"id":1,"type":"organization","url":"/api/v2/organizations/1/","related":{"teams":"/api/v2/organizations/1/teams/"},"name":"Default","description":"default org"}`)
	expect(t, do(t, srv, http.MethodGet, "/api/v2/organizations/99/", ""), 404, `{"detail":"Not found."}`)
	// 沒有 named URL 的資源，非數字的 key 一律 404。
	expect(t, do(t, srv, http.MethodGet, "/api/v2/organizations/Default/", ""), 404, `{"detail":"Not found."}`)

	// named URL：同名的 team 以組織區分；+ 寫成 [+]、/ 以 %2F 編碼；沒有組織時第二段為空。
	for path, id := range map[string]string{
		"/api/v2/teams/ops++Default/":          `"id":1`,
		"/api/v2/teams/ops++Acme/":             `"id":3`,
		"/api/v2/teams/a[+]b%2Fc++Acme/":       `"id":4`,
		"/api/v2/teams/a%5B%2B%5Db%2Fc++Acme/": `"id":4`,
		"/api/v2/teams/orphan++/":              `"id":5`,
	} {
		r := do(t, srv, http.MethodGet, path, "")
		if r.status != 200 || !strings.Contains(r.body, id) {
			t.Errorf("GET %s = %d %s, want %s", path, r.status, r.body, id)
		}
	}
	expect(t, do(t, srv, http.MethodGet, "/api/v2/teams/ops/", ""), 404, `{"detail":"Not found."}`)
	expect(t, do(t, srv, http.MethodGet, "/api/v2/teams/ops++Nope/", ""), 404, `{"detail":"Not found."}`)

	// 不提供的方法
	r := do(t, srv, http.MethodDelete, "/api/v2/teams/1/", "")
	expect(t, r, 405, `{"detail":"Method \"DELETE\" not allowed."}`)
	if r.header.Get("Allow") != "GET, HEAD, OPTIONS" {
		t.Errorf("Allow = %q", r.header.Get("Allow"))
	}
}

func TestCreateUpdateDelete(t *testing.T) {
	srv, _ := newServer(t)

	r := do(t, srv, http.MethodPost, "/api/v2/organizations/", `{"name": "  New  ", "description": "d", "ignored": 1}`)
	expect(t, r, 201, `{"id":3,"type":"organization","url":"/api/v2/organizations/3/","related":{"teams":"/api/v2/organizations/3/teams/"},"name":"New","description":"d"}`)
	if r.header.Get("Location") != "/api/v2/organizations/3/" {
		t.Errorf("Location = %q", r.header.Get("Location"))
	}
	expect(t, do(t, srv, http.MethodPost, "/api/v2/organizations/", `{}`), 400, `{"name":["This field is required."]}`)
	expect(t, do(t, srv, http.MethodPost, "/api/v2/organizations/", `{"name": "Default"}`), 400, `{"name":["Organization with this Name already exists."]}`)
	expect(t, do(t, srv, http.MethodPost, "/api/v2/organizations/", `[]`), 400, `{"__all__":["Invalid data. Expected a dictionary, but got list."]}`)

	// PATCH 只改送出的欄位；PUT 要帶必填欄位。
	expect(t, do(t, srv, http.MethodPatch, "/api/v2/organizations/3/", `{"description": ""}`), 200,
		`{"id":3,"type":"organization","url":"/api/v2/organizations/3/","related":{"teams":"/api/v2/organizations/3/teams/"},"name":"New","description":""}`)
	expect(t, do(t, srv, http.MethodPut, "/api/v2/organizations/3/", `{"description": "x"}`), 400, `{"name":["This field is required."]}`)
	expect(t, do(t, srv, http.MethodPut, "/api/v2/organizations/3/", `{"name": "Renamed"}`), 200, "")
	expect(t, do(t, srv, http.MethodPatch, "/api/v2/organizations/99/", `{}`), 404, `{"detail":"Not found."}`)

	expect(t, do(t, srv, http.MethodDelete, "/api/v2/organizations/1/", ""), 403, `{"detail":"You do not have permission to perform this action."}`)
	r = do(t, srv, http.MethodDelete, "/api/v2/organizations/3/", "")
	expect(t, r, 204, "")
	if r.body != "" {
		t.Errorf("204 body = %q", r.body)
	}
	expect(t, do(t, srv, http.MethodGet, "/api/v2/organizations/3/", ""), 404, "")
}

func TestSubList(t *testing.T) {
	srv, _ := newServer(t)

	r := do(t, srv, http.MethodGet, "/api/v2/organizations/1/teams/?order_by=name", "")
	expect(t, r, 200, "")
	if !strings.Contains(r.body, `"count":2,`) || strings.Index(r.body, `"dev"`) > strings.Index(r.body, `"ops"`) {
		t.Errorf("body = %s", r.body)
	}
	expect(t, do(t, srv, http.MethodGet, "/api/v2/organizations/9/teams/", ""), 404, `{"detail":"Not found."}`)

	// 在父物件下建立
	r = do(t, srv, http.MethodPost, "/api/v2/organizations/2/teams/", `{"name": "qa"}`)
	expect(t, r, 201, `{"id":6,"type":"team","url":"/api/v2/teams/6/","related":{"named_url":"/api/v2/teams/qa++Acme/"},"name":"qa","organization":2}`)
	if r.header.Get("Location") != "/api/v2/teams/6/" {
		t.Errorf("Location = %q", r.header.Get("Location"))
	}

	// associate／disassociate（以 named URL 指定父物件也可以）
	expect(t, do(t, srv, http.MethodPost, "/api/v2/teams/ops++Default/users/", `{"id": 2}`), 204, "")
	expect(t, do(t, srv, http.MethodPost, "/api/v2/teams/1/users/", `{"id": 2}`), 204, "") // 冪等
	expect(t, do(t, srv, http.MethodGet, "/api/v2/teams/1/users/", ""), 200,
		`{"count":2,"next":null,"previous":null,"results":[{"ID":1,"Username":"alice"},{"ID":2,"Username":"bob"}]}`)
	expect(t, do(t, srv, http.MethodPost, "/api/v2/teams/1/users/", `{"id": 1, "disassociate": true}`), 204, "")
	expect(t, do(t, srv, http.MethodGet, "/api/v2/teams/1/users/?username=bob", ""), 200,
		`{"count":1,"next":null,"previous":null,"results":[{"ID":2,"Username":"bob"}]}`)

	expect(t, do(t, srv, http.MethodPost, "/api/v2/teams/1/users/", `{"id": 99}`), 400, `{"detail":"User matching query does not exist."}`)
	expect(t, do(t, srv, http.MethodPost, "/api/v2/teams/1/users/", `{"id": "2"}`), 400, `{"msg":"\"id\" field must be an integer."}`)
	expect(t, do(t, srv, http.MethodPost, "/api/v2/teams/1/users/", `{}`), 400, `{"msg":"User 'id' field is missing."}`)
	expect(t, do(t, srv, http.MethodPost, "/api/v2/teams/1/users/", `{"disassociate": true}`), 400, `{"msg":"\"id\" is required to disassociate"}`)
	// 負數 id 不會被當成 named URL。
	expect(t, do(t, srv, http.MethodPost, "/api/v2/teams/1/users/", `{"id": -5}`), 400, `{"detail":"User matching query does not exist."}`)
}

// Visible 的可見範圍套用在列表、詳細頁、子端點的父物件與子物件，以及 associate 的對象。
func TestVisible(t *testing.T) {
	srv, _ := newServer(t)
	r := do(t, srv, http.MethodGet, "/api/v2/organizations/?name=Hidden", "")
	if r.status != 200 || !strings.Contains(r.body, `"count":0,`) {
		t.Errorf("list: %d %s", r.status, r.body)
	}
	expect(t, do(t, srv, http.MethodGet, "/api/v2/organizations/100/", ""), 404, `{"detail":"Not found."}`)
	expect(t, do(t, srv, http.MethodPatch, "/api/v2/organizations/100/", `{"name": "x"}`), 404, "")
	expect(t, do(t, srv, http.MethodGet, "/api/v2/organizations/100/teams/", ""), 404, "")
	r = do(t, srv, http.MethodGet, "/api/v2/teams/1/users/?count_disabled=1", "")
	if strings.Contains(r.body, "ghost") {
		t.Errorf("sublist shows hidden user: %s", r.body)
	}
	expect(t, do(t, srv, http.MethodPost, "/api/v2/teams/1/users/", `{"id": 100}`), 400, `{"detail":"User matching query does not exist."}`)
}

func TestOptions(t *testing.T) {
	srv, _ := newServer(t)
	r := do(t, srv, http.MethodOptions, "/api/v2/organizations/", "")
	expect(t, r, 200, `{
		"name": "Organization List", "description": "",
		"renders": ["application/json"], "parses": ["application/json"],
		"actions": {
			"GET": {"id": {"type":"integer","hidden":false,"label":"ID"}, "name": {"type":"string","hidden":false,"label":"Name"}},
			"POST": {"name": {"type":"string","required":true,"hidden":false,"read_only":false,"label":"Name","max_length":512}}
		},
		"types": ["organization"], "search_fields": ["name", "description"], "max_page_size": 200}`)
	if r.header.Get("Allow") != "GET, POST, HEAD, OPTIONS" {
		t.Errorf("Allow = %q", r.header.Get("Allow"))
	}
	r = do(t, srv, http.MethodOptions, "/api/v2/organizations/1/", "")
	expect(t, r, 200, "")
	if r.header.Get("Allow") != "GET, PUT, PATCH, DELETE, HEAD, OPTIONS" || !strings.Contains(r.body, `"PUT"`) {
		t.Errorf("Allow = %q, body %s", r.header.Get("Allow"), r.body)
	}
}
