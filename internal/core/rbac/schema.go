package rbac

import (
	"strconv"
	"strings"

	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/query"
)

// 互相關聯的 Schema 先宣告，在 init 中填入內容，避免初始化循環。
var (
	// RoleDefinitionSchema 是 role definition 可以篩選、排序與搜尋的欄位。
	RoleDefinitionSchema = new(query.Schema)
	// UserAssignmentSchema 是使用者角色指派可以篩選與排序的欄位。
	UserAssignmentSchema = new(query.Schema)
	// TeamAssignmentSchema 是團隊角色指派可以篩選與排序的欄位。
	TeamAssignmentSchema = new(query.Schema)
)

func byUser(name, column string) query.Field {
	return query.Field{
		Name: name, Column: "{t}." + column, Type: query.Ref,
		Relation: &query.Relation{Schema: identity.UserSchema, From: "users {r}", Where: "{r}.id = {t}." + column},
	}
}

func roleDefinitionField() query.Field {
	return query.Field{
		Name: "role_definition", Column: "{t}.role_definition_id", Type: query.Ref,
		Relation: &query.Relation{Schema: RoleDefinitionSchema, From: "role_definitions {r}", Where: "{r}.id = {t}.role_definition_id"},
	}
}

// contentTypeSchema 是資源類型可以篩選的欄位，對應 DAB 的 DABContentType。資源類型不是資料表，
// 以 registry 的內容組成 VALUES。
var contentTypeSchema = &query.Schema{
	Model: "DABContentType", Type: "dabcontenttype",
	Fields: []query.Field{
		{Name: "id", Column: "{t}.id", Type: query.Int},
		{Name: "service", Column: "{t}.service", Type: query.String},
		{Name: "model", Column: "{t}.model", Type: query.String},
		{Name: "api_slug", Column: "{t}.api_slug", Type: query.String},
	},
	Order: []string{"id"},
}

// contentTypeField 是 content_type：值與 API 的表示相同（shared.team），也可以用
// content_type__model、content_type__api_slug 篩選（ADR 0030）。
func contentTypeField() query.Field {
	slugs := make([]string, len(typeOrder))
	rows := make([]string, len(typeOrder))
	for i, name := range typeOrder {
		s := quote(ContentTypeSlug(name))
		slugs[i] = "WHEN " + quote(name) + " THEN " + s
		rows[i] = "(" + strconv.Itoa(i+1) + ", " + quote(types[name].service) + ", " + quote(name) + ", " + s + ")"
	}
	return query.Field{
		Name: "content_type", Column: "(CASE {t}.content_type " + strings.Join(slugs, " ") + " ELSE {t}.content_type END)", Type: query.String,
		Relation: &query.Relation{
			Schema: contentTypeSchema,
			From:   "(VALUES " + strings.Join(rows, ", ") + ") AS {r} (id, service, model, api_slug)",
			Where:  "{r}.model = {t}.content_type",
		},
	}
}

func init() {
	*RoleDefinitionSchema = query.Schema{
		Model: "RoleDefinition", Type: "roledefinition", Table: "role_definitions {t}",
		Fields: []query.Field{
			{Name: "id", Column: "{t}.id", Type: query.Int},
			{Name: "name", Column: "{t}.name", Type: query.String},
			{Name: "description", Column: "{t}.description", Type: query.String},
			{Name: "managed", Column: "{t}.managed", Type: query.Bool},
			contentTypeField(),
			{Name: "created", Column: "{t}.created", Type: query.Time},
			{Name: "modified", Column: "{t}.modified", Type: query.Time},
			byUser("created_by", "created_by_id"),
			byUser("modified_by", "modified_by_id"),
		},
		Search: []string{"name", "description"},
		// DAB RoleDefinition 的 Meta.ordering。
		Order: []string{"id"},
	}

	*UserAssignmentSchema = query.Schema{
		Model: "RoleUserAssignment", Type: "roleuserassignment", Table: "role_user_assignments {t}",
		Fields: []query.Field{
			{Name: "id", Column: "{t}.id", Type: query.Int},
			roleDefinitionField(),
			{Name: "user", Column: "{t}.user_id", Type: query.Ref, Relation: &query.Relation{
				Schema: identity.UserSchema, From: "users {r}", Where: "{r}.id = {t}.user_id",
			}},
			contentTypeField(),
			{Name: "object_id", Column: "{t}.object_id", Type: query.Int},
			{Name: "created", Column: "{t}.created", Type: query.Time},
			byUser("created_by", "created_by_id"),
		},
		Order: []string{"id"},
	}

	*TeamAssignmentSchema = query.Schema{
		Model: "RoleTeamAssignment", Type: "roleteamassignment", Table: "role_team_assignments {t}",
		Fields: []query.Field{
			{Name: "id", Column: "{t}.id", Type: query.Int},
			roleDefinitionField(),
			{Name: "team", Column: "{t}.team_id", Type: query.Ref, Relation: &query.Relation{
				Schema: identity.TeamSchema, From: "teams {r}", Where: "{r}.id = {t}.team_id",
			}},
			contentTypeField(),
			{Name: "object_id", Column: "{t}.object_id", Type: query.Int},
			{Name: "created", Column: "{t}.created", Type: query.Time},
			byUser("created_by", "created_by_id"),
		},
		Order: []string{"id"},
	}
}
