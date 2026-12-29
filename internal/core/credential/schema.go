package credential

import (
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/query"
)

// TypeSchema 是 credential type 可以篩選、排序與搜尋的欄位。所有已驗證的使用者都看得到類型，經過關聯
// 篩選時不另外限制（ADR 0037）。
var TypeSchema = &query.Schema{
	Model: "CredentialType", Type: "credential_type", Table: "credential_types {t}",
	Fields: []query.Field{
		{Name: "id", Column: "{t}.id", Type: query.Int},
		{Name: "namespace", Column: "{t}.namespace", Type: query.String},
		{Name: "kind", Column: "{t}.kind", Type: query.String},
		{Name: "name", Column: "{t}.name", Type: query.String},
		{Name: "description", Column: "{t}.description", Type: query.String},
		{Name: "managed", Column: "{t}.managed", Type: query.Bool},
		{Name: "created", Column: "{t}.created", Type: query.Time},
		{Name: "modified", Column: "{t}.modified", Type: query.Time},
	},
	Search: []string{"name", "description"},
	Order:  []string{"kind", "name"},
}

// Schema 是 credential 可以篩選、排序與搜尋的欄位。inputs 不可篩選。
var Schema = &query.Schema{
	Model: "Credential", Type: "credential", Table: "credentials {t}",
	Fields: []query.Field{
		{Name: "id", Column: "{t}.id", Type: query.Int},
		{Name: "name", Column: "{t}.name", Type: query.String},
		{Name: "description", Column: "{t}.description", Type: query.String},
		identity.OrganizationRef("organization", "organization_id"),
		{
			Name: "credential_type", Column: "{t}.credential_type_id", Type: query.Ref,
			Relation: &query.Relation{Schema: TypeSchema, From: "credential_types {r}", Where: "{r}.id = {t}.credential_type_id"},
		},
		{Name: "inputs", Column: "({t}.inputs::text)", Type: query.String, Private: true},
		{Name: "created", Column: "{t}.created", Type: query.Time},
		{Name: "modified", Column: "{t}.modified", Type: query.Time},
		identity.UserRef("created_by", "created_by_id"),
		identity.UserRef("modified_by", "modified_by_id"),
	},
	Search: []string{"name", "description"},
	Order:  []string{"name"},
}

// refSchema 是經過關聯篩選 credential 時可以使用的欄位：只有 summary_fields 中的欄位，不再有關聯（ADR 0037）。
var refSchema = &query.Schema{
	Model: "Credential", Type: "credential", Table: "credentials {t}",
	Fields: []query.Field{
		{Name: "id", Column: "{t}.id", Type: query.Int},
		{Name: "name", Column: "{t}.name", Type: query.String},
		{Name: "description", Column: "{t}.description", Type: query.String},
	},
}

// Ref 回傳指向 credential 的關聯欄位，column 是外鍵欄位。以 EXISTS 指向 credential 的關聯都要使用它。
func Ref(name, column string) query.Field {
	return query.Field{
		Name: name, Column: "{t}." + column, Type: query.Ref,
		Relation: &query.Relation{Schema: refSchema, From: "credentials {r}", Where: "{r}.id = {t}." + column},
	}
}
