package rbac

import (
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

func init() {
	*RoleDefinitionSchema = query.Schema{
		Model: "RoleDefinition", Type: "roledefinition", Table: "role_definitions {t}",
		Fields: []query.Field{
			{Name: "id", Column: "{t}.id", Type: query.Int},
			{Name: "name", Column: "{t}.name", Type: query.String},
			{Name: "description", Column: "{t}.description", Type: query.String},
			{Name: "managed", Column: "{t}.managed", Type: query.Bool},
			{Name: "content_type", Column: "{t}.content_type", Type: query.String},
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
			{Name: "content_type", Column: "{t}.content_type", Type: query.String},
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
			{Name: "content_type", Column: "{t}.content_type", Type: query.String},
			{Name: "object_id", Column: "{t}.object_id", Type: query.Int},
			{Name: "created", Column: "{t}.created", Type: query.Time},
			byUser("created_by", "created_by_id"),
		},
		Order: []string{"id"},
	}
}
