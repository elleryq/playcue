package executionenv

import (
	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/query"
)

// Schema 是 execution environment 可以篩選、排序與搜尋的欄位。
var Schema = &query.Schema{
	Model: "ExecutionEnvironment", Type: "execution_environment", Table: "execution_environments {t}",
	Fields: []query.Field{
		{Name: "id", Column: "{t}.id", Type: query.Int},
		{Name: "name", Column: "{t}.name", Type: query.String},
		{Name: "description", Column: "{t}.description", Type: query.String},
		identity.OrganizationRef("organization", "organization_id"),
		{Name: "image", Column: "{t}.image", Type: query.String},
		// 沒有由系統管理的 execution environment。
		{Name: "managed", Column: "false", Type: query.Bool},
		credential.Ref("credential", "credential_id"),
		{Name: "pull", Column: "{t}.pull", Type: query.String},
		{Name: "created", Column: "{t}.created", Type: query.Time},
		{Name: "modified", Column: "{t}.modified", Type: query.Time},
		identity.UserRef("created_by", "created_by_id"),
		identity.UserRef("modified_by", "modified_by_id"),
	},
	Search: []string{"name", "description"},
	// AWX ExecutionEnvironment 的 Meta.ordering。
	Order: []string{"-created"},
}
