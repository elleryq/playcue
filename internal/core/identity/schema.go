package identity

import "github.com/elleryq/playcue/internal/query"

// 互相關聯的 Schema 先宣告，在 init 中填入內容，避免初始化循環。
var (
	// UserSchema 是使用者可以篩選、排序與搜尋的欄位。password 不可篩選。
	UserSchema = new(query.Schema)
	// OrganizationSchema 是組織可以篩選、排序與搜尋的欄位。
	OrganizationSchema = new(query.Schema)
	// TeamSchema 是團隊可以篩選、排序與搜尋的欄位。
	TeamSchema = new(query.Schema)
)

// userRefSchema 是經過關聯篩選使用者時可以使用的欄位：只有 summary_fields 中本來就有的欄位，避免以條件
// 猜出看不到的使用者的 email 等欄位（ADR 0036）。不再有關聯。欄位與 identityapi.UserSummary 相同，修改時
// 兩邊要一起改。
var userRefSchema = &query.Schema{
	Model: "User", Type: "user", Table: "users {t}",
	Fields: []query.Field{
		{Name: "id", Column: "{t}.id", Type: query.Int},
		{Name: "username", Column: "{t}.username", Type: query.String},
		{Name: "first_name", Column: "{t}.first_name", Type: query.String},
		{Name: "last_name", Column: "{t}.last_name", Type: query.String},
	},
}

// UserRef 回傳指向使用者的關聯欄位（created_by、角色指派的 user 等），column 是外鍵欄位。經過它只能以
// id、username、first_name、last_name 篩選與排序（ADR 0036）；以 EXISTS 指向使用者的關聯都要使用它。
func UserRef(name, column string) query.Field {
	return query.Field{
		Name: name, Column: "{t}." + column, Type: query.Ref,
		Relation: &query.Relation{Schema: userRefSchema, From: "users {r}", Where: "{r}.id = {t}." + column},
	}
}

func init() {
	*UserSchema = query.Schema{
		Model: "User", Type: "user", Table: "users {t}",
		Fields: []query.Field{
			{Name: "id", Column: "{t}.id", Type: query.Int},
			{Name: "username", Column: "{t}.username", Type: query.String},
			{Name: "email", Column: "{t}.email", Type: query.String},
			{Name: "first_name", Column: "{t}.first_name", Type: query.String},
			{Name: "last_name", Column: "{t}.last_name", Type: query.String},
			{Name: "password", Column: "{t}.password", Type: query.String, Private: true},
			{Name: "is_superuser", Column: "{t}.is_superuser", Type: query.Bool},
			{Name: "last_login", Column: "{t}.last_login", Type: query.Time},
			{Name: "created", Column: "{t}.created", Type: query.Time},
			{Name: "modified", Column: "{t}.modified", Type: query.Time},
			UserRef("created_by", "created_by_id"),
			UserRef("modified_by", "modified_by_id"),
		},
		// AWX UserList 的 search_fields。
		Search: []string{"username", "first_name", "last_name", "email"},
		Order:  []string{"username"},
	}

	*OrganizationSchema = query.Schema{
		Model: "Organization", Type: "organization", Table: "organizations {t}",
		Fields: []query.Field{
			{Name: "id", Column: "{t}.id", Type: query.Int},
			{Name: "name", Column: "{t}.name", Type: query.String},
			{Name: "description", Column: "{t}.description", Type: query.String},
			{Name: "max_hosts", Column: "{t}.max_hosts", Type: query.Int},
			{Name: "created", Column: "{t}.created", Type: query.Time},
			{Name: "modified", Column: "{t}.modified", Type: query.Time},
			UserRef("created_by", "created_by_id"),
			UserRef("modified_by", "modified_by_id"),
			{Name: "teams", Relation: &query.Relation{
				Schema: TeamSchema, From: "teams {r}", Where: "{r}.organization_id = {t}.id",
			}},
		},
		Search: []string{"name", "description"},
		Order:  []string{"name"},
	}

	*TeamSchema = query.Schema{
		Model: "Team", Type: "team", Table: "teams {t}",
		Fields: []query.Field{
			{Name: "id", Column: "{t}.id", Type: query.Int},
			{Name: "name", Column: "{t}.name", Type: query.String},
			{Name: "description", Column: "{t}.description", Type: query.String},
			{Name: "organization", Column: "{t}.organization_id", Type: query.Ref, Relation: &query.Relation{
				Schema: OrganizationSchema, From: "organizations {r}", Where: "{r}.id = {t}.organization_id",
			}},
			{Name: "created", Column: "{t}.created", Type: query.Time},
			{Name: "modified", Column: "{t}.modified", Type: query.Time},
			UserRef("created_by", "created_by_id"),
			UserRef("modified_by", "modified_by_id"),
		},
		Search: []string{"name", "description"},
		// AWX Team 的 Meta.ordering。
		Order: []string{"organization__name", "name"},
	}
}
