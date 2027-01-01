package controller

import (
	"net/http"
	"time"

	"github.com/elleryq/playcue/internal/api/activityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/query"
)

// hidden 是 AWX 的 activity stream 輸出敏感欄位的值。
const hidden = "hidden"

// typeToken 是 AWX 的 token 的 type。
const typeToken = "o_auth2_access_token" //nolint:gosec // 類型名稱，不是憑證

// activityJSON 是 AWX ActivityStreamSerializer 的欄位與順序。
type activityJSON struct {
	ID                int64           `json:"id"`
	Type              string          `json:"type"`
	URL               string          `json:"url"`
	Related           activityRelated `json:"related"`
	SummaryFields     activitySummary `json:"summary_fields"`
	Timestamp         time.Time       `json:"timestamp"`
	Operation         audit.Operation `json:"operation"`
	Changes           any             `json:"changes"`
	Object1           string          `json:"object1"`
	Object2           string          `json:"object2"`
	ObjectAssociation string          `json:"object_association"`
	ActionNode        string          `json:"action_node"`
	ObjectType        string          `json:"object_type"`
}

// activityRelated 與 activitySummary 中的物件同 AWX 是陣列（AWX 的多對多關聯）。related 只有還存在的物件，
// summary_fields 一律使用紀錄當時的名稱。
type activityRelated struct {
	Actor          string   `json:"actor,omitempty"`
	Organization   []string `json:"organization,omitempty"`
	User           []string `json:"user,omitempty"`
	Team           []string `json:"team,omitempty"`
	RoleDefinition []string `json:"role_definition,omitempty"`
	Role           []string `json:"role,omitempty"`
	Token          []string `json:"o_auth2_access_token,omitempty"`
	Credential     []string `json:"credential,omitempty"`
	Inventory      []string `json:"inventory,omitempty"`
	Host           []string `json:"host,omitempty"`
	Group          []string `json:"group,omitempty"`

	ExecutionEnvironment []string `json:"execution_environment,omitempty"`
	Project              []string `json:"project,omitempty"`
	ProjectUpdate        []string `json:"project_update,omitempty"`
	JobTemplate          []string `json:"job_template,omitempty"`
	Job                  []string `json:"job,omitempty"`
	AdHocCommand         []string `json:"ad_hoc_command,omitempty"`

	// Setting 是設定所屬的分類的網址，同 AWX 不是陣列。
	Setting string `json:"setting,omitempty"`
}

type activitySummary struct {
	Organization   []activityObject `json:"organization,omitempty"`
	User           []activityUser   `json:"user,omitempty"`
	Team           []activityObject `json:"team,omitempty"`
	RoleDefinition []activityObject `json:"role_definition,omitempty"`
	Role           []activityObject `json:"role,omitempty"`
	Token          []activityToken  `json:"o_auth2_access_token,omitempty"`
	Credential     []activityObject `json:"credential,omitempty"`
	Inventory      []activityObject `json:"inventory,omitempty"`
	Host           []activityObject `json:"host,omitempty"`
	Group          []activityObject `json:"group,omitempty"`

	ExecutionEnvironment []activityObject  `json:"execution_environment,omitempty"`
	Project              []activityObject  `json:"project,omitempty"`
	ProjectUpdate        []activityObject  `json:"project_update,omitempty"`
	JobTemplate          []activityObject  `json:"job_template,omitempty"`
	Job                  []activityObject  `json:"job,omitempty"`
	AdHocCommand         []activityObject  `json:"ad_hoc_command,omitempty"`
	Setting              []activitySetting `json:"setting,omitempty"`

	Actor *activityapi.Actor `json:"actor,omitempty"`
}

type activityObject struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// activityUser 沒有 AWX 的 first_name、last_name：紀錄只保留物件當時的名稱（使用者是帳號）。
type activityUser struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
}

// activitySetting 的 category 是設定目前所屬的分類；設定已經不存在時是空字串。
type activitySetting struct {
	Name     string `json:"name"`
	Category string `json:"category"`
}

type activityToken struct {
	ID          int64  `json:"id"`
	Description string `json:"description"`
}

// activityAssociation 是指派、撤銷角色，以及 group 加入、移出成員的 changes（AWX 的 activity_stream_associate）。
// 角色的 relationship 是角色的名稱，AWX 則是 Django 的關聯名稱。
type activityAssociation struct {
	Object1      string          `json:"object1"`
	Object1PK    *int64          `json:"object1_pk"`
	Object2      string          `json:"object2"`
	Object2PK    *int64          `json:"object2_pk"`
	Action       audit.Operation `json:"action"`
	Relationship string          `json:"relationship"`
}

// activityType 把紀錄的物件類型轉成 AWX 的名稱。
func activityType(typ *string) string {
	switch {
	case typ == nil:
		return ""
	case *typ == audit.TypeToken:
		return typeToken
	}
	return *typ
}

// activityTypeSQL 是 activityType 的 SQL，給篩選使用。
func activityTypeSQL(column string) string {
	return "(CASE WHEN " + column + " = '" + audit.TypeToken + "' THEN '" + typeToken + "' ELSE COALESCE(" + column + ", '') END)"
}

// activityObjectField 是以物件篩選的欄位，例如 team=5、team__name=x：物件或關聯物件是這個類型。名稱是
// 紀錄當時的名稱。條件直接比較紀錄的欄位，以 id 篩選時可以使用索引（#77）。
func activityObjectField(name, typ, nameField string) query.Field {
	embedded := func(prefix string) query.Embedded {
		return query.Embedded{
			Where:   "{t}." + prefix + "_type = '" + typ + "'",
			Columns: map[string]string{"{t}.id": "{t}." + prefix + "_id", "{t}.name": "{t}." + prefix + "_name"},
		}
	}
	return query.Field{Name: name, Relation: &query.Relation{
		Schema: &query.Schema{Model: name, Type: name, Fields: []query.Field{
			{Name: "id", Column: "{t}.id", Type: query.Int},
			{Name: nameField, Column: "{t}.name", Type: query.String},
		}},
		Embedded: []query.Embedded{embedded("object"), embedded("related")},
	}}
}

var activitySchema = &query.Schema{
	Model: "ActivityStream", Type: "activity_stream", Table: audit.Table,
	Fields: []query.Field{
		{Name: "id", Column: "{t}.id", Type: query.Int},
		{Name: "timestamp", Column: "{t}.timestamp", Type: query.Time},
		{Name: "operation", Column: "{t}.operation", Type: query.String},
		{Name: "changes", Column: "({t}.changes::text)", Type: query.String},
		{Name: "object1", Column: activityTypeSQL("{t}.object_type"), Type: query.String},
		{Name: "object2", Column: activityTypeSQL("{t}.related_type"), Type: query.String},
		{Name: "action_node", Column: "{t}.node", Type: query.String},
		audit.ActorField("actor"),
		activityObjectField("organization", audit.TypeOrganization, "name"),
		activityObjectField("user", audit.TypeUser, "username"),
		activityObjectField("team", audit.TypeTeam, "name"),
		activityObjectField("role_definition", audit.TypeRoleDefinition, "name"),
		activityObjectField("credential", audit.TypeCredential, "name"),
		activityObjectField("inventory", audit.TypeInventory, "name"),
		activityObjectField("host", audit.TypeHost, "name"),
		activityObjectField("group", audit.TypeGroup, "name"),
		activityObjectField("execution_environment", audit.TypeExecutionEnvironment, "name"),
		activityObjectField("project", audit.TypeProject, "name"),
		activityObjectField("project_update", audit.TypeProjectUpdate, "name"),
		activityObjectField("job_template", audit.TypeJobTemplate, "name"),
		activityObjectField("job", audit.TypeJob, "name"),
		activityObjectField("ad_hoc_command", audit.TypeAdHocCommand, "name"),
		activityObjectField(typeToken, audit.TypeToken, "description"),
		{Name: "role", Column: "{t}.role_id", Type: query.Ref},
		{Name: "setting", Column: "(CASE WHEN {t}.object_type = '" + audit.TypeSetting + "' THEN {t}.object_name ELSE '' END)", Type: query.String},
	},
	Search: []string{"changes"},
	Order:  []string{"id"},
	// 看得到的紀錄很少時先篩選再排序（#77）。
	FilterFirst: activityapi.FilterFirst,
}

func activityFields() []render.Field {
	ro := func(name, typ, label, help string, filterable bool) render.Field {
		return field(name, render.FieldInfo{Type: typ, ReadOnly: true, Label: label, HelpText: help, Filterable: new(filterable)})
	}
	operation := ro("operation", "choice", "Operation", "The action taken with respect to the given object(s).", true)
	operation.Info.Choices = [][2]any{
		{audit.Create, "Entity Created"}, {audit.Update, "Entity Updated"}, {audit.Delete, "Entity Deleted"},
		{audit.Associate, "Entity Associated with another Entity"}, {audit.Disassociate, "Entity was Disassociated with another Entity"},
	}
	// created 與 modified 不在 ActivityStreamSerializer 中。
	return append(commonFields("activity_stream", "Activity Stream", false)[:5:5],
		ro("timestamp", "datetime", "Timestamp", "", true),
		operation,
		ro("changes", "json", "Changes", "A summary of the new and changed values when an object is created, updated, or deleted", true),
		ro("object1", "string", "Object1", "For create, update, and delete events this is the object type that was affected. "+
			"For associate and disassociate events this is the object type associated or disassociated with object2.", true),
		ro("object2", "string", "Object2", "Unpopulated for create, update, and delete events. For associate and disassociate "+
			"events this is the object type that object1 is being associated with.", true),
		ro("object_association", "field", "Object association",
			"When present, shows the field name of the role or relationship that changed.", false),
		ro("action_node", "string", "Action node", "The cluster node the activity took place on.", true),
		ro("object_type", "field", "Object type", "When present, shows the model on which the role or relationship was defined.", false),
	)
}

// registerActivity 掛上 activity_stream/ 與使用者、組織、團隊、credential 之下的 activity_stream/（ADR 0033），回傳
// activity_stream/ 的資源，給其他資源的子端點使用。
func (s *Server) registerActivity(mux *http.ServeMux, prefix string, orgs *resource.Resource[organization], teams *resource.Resource[team], users *resource.Resource[user], creds *resource.Resource[cred]) *resource.Resource[activityapi.Entry] {
	activity := (&activityapi.Server{
		DB: s.DB, RBAC: s.RBAC, Path: "activity_stream",
		ListName: "Activity Stream List", DetailName: "Activity Stream Detail",
		Schema: activitySchema, Fields: activityFields(), Render: s.renderActivity,
	}).Resource()
	resource.Register(mux, s.api, prefix, activity)
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[organization, activityapi.Entry]{
		Name: "Organization Activity Stream List", Parent: orgs, Child: activity, Path: "activity_stream",
		Filter: func(o organization) query.Cond { return audit.ObjectIs(audit.TypeOrganization, o.ID) },
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[team, activityapi.Entry]{
		Name: "Team Activity Stream List", Parent: teams, Child: activity, Path: "activity_stream",
		Filter: func(t team) query.Cond { return audit.ObjectIs(audit.TypeTeam, t.ID) },
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[user, activityapi.Entry]{
		Name: "User Activity Stream List", Parent: users, Child: activity, Path: "activity_stream",
		Filter: func(u user) query.Cond { return audit.AboutUser(u.ID) },
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[cred, activityapi.Entry]{
		Name: "Credential Activity Stream List", Parent: creds, Child: activity, Path: "activity_stream",
		Filter: func(c cred) query.Cond { return audit.ObjectIs(audit.TypeCredential, c.ID) },
	})
	return activity
}

func (s *Server) renderActivity(c *resource.Context, e activityapi.Entry) any {
	out := activityJSON{
		ID: e.ID, Type: "activity_stream", URL: c.URL("activity_stream", e.ID),
		Related:       activityRelated{Actor: e.URL(c, audit.TypeUser, e.ActorID)},
		SummaryFields: activitySummary{Actor: e.ActorSummary()},
		Timestamp:     e.Timestamp, Operation: e.Operation, Changes: e.MaskedChanges(hidden),
		Object1: activityType(&e.ObjectType), Object2: activityType(e.RelatedType), ActionNode: e.Node,
	}
	if e.ObjectType == audit.TypeSetting {
		d, _ := s.Settings.Registry().Lookup(e.ObjectName)
		out.SummaryFields.Setting = []activitySetting{{Name: e.ObjectName, Category: d.Category}}
		if d.Category != "" {
			out.Related.Setting = c.Prefix + "settings/" + d.Category + "/"
		}
	}
	out.add(e.ObjectType, e.ObjectID, e.ObjectName, e.URL(c, e.ObjectType, e.ObjectID))
	if e.RelatedType != nil && e.RelatedName != nil {
		out.add(*e.RelatedType, e.RelatedID, *e.RelatedName, e.URL(c, *e.RelatedType, e.RelatedID))
	}
	// 其他操作的關聯物件是所屬的物件，例如 project update 的 project。
	if e.RoleID == nil && e.RelatedType != nil && (e.Operation == audit.Associate || e.Operation == audit.Disassociate) {
		// AWX 的關聯名稱。group 的成員是 hosts 與 children（子 group），job template 是 credentials。
		switch *e.RelatedType {
		case audit.TypeHost:
			out.ObjectAssociation = "hosts"
		case audit.TypeCredential:
			out.ObjectAssociation = "credentials"
		default:
			out.ObjectAssociation = "children"
		}
		out.ObjectType = out.Object1
		out.Changes = activityAssociation{
			Object1: out.Object1, Object1PK: e.ObjectID, Object2: out.Object2, Object2PK: e.RelatedID,
			Action: e.Operation, Relationship: out.ObjectAssociation,
		}
	}
	if e.RoleID != nil && e.RoleName != nil {
		out.ObjectAssociation = "role"
		if out.Object2 != audit.TypeRoleDefinition {
			out.ObjectType = out.Object2
		}
		out.Changes = activityAssociation{
			Object1: out.Object1, Object1PK: e.ObjectID, Object2: out.Object2, Object2PK: e.RelatedID,
			Action: e.Operation, Relationship: *e.RoleName,
		}
		out.SummaryFields.Role = []activityObject{{*e.RoleID, *e.RoleName}}
		appendURL(&out.Related.Role, e.URL(c, audit.TypeRoleDefinition, e.RoleID))
	}
	return out
}

// add 把一個物件加進 related（url 不是空字串時）與 summary_fields。
func (a *activityJSON) add(typ string, id *int64, name, url string) {
	if id == nil {
		return // session、設定
	}
	rel, sum := &a.Related, &a.SummaryFields
	object := activityObject{*id, name}
	switch typ {
	case audit.TypeOrganization:
		sum.Organization = append(sum.Organization, object)
		appendURL(&rel.Organization, url)
	case audit.TypeUser:
		sum.User = append(sum.User, activityUser{*id, name})
		appendURL(&rel.User, url)
	case audit.TypeTeam:
		sum.Team = append(sum.Team, object)
		appendURL(&rel.Team, url)
	case audit.TypeRoleDefinition:
		sum.RoleDefinition = append(sum.RoleDefinition, object)
		appendURL(&rel.RoleDefinition, url)
	case audit.TypeCredential:
		sum.Credential = append(sum.Credential, object)
		appendURL(&rel.Credential, url)
	case audit.TypeInventory:
		sum.Inventory = append(sum.Inventory, object)
		appendURL(&rel.Inventory, url)
	case audit.TypeHost:
		sum.Host = append(sum.Host, object)
		appendURL(&rel.Host, url)
	case audit.TypeGroup:
		sum.Group = append(sum.Group, object)
		appendURL(&rel.Group, url)
	case audit.TypeExecutionEnvironment:
		sum.ExecutionEnvironment = append(sum.ExecutionEnvironment, object)
		appendURL(&rel.ExecutionEnvironment, url)
	case audit.TypeProject:
		sum.Project = append(sum.Project, object)
		appendURL(&rel.Project, url)
	case audit.TypeProjectUpdate:
		sum.ProjectUpdate = append(sum.ProjectUpdate, object)
		appendURL(&rel.ProjectUpdate, url)
	case audit.TypeJobTemplate:
		sum.JobTemplate = append(sum.JobTemplate, object)
		appendURL(&rel.JobTemplate, url)
	case audit.TypeJob:
		sum.Job = append(sum.Job, object)
		appendURL(&rel.Job, url)
	case audit.TypeAdHocCommand:
		sum.AdHocCommand = append(sum.AdHocCommand, object)
		appendURL(&rel.AdHocCommand, url)
	case audit.TypeToken:
		sum.Token = append(sum.Token, activityToken{*id, name})
		appendURL(&rel.Token, url)
	}
}

func appendURL(l *[]string, url string) {
	if url != "" {
		*l = append(*l, url)
	}
}
