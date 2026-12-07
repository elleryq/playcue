package store_test

import (
	"net/url"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/storetest"
)

// teams 與 users 互相關聯，先宣告再於 init 中填入內容，避免初始化循環。
var (
	teamSchema = new(query.Schema)
	userSchema = new(query.Schema)
	orgSchema  = &query.Schema{
		Model: "Organization", Type: "organization", Table: "organizations {t}",
		Fields: []query.Field{
			{Name: "id", Column: "{t}.id", Type: query.Int},
			{Name: "name", Column: "{t}.name", Type: query.String},
			{Name: "description", Column: "{t}.description", Type: query.String},
			{Name: "created", Column: "{t}.created", Type: query.Time},
		},
		Search: []string{"name", "description"},
		Order:  []string{"name"},
	}
)

func init() {
	*teamSchema = query.Schema{
		Model: "Team", Type: "team", Table: "teams {t}",
		Fields: []query.Field{
			{Name: "id", Column: "{t}.id", Type: query.Int},
			{Name: "name", Column: "{t}.name", Type: query.String},
			{Name: "organization", Column: "{t}.organization_id", Type: query.Ref, Relation: &query.Relation{
				Schema: orgSchema,
				From:   "organizations {r}",
				Where:  "{r}.id = {t}.organization_id",
			}},
			{Name: "users", Relation: &query.Relation{
				Schema: userSchema,
				From:   "team_members {r}m JOIN users {r} ON {r}.id = {r}m.user_id",
				Where:  "{r}m.team_id = {t}.id",
			}},
		},
		Order: []string{"name"},
	}
	*userSchema = query.Schema{
		Model: "User", Type: "user", Table: "users {t}",
		Fields: []query.Field{
			{Name: "id", Column: "{t}.id", Type: query.Int},
			{Name: "username", Column: "{t}.username", Type: query.String},
			{Name: "is_superuser", Column: "{t}.is_superuser", Type: query.Bool},
			{Name: "teams", Relation: &query.Relation{
				Schema: teamSchema,
				From:   "team_members {r}m JOIN teams {r} ON {r}.id = {r}m.team_id",
				Where:  "{r}m.user_id = {t}.id",
			}},
		},
		Search: []string{"username"},
		Order:  []string{"username"},
	}
}

const listFixture = `
CREATE TABLE organizations (id bigint PRIMARY KEY, name text NOT NULL, description text, created timestamptz NOT NULL);
CREATE TABLE teams (id bigint PRIMARY KEY, name text NOT NULL, organization_id bigint REFERENCES organizations);
CREATE TABLE users (id bigint PRIMARY KEY, username text NOT NULL, is_superuser boolean NOT NULL);
CREATE TABLE team_members (team_id bigint REFERENCES teams, user_id bigint REFERENCES users);
INSERT INTO organizations VALUES
  (1, 'Default', 'the default org', '2026-12-01T00:00:00Z'),
  (2, 'Acme_Corp', NULL, '2026-12-02T00:00:00Z'),
  (3, 'Beta%', 'percent', '2026-12-03T00:00:00Z');
INSERT INTO teams VALUES (1, 'ops', 1), (2, 'dev', 2), (3, 'orphan', NULL), (4, 'qa', 3);
INSERT INTO users VALUES (1, 'admin', true), (2, 'alice', false), (3, 'bob', false);
INSERT INTO team_members VALUES (1, 2), (2, 2), (2, 3);
`

func listDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := store.Open(t.Context(), storetest.NewDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(t.Context(), listFixture); err != nil {
		t.Fatal(err)
	}
	return pool
}

type row struct {
	ID int64 `db:"id"`
}

func ids(t *testing.T, pool *pgxpool.Pool, s *query.Schema, rawQuery string) []int64 {
	t.Helper()
	v, err := url.ParseQuery(rawQuery)
	if err != nil {
		t.Fatal(err)
	}
	q, err := query.Parse(s, v)
	if err != nil {
		t.Fatalf("Parse(%q): %v", rawQuery, err)
	}
	rows, err := store.List[row](t.Context(), pool, q, "{t}.id", -1, 0)
	if err != nil {
		t.Fatalf("List(%q): %v", rawQuery, err)
	}
	n, err := store.Count(t.Context(), pool, q)
	if err != nil {
		t.Fatalf("Count(%q): %v", rawQuery, err)
	}
	if n != int64(len(rows)) {
		t.Errorf("Count(%q) = %d, List returned %d rows", rawQuery, n, len(rows))
	}
	out := []int64{}
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

func TestListQueries(t *testing.T) {
	pool := listDB(t)
	tests := []struct {
		schema *query.Schema
		query  string
		want   []int64
	}{
		// 預設排序：name，再以 id。資料刻意讓排序結果不受資料庫 collation 影響。
		{orgSchema, "", []int64{2, 3, 1}},
		{orgSchema, "name=Default", []int64{1}},
		{orgSchema, "name__iexact=default", []int64{1}},
		// LIKE 的特殊字元要跳脫：_ 與 % 是字面上的字元
		{orgSchema, "name__contains=_", []int64{2}},
		{orgSchema, "name__icontains=%25", []int64{3}},
		{orgSchema, "name__istartswith=acme", []int64{2}},
		{orgSchema, "name__icontains=E", []int64{2, 3, 1}},
		{orgSchema, "name__endswith=Corp", []int64{2}},
		{orgSchema, "name__regex=^[AB]", []int64{2, 3}},
		{orgSchema, "name__iregex=^(acme|BETA)", []int64{2, 3}},
		{orgSchema, "id__gte=2&id__lt=3", []int64{2}},
		{orgSchema, "id__in=1,3", []int64{3, 1}},
		{orgSchema, "description__isnull=true", []int64{2}},
		// not__ 包含欄位為 NULL 的列（與 Django 的 exclude 相同）
		{orgSchema, "not__description=percent", []int64{2, 1}},
		{orgSchema, "or__id=1&or__name=Beta%25", []int64{3, 1}},
		{orgSchema, "created__gt=2026-12-01T12:00:00Z", []int64{2, 3}},
		{orgSchema, "created__lte=2026-12-02", []int64{2, 1}},
		// search：每個詞符合任一搜尋欄位，所有詞都要符合
		{orgSchema, "search=default", []int64{1}},
		{orgSchema, "search=beta+percent", []int64{3}},
		{orgSchema, "search=acme,default", []int64{}},
		{orgSchema, "order_by=-created", []int64{3, 2, 1}},
		{orgSchema, "order_by=-description", []int64{2, 1, 3}}, // DESC 時 NULL 在前，與 PostgreSQL／Django 相同
		{orgSchema, "type=team", []int64{}},
		{teamSchema, "organization=1", []int64{1}},
		{teamSchema, "organization=null", []int64{3}},
		{teamSchema, "organization__isnull=false", []int64{2, 1, 4}},
		{teamSchema, "organization__name__icontains=a", []int64{2, 1, 4}},
		// 沒有組織，或組織的 description 是 NULL
		{teamSchema, "organization__description__isnull=true", []int64{2, 3}},
		{teamSchema, "not__organization__name=Default", []int64{2, 3, 4}},
		{teamSchema, "order_by=organization__name", []int64{2, 4, 1, 3}},
		{teamSchema, "users=2", []int64{2, 1}},
		{teamSchema, "users__username=bob", []int64{2}},
		{teamSchema, "users__isnull=true", []int64{3, 4}},
		{userSchema, "teams__name=dev", []int64{2, 3}},
		{userSchema, "teams__organization__name=Default", []int64{2}},
		{userSchema, "not__teams=1", []int64{1, 3}},
		{userSchema, "is_superuser=false&order_by=-username", []int64{3, 2}},
		{userSchema, "teams__in=1,2", []int64{2, 3}}, // 符合兩個 team 的 alice 只出現一次
	}
	for _, tt := range tests {
		t.Run(tt.schema.Type+"?"+tt.query, func(t *testing.T) {
			if got := ids(t, pool, tt.schema, tt.query); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ids = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestListPaging(t *testing.T) {
	pool := listDB(t)
	q := query.New(orgSchema)
	rows, err := store.List[row](t.Context(), pool, q, "{t}.id", 2, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].ID != 3 || rows[1].ID != 1 {
		t.Errorf("rows = %v, want [3 1]", rows)
	}
}

// 正規表示式的語法錯誤由 PostgreSQL 回報，轉成 400 的 *query.Error。
func TestListInvalidRegex(t *testing.T) {
	pool := listDB(t)
	q, err := query.Parse(orgSchema, url.Values{"name__regex": {"("}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.List[row](t.Context(), pool, q, "{t}.id", -1, 0)
	if e, ok := query.AsError(err); !ok || e.Forbidden {
		t.Errorf("List err = %v, want 400 *query.Error", err)
	}
	_, err = store.Count(t.Context(), pool, q)
	if _, ok := query.AsError(err); !ok {
		t.Errorf("Count err = %v, want *query.Error", err)
	}
}
