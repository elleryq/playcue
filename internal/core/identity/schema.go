package identity

import "github.com/elleryq/playcue/internal/query"

// 列表的 Schema 先宣告，在 init 中填入內容。它們之間的關聯都經過 UserRef 等，目前沒有互相引用；之後有互相
// 引用的關聯時，以這個寫法避免初始化循環。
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

// organizationRefSchema 與 teamRefSchema 是經過關聯篩選組織、團隊時可以使用的欄位：只有 summary_fields
// 中的欄位，不再有關聯，避免以條件猜出看不到的物件的其他欄位或與它關聯的物件（ADR 0037）。欄位與 controller
// API 的摘要相同（團隊的 orgSummary、角色指派的 rbacapi.objectSummary），修改時要一起改。
var (
	organizationRefSchema = &query.Schema{
		Model: "Organization", Type: "organization", Table: "organizations {t}",
		Fields: []query.Field{
			{Name: "id", Column: "{t}.id", Type: query.Int},
			{Name: "name", Column: "{t}.name", Type: query.String},
			{Name: "description", Column: "{t}.description", Type: query.String},
		},
	}
	environmentRefSchema = &query.Schema{
		Model: "ExecutionEnvironment", Type: "execution_environment", Table: "execution_environments {t}",
		Fields: []query.Field{
			{Name: "id", Column: "{t}.id", Type: query.Int},
			{Name: "name", Column: "{t}.name", Type: query.String},
			{Name: "description", Column: "{t}.description", Type: query.String},
			{Name: "image", Column: "{t}.image", Type: query.String},
		},
	}
	teamRefSchema = &query.Schema{
		Model: "Team", Type: "team", Table: "teams {t}",
		Fields: []query.Field{
			{Name: "id", Column: "{t}.id", Type: query.Int},
			{Name: "name", Column: "{t}.name", Type: query.String},
			{Name: "description", Column: "{t}.description", Type: query.String},
		},
	}
)

// OrganizationRef 回傳指向組織的關聯欄位，column 是外鍵欄位。經過它只能以 id、name、description 篩選與排序
// （ADR 0037）；以 EXISTS 指向組織的關聯都要使用它。
func OrganizationRef(name, column string) query.Field {
	return query.Field{
		Name: name, Column: "{t}." + column, Type: query.Ref,
		Relation: &query.Relation{Schema: organizationRefSchema, From: "organizations {r}", Where: "{r}.id = {t}." + column},
	}
}

// TeamRef 回傳指向團隊的關聯欄位，column 是外鍵欄位。經過它只能以 id、name、description 篩選與排序
// （ADR 0037）；以 EXISTS 指向團隊的關聯都要使用它。
func TeamRef(name, column string) query.Field {
	return query.Field{
		Name: name, Column: "{t}." + column, Type: query.Ref,
		Relation: &query.Relation{Schema: teamRefSchema, From: "teams {r}", Where: "{r}.id = {t}." + column},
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
			// 看得到組織不表示看得到其他組織的 execution environment，但摘要中有這些欄位（ADR 0037）。
			{
				Name: "default_environment", Column: "{t}.default_environment_id", Type: query.Ref,
				Relation: &query.Relation{
					Schema: environmentRefSchema, From: "execution_environments {r}", Where: "{r}.id = {t}.default_environment_id",
				},
			},
			{Name: "created", Column: "{t}.created", Type: query.Time},
			{Name: "modified", Column: "{t}.modified", Type: query.Time},
			UserRef("created_by", "created_by_id"),
			UserRef("modified_by", "modified_by_id"),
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
			OrganizationRef("organization", "organization_id"),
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
