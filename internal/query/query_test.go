package query

import (
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// 測試用的 Schema：organization ←(FK) team ←(多對多) user。
var (
	orgSchema = &Schema{
		Model: "Organization", Type: "organization", Table: "organizations {t}",
		Fields: []Field{
			{Name: "id", Column: "{t}.id", Type: Int},
			{Name: "name", Column: "{t}.name", Type: String},
			{Name: "created", Column: "{t}.created", Type: Time},
		},
		Search: []string{"name"},
		Order:  []string{"name"},
	}
	teamSchema = &Schema{
		Model: "Team", Type: "team", Table: "teams {t}",
		Fields: []Field{
			{Name: "id", Column: "{t}.id", Type: Int},
			{Name: "name", Column: "{t}.name", Type: String},
			{Name: "organization", Column: "{t}.organization_id", Type: Ref, Relation: &Relation{
				Schema: orgSchema,
				From:   "organizations {r}",
				Where:  "{r}.id = {t}.organization_id",
			}},
		},
	}
	userSchema = &Schema{
		Model: "User", Type: "user", Table: "users {t}",
		Fields: []Field{
			{Name: "id", Column: "{t}.id", Type: Int},
			{Name: "username", Column: "{t}.username", Type: String},
			{Name: "email", Column: "{t}.email", Type: String},
			{Name: "is_superuser", Column: "{t}.is_superuser", Type: Bool},
			{Name: "password", Column: "{t}.password", Type: String, Private: true},
			{Name: "teams", Relation: &Relation{
				Schema: teamSchema,
				From:   "team_members {r}m JOIN teams {r} ON {r}.id = {r}m.team_id",
				Where:  "{r}m.user_id = {t}.id",
			}},
		},
		Search: []string{"username", "email"},
	}
)

func TestParseSQL(t *testing.T) {
	tests := []struct {
		name   string
		schema *Schema
		query  string
		where  string
		order  string
		args   []any
	}{
		{
			name: "no params", schema: orgSchema, query: "",
			where: "TRUE", order: "t0.name, t0.id",
		},
		{
			name: "exact and lookups", schema: orgSchema, query: "name=a&id__gt=3&name__icontains=x_%25",
			where: `(t0.id > $1 AND t0.name = $2 AND UPPER(t0.name::text) LIKE UPPER($3::text))`,
			order: "t0.name, t0.id",
			args:  []any{int64(3), "a", `%x\_\%%`},
		},
		{
			// ansible.platform 的 get_one 以 or__id 與 or__name 查詢。
			name: "or", schema: orgSchema, query: "or__id=5&or__name=5",
			where: "(t0.id = $1 OR t0.name = $2)", order: "t0.name, t0.id",
			args: []any{int64(5), "5"},
		},
		{
			name: "not", schema: orgSchema, query: "not__name=a",
			where: "(t0.name = $1) IS NOT TRUE", order: "t0.name, t0.id", args: []any{"a"},
		},
		{
			name: "pk and in", schema: orgSchema, query: "pk__in=1,2",
			where: "t0.id = ANY($1)", order: "t0.name, t0.id", args: []any{[]int64{1, 2}},
		},
		{
			name: "fk id and null", schema: teamSchema, query: "organization=null",
			where: "t0.organization_id IS NULL", order: "t0.id",
		},
		{
			name: "across fk", schema: teamSchema, query: "organization__name__startswith=a",
			where: "EXISTS (SELECT 1 FROM organizations t1 WHERE t1.id = t0.organization_id AND t1.name::text LIKE $1)",
			order: "t0.id", args: []any{"a%"},
		},
		{
			name: "across fk isnull", schema: teamSchema, query: "organization__name__isnull=true",
			where: "(EXISTS (SELECT 1 FROM organizations t1 WHERE t1.id = t0.organization_id AND t1.name IS NOT NULL)) IS NOT TRUE",
			order: "t0.id",
		},
		{
			name: "to-many implicit id", schema: userSchema, query: "teams=3",
			where: "EXISTS (SELECT 1 FROM team_members t1m JOIN teams t1 ON t1.id = t1m.team_id WHERE t1m.user_id = t0.id AND t1.id = $1)",
			order: "t0.id", args: []any{int64(3)},
		},
		{
			name: "search", schema: userSchema, query: "search=" + url.QueryEscape(`al "b c"`),
			where: `((UPPER(t0.username::text) LIKE UPPER($1::text) OR UPPER(t0.email::text) LIKE UPPER($2::text)) AND (UPPER(t0.username::text) LIKE UPPER($3::text) OR UPPER(t0.email::text) LIKE UPPER($4::text)))`,
			order: "t0.id", args: []any{"%al%", "%al%", "%b c%", "%b c%"},
		},
		{
			name: "order by", schema: teamSchema, query: "order_by=-organization__name,type",
			where: "TRUE",
			order: "(SELECT t1.name FROM organizations t1 WHERE t1.id = t0.organization_id) DESC, t0.id",
		},
		{
			name: "order stops at id", schema: orgSchema, query: "order=-id",
			where: "TRUE", order: "t0.id DESC",
		},
		{
			name: "type match", schema: orgSchema, query: "type=team,organization",
			where: "TRUE", order: "t0.name, t0.id",
		},
		{
			name: "type mismatch", schema: orgSchema, query: "type=team",
			where: "FALSE", order: "t0.name, t0.id",
		},
		{
			name: "reserved ignored", schema: orgSchema, query: "page=2&page_size=5&count_disabled=1&format=json",
			where: "TRUE", order: "t0.name, t0.id",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, err := url.ParseQuery(tt.query)
			if err != nil {
				t.Fatal(err)
			}
			q, err := Parse(tt.schema, v)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			sql, args := q.Select("{t}.id", 10, 20)
			table := strings.ReplaceAll(tt.schema.Table, "{t}", "t0")
			want := "SELECT t0.id FROM " + table + " WHERE " + tt.where + " ORDER BY " + tt.order + " LIMIT 10 OFFSET 20"
			if sql != want {
				t.Errorf("sql =\n%s\nwant\n%s", sql, want)
			}
			if len(args) != 0 || len(tt.args) != 0 {
				if !reflect.DeepEqual(args, tt.args) {
					t.Errorf("args = %#v, want %#v", args, tt.args)
				}
			}
		})
	}
}

// across fk 的期望值：關聯資源上的條件要用關聯的別名 t1。
func TestAcrossRelationUsesRelatedAlias(t *testing.T) {
	q, err := Parse(teamSchema, url.Values{"organization__name": {"a"}})
	if err != nil {
		t.Fatal(err)
	}
	sql, _ := q.Count()
	want := "SELECT count(*) FROM teams t0 WHERE EXISTS (SELECT 1 FROM organizations t1 WHERE t1.id = t0.organization_id AND t1.name = $1)"
	if sql != want {
		t.Errorf("sql =\n%s\nwant\n%s", sql, want)
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		schema    *Schema
		query     string
		forbidden bool
		detail    string
	}{
		{orgSchema, "nope=1", false, "Organization has no field named 'nope'"},
		{teamSchema, "organization__nope=1", false, "Organization has no field named 'nope'"},
		{orgSchema, "name__foo=1", false, "No related model for field foo."},
		{orgSchema, "__icontains=1", false, "Query string field name not provided."},
		{userSchema, "password=x", true, "Filtering on field password is not allowed."},
		{userSchema, "password__startswith=x", true, "Filtering on field password is not allowed."},
		{userSchema, "order_by=password", true, "Filtering on field password is not allowed."},
		{orgSchema, "id=abc", false, `["“abc” value must be an integer."]`},
		{orgSchema, "id__in=", false, "cannot provide empty value for __in"},
		{orgSchema, "id__in=1,x", false, `["“x” value must be an integer."]`},
		{orgSchema, "id__iexact=1", false, "id is not a text field and cannot be filtered by case-insensitive search"},
		{orgSchema, "name__isnull=maybe", false, `Unable to convert "maybe" to boolean`},
		{userSchema, "is_superuser=yes", false, `Unable to convert "yes" to boolean`},
		{orgSchema, "created__gt=yesterday", false, `["“yesterday” value has an invalid format. It must be in YYYY-MM-DD HH:MM[:ss[.uuuuuu]][TZ] format."]`},
		{teamSchema, "organization=abc", false, "Invalid organization id: abc"},
		{orgSchema, "nämé=1", false, "nämé is not an allowed field name. Must be ascii encodable."},
		{teamSchema, "organization__search=x", false, "organization__search: searching across related objects (__search) is not supported"},
		{userSchema, "order_by=teams__name", false, "Cannot order by teams__name: ordering across a to-many relationship is not supported."},
		{orgSchema, "order_by=nope", false, "Organization has no field named 'nope'"},
		// 停在 to-many 關聯的排序（曾經產生不合法的 SQL）
		{userSchema, "order_by=teams", false, "Cannot order by teams: ordering across a to-many relationship is not supported."},
		{userSchema, "order_by=-teams", false, "Cannot order by -teams: ordering across a to-many relationship is not supported."},
		{orgSchema, "name=a%00b", false, "A string literal cannot contain NUL (0x00) characters."},
		{userSchema, "search=a%00", false, "A string literal cannot contain NUL (0x00) characters."},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			v, err := url.ParseQuery(tt.query)
			if err != nil {
				t.Fatal(err)
			}
			_, err = Parse(tt.schema, v)
			e, ok := AsError(err)
			if !ok {
				t.Fatalf("err = %v, want *Error", err)
			}
			if e.Forbidden != tt.forbidden || e.Detail != tt.detail {
				t.Errorf("err = {Forbidden: %v, Detail: %q}, want {%v, %q}", e.Forbidden, e.Detail, tt.forbidden, tt.detail)
			}
		})
	}
}

func TestConvertValues(t *testing.T) {
	q, err := Parse(orgSchema, url.Values{"created__gte": {"2026-12-01 08:30"}, "id__lt": {" 7"}})
	if err != nil {
		t.Fatal(err)
	}
	_, args := q.Count()
	want := []any{time.Date(2026, 12, 1, 8, 30, 0, 0, time.UTC), int64(7)}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("args = %#v, want %#v", args, want)
	}

	q, err = Parse(teamSchema, url.Values{"organization__in": {"1,null,2"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, args = q.Count(); !reflect.DeepEqual(args, []any{[]int64{1, 2}}) {
		t.Errorf("args = %#v", args)
	}
}

// 不合法的 UTF-8 換成 U+FFFD（與 Django 解碼 QueryDict 相同）；參數重複時取最後一個值。
func TestParseValueHandling(t *testing.T) {
	v, _ := url.ParseQuery("name=a%ffb&search=first&search=last&order_by=-name&order_by=created")
	q, err := Parse(orgSchema, v)
	if err != nil {
		t.Fatal(err)
	}
	sql, args := q.Select("{t}.id", -1, 0)
	want := []any{"a\uFFFDb", "%last%"}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("args = %#v, want %#v", args, want)
	}
	if !strings.HasSuffix(sql, "ORDER BY t0.created, t0.name, t0.id") {
		t.Errorf("sql = %s", sql)
	}
}

func TestSearchTerms(t *testing.T) {
	tests := map[string][]string{
		"":                  nil,
		"a b":               {"a", "b"},
		"a,b  c":            {"a", "b", "c"},
		`"a b",c`:           {`"a b"`, "c"}, // 與 DRF 相同：不是整段以引號包住，引號保留
		`'it\'s' x`:         {"it's", "x"},
		` , `:               nil,
		`"unterminated a`:   {`"unterminated a`},
		"tab\tsep\nnewline": {"tab", "sep", "newline"},
	}
	for in, want := range tests {
		if got := searchTerms(in); !reflect.DeepEqual(got, want) {
			t.Errorf("searchTerms(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestProgrammaticConds(t *testing.T) {
	q := New(teamSchema)
	q.And(teamSchema.Eq("organization__name", "o"))
	q.And(SQL(func(arg func(any) string, t string) string {
		return t + ".id IN (SELECT team_id FROM team_members WHERE user_id = " + arg(9) + ")"
	}))
	q.And(Not(Or(teamSchema.Eq("id", 1), teamSchema.Eq("organization", nil))))
	sql, args := q.Count()
	want := "SELECT count(*) FROM teams t0 WHERE (EXISTS (SELECT 1 FROM organizations t1 WHERE t1.id = t0.organization_id AND t1.name = $1)" +
		" AND (t0.id IN (SELECT team_id FROM team_members WHERE user_id = $2))" +
		" AND ((t0.id = $3 OR t0.organization_id IS NULL)) IS NOT TRUE)"
	if sql != want {
		t.Errorf("sql =\n%s\nwant\n%s", sql, want)
	}
	if !reflect.DeepEqual(args, []any{"o", 9, 1}) {
		t.Errorf("args = %#v", args)
	}
}

var embeddedSchema = &Schema{
	Model: "Entry", Table: "entries {t}",
	Fields: []Field{
		{Name: "id", Column: "{t}.id", Type: Int},
		{Name: "team", Relation: &Relation{
			Schema: &Schema{Model: "team", Fields: []Field{
				{Name: "id", Column: "{t}.id", Type: Int},
				{Name: "name", Column: "{t}.name", Type: String},
			}},
			Embedded: []Embedded{
				{Where: "{t}.object_type = 'team'", Columns: map[string]string{"{t}.id": "{t}.object_id", "{t}.name": "{t}.object_name"}},
				{Where: "{t}.related_type = 'team'", Columns: map[string]string{"{t}.id": "{t}.related_id", "{t}.name": "{t}.related_name"}},
			},
		}},
	},
	FilterFirst: 10,
}

// 嵌入的關聯直接比較目前資料列的欄位，每一組以 OR 連接。
func TestEmbeddedRelation(t *testing.T) {
	for _, s := range []*Schema{embeddedSchema, orgSchema, teamSchema} {
		if err := s.Check(); err != nil {
			t.Error(err)
		}
	}
	withColumn := *embeddedSchema
	withColumn.Fields = slices.Clone(embeddedSchema.Fields)
	withColumn.Fields[1].Column = "{t}.object_id"
	if withColumn.Check() == nil {
		t.Error("Check passed an embedded relation with a column")
	}
	for query, want := range map[string]string{
		"team=5": "((t0.object_type = 'team' AND t0.object_id = $1) OR (t0.related_type = 'team' AND t0.related_id = $2))",
		"not__team__name__startswith=a": "(((t0.object_type = 'team' AND t0.object_name::text LIKE $1) OR " +
			"(t0.related_type = 'team' AND t0.related_name::text LIKE $2))) IS NOT TRUE",
	} {
		v, _ := url.ParseQuery(query)
		q, err := Parse(embeddedSchema, v)
		if err != nil {
			t.Fatal(err)
		}
		if sql, _ := q.Count(); sql != "SELECT count(*) FROM entries t0 WHERE "+want {
			t.Errorf("%s:\n%s\nwant WHERE %s", query, sql, want)
		}
	}
}

// 只有一組的嵌入關聯可以有 Column：與外鍵相同，可以直接比較與排序，經過它排序時直接使用對應的運算式。
func TestEmbeddedToOne(t *testing.T) {
	user := &Schema{Model: "User", Fields: []Field{
		{Name: "id", Column: "{t}.id", Type: Int},
		{Name: "username", Column: "{t}.username", Type: String},
	}}
	columns := map[string]string{"{t}.id": "{t}.actor_id", "{t}.username": "{t}.actor_username"}
	schema := func(groups ...Embedded) *Schema {
		return &Schema{Model: "Entry", Table: "entries {t}", Fields: []Field{
			{Name: "id", Column: "{t}.id", Type: Int},
			{Name: "actor", Column: "{t}.actor_id", Type: Ref, Relation: &Relation{Schema: user, Embedded: groups}},
		}}
	}
	always := schema(Embedded{Columns: columns})
	if err := always.Check(); err != nil {
		t.Error(err)
	}
	// 以 Column 比較時不看 Where，所以有 Column 時只能有一組且沒有 Where。
	if schema(Embedded{Columns: columns}, Embedded{Columns: columns}).Check() == nil {
		t.Error("Check passed several groups with a column")
	}
	if schema(Embedded{Where: "{t}.kind = 'u'", Columns: columns}).Check() == nil {
		t.Error("Check passed a group with a condition and a column")
	}
	for _, c := range []struct {
		schema       *Schema
		query, where string
		order        string
	}{
		{always, "actor=5", "t0.actor_id = $1", "t0.id"},
		{always, "actor__username=a&order_by=-actor__username", "t0.actor_username = $1", "t0.actor_username DESC, t0.id"},
		{always, "actor__username__isnull=true", "(t0.actor_username IS NOT NULL) IS NOT TRUE", "t0.id"},
		{always, "order_by=actor", "TRUE", "t0.actor_id, t0.id"},
		{always, "or__actor__id=5&or__id=1", "(t0.actor_id = $1 OR t0.id = $2)", "t0.id"},
	} {
		v, _ := url.ParseQuery(c.query)
		q, err := Parse(c.schema, v)
		if err != nil {
			t.Fatalf("%s: %v", c.query, err)
		}
		want := "SELECT t0.id FROM entries t0 WHERE " + c.where + " ORDER BY " + c.order + " LIMIT 25"
		if sql, _ := q.Select("{t}.id", 25, 0); sql != want {
			t.Errorf("%s:\n%s\nwant\n%s", c.query, sql, want)
		}
	}
}

// 嵌入的關聯缺少欄位的對應，或在其中再走到關聯，都是程式錯誤。
func TestEmbeddedRelationPanics(t *testing.T) {
	team := embeddedSchema.Fields[1].Relation.Schema
	nested := &Schema{Model: "team", Fields: []Field{
		{Name: "id", Column: "{t}.id", Type: Int},
		{Name: "organization", Relation: &Relation{Schema: orgSchema, From: "organizations {r}", Where: "{r}.id = {t}.organization_id"}},
	}}
	for name, c := range map[string]struct {
		schema  *Schema
		columns map[string]string
		path    string
	}{
		"missing column":  {team, map[string]string{"{t}.id": "{t}.object_id"}, "team__name"},
		"nested relation": {nested, map[string]string{"{t}.id": "{t}.object_id"}, "team__organization__name"},
	} {
		s := &Schema{Model: "Entry", Table: "entries {t}", Fields: []Field{
			{Name: "id", Column: "{t}.id", Type: Int},
			{Name: "team", Relation: &Relation{Schema: c.schema, Embedded: []Embedded{{Where: "TRUE", Columns: c.columns}}}},
		}}
		if err := s.Check(); err == nil {
			t.Errorf("%s: Check passed", name)
		}
		func() {
			defer func() {
				if r, _ := recover().(string); !strings.HasPrefix(r, "query: ") {
					t.Errorf("%s: panic %q", name, r)
				}
			}()
			q := New(s)
			q.And(s.Eq(c.path, "x"))
			q.Count()
		}()
	}
}

// 已知的筆數不超過 FilterFirst 時，先在 CTE 中篩選再排序；加上條件後不再使用之前的筆數。
func TestFilterFirst(t *testing.T) {
	const where = "((t0.object_type = 'team' AND t0.object_id = $1) OR (t0.related_type = 'team' AND t0.related_id = $2))"
	normal := "SELECT t0.id FROM entries t0 WHERE " + where + " ORDER BY t0.id LIMIT 25"
	first := "WITH t0 AS MATERIALIZED (SELECT t0.* FROM entries t0 WHERE " + where + ") SELECT t0.id FROM t0 ORDER BY t0.id LIMIT 25"
	for _, c := range []struct {
		count int64
		want  string
	}{{-1, normal}, {0, first}, {10, first}, {11, normal}} {
		q := New(embeddedSchema)
		q.And(embeddedSchema.Eq("team", 5))
		q.SetCount(c.count)
		if sql, _ := q.Select("{t}.id", 25, 0); sql != c.want {
			t.Errorf("count %d:\n%s\nwant\n%s", c.count, sql, c.want)
		}
	}
	q := New(embeddedSchema)
	q.SetCount(1)
	q.And(embeddedSchema.Eq("team", 5))
	if sql, _ := q.Select("{t}.id", 25, 0); sql != normal {
		t.Errorf("after And:\n%s\nwant\n%s", sql, normal)
	}
	// 沒有設定 FilterFirst 的資源不受影響，沒有符合的資料列時也一樣。
	q = New(orgSchema)
	q.SetCount(0)
	if sql, _ := q.Select("{t}.id", 25, 0); strings.HasPrefix(sql, "WITH") {
		t.Errorf("without FilterFirst: %s", sql)
	}
}
