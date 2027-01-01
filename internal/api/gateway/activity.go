package gateway

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/elleryq/playcue/internal/api/activityapi"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/query"
)

// activitySlugs 是紀錄的物件類型在 gateway API 的 content_type（slug，ADR 0030、0033）。後半是
// django-ansible-base 的 model 名稱；session 與設定沒有對應的 model。
var activitySlugs = [][2]string{
	{audit.TypeUser, "shared.user"},
	{audit.TypeOrganization, "shared.organization"},
	{audit.TypeTeam, "shared.team"},
	{audit.TypeToken, "shared.oauth2accesstoken"},
	{audit.TypeRoleDefinition, "shared.roledefinition"},
	{audit.TypeSession, "shared.session"},
	{audit.TypeCredential, "awx.credential"},
	{audit.TypeInventory, "awx.inventory"},
	{audit.TypeHost, "awx.host"},
	{audit.TypeGroup, "awx.group"},
	{audit.TypeSetting, "shared.setting"},
	{audit.TypeExecutionEnvironment, "awx.executionenvironment"},
	{audit.TypeProject, "awx.project"},
	{audit.TypeProjectUpdate, "awx.projectupdate"},
	{audit.TypeJobTemplate, "awx.jobtemplate"},
	{audit.TypeJob, "awx.job"},
	{audit.TypeAdHocCommand, "awx.adhoccommand"},
}

// activitySlug 回傳物件類型的 slug；不認得的類型（較新的版本寫入）原樣回傳。
func activitySlug(typ string) string {
	for _, s := range activitySlugs {
		if s[0] == typ {
			return s[1]
		}
	}
	return typ
}

// activitySlugSQL 是 activitySlug 的 SQL，給篩選使用。
func activitySlugSQL(column string) string {
	var b strings.Builder
	b.WriteString("(CASE " + column)
	for _, s := range activitySlugs {
		b.WriteString(" WHEN '" + s[0] + "' THEN '" + s[1] + "'")
	}
	return b.String() + " ELSE " + column + " END)"
}

// activitySchema 的欄位同 django-ansible-base 的 Entry。changes 只能以文字比對，不支援以
// changes__added_fields__<欄位> 篩選（回 400，ADR 0033）。
var activitySchema = &query.Schema{
	Model: "Entry", Type: "entry", Table: audit.Table,
	Fields: []query.Field{
		{Name: "id", Column: "{t}.id", Type: query.Int},
		{Name: "created", Column: "{t}.timestamp", Type: query.Time},
		audit.ActorField("created_by"),
		{Name: "operation", Column: "{t}.operation", Type: query.String},
		{Name: "changes", Column: "({t}.changes::text)", Type: query.String},
		{Name: "content_type", Column: activitySlugSQL("{t}.object_type"), Type: query.String},
		{Name: "object_id", Column: "{t}.object_id", Type: query.Int},
		{Name: "related_content_type", Column: activitySlugSQL("{t}.related_type"), Type: query.String},
		{Name: "related_object_id", Column: "{t}.related_id", Type: query.Int},
	},
	Search: []string{"changes"},
	Order:  []string{"-id"},
	// 看得到的紀錄很少時先篩選再排序（#77）。
	FilterFirst: activityapi.FilterFirst,
}

// activityJSON 是 django-ansible-base 的 EntrySerializer 的欄位。
type activityJSON struct {
	ID                      int64             `json:"id"`
	URL                     string            `json:"url"`
	Related                 map[string]string `json:"related"`
	SummaryFields           activitySummary   `json:"summary_fields"`
	Created                 time.Time         `json:"created"`
	CreatedBy               *int64            `json:"created_by"`
	Operation               audit.Operation   `json:"operation"`
	Changes                 *activityChanges  `json:"changes"`
	ContentType             string            `json:"content_type"`
	ObjectID                *string           `json:"object_id"`
	RelatedContentType      *string           `json:"related_content_type"`
	RelatedObjectID         *string           `json:"related_object_id"`
	ContentTypeModel        string            `json:"content_type_model"`
	RelatedContentTypeModel *string           `json:"related_content_type_model"`
}

// activitySummary 的 content_object 與 related_content_object 只在詳細頁輸出，同 DAB。role_definition 是
// Playcue 加上的：DAB 不在 activity stream 記錄角色指派，沒有對應的欄位。
type activitySummary struct {
	CreatedBy            *activityapi.Actor `json:"created_by,omitempty"`
	ContentObject        any                `json:"content_object,omitempty"`
	RelatedContentObject any                `json:"related_content_object,omitempty"`
	RoleDefinition       *orgSummary        `json:"role_definition,omitempty"`
}

type activityUser struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
}

type activityChanges struct {
	Added   map[string]any `json:"added_fields"`
	Changed map[string]any `json:"changed_fields"`
	Removed map[string]any `json:"removed_fields"`
}

// registerActivity 掛上 activitystream/（ADR 0033）。
func (s *Server) registerActivity(mux *http.ServeMux) {
	resource.Register(mux, s.api, Prefix, (&activityapi.Server{
		DB: s.DB, RBAC: s.RBAC, Path: "activitystream",
		ListName: "Activity Stream Entries", DetailName: "Activity Stream Entries",
		Schema: activitySchema, Render: renderActivity,
	}).Resource())
}

// activityLink 是物件的 related.activity_stream：只列出這個物件的紀錄，同 DAB。
func activityLink(c *resource.Context, typ string, id int64) string {
	v := url.Values{"content_type": {activitySlug(typ)}, "object_id": {strconv.FormatInt(id, 10)}}
	return c.Prefix + "activitystream/?" + v.Encode()
}

func renderActivity(c *resource.Context, e activityapi.Entry) any {
	out := activityJSON{
		ID: e.ID, URL: c.URL("activitystream", e.ID), Related: map[string]string{},
		SummaryFields: activitySummary{CreatedBy: e.ActorSummary()},
		Created:       e.Timestamp, CreatedBy: e.ExistingActor(), Operation: e.Operation, Changes: changesJSON(e),
		ContentType: activitySlug(e.ObjectType), ObjectID: idString(e.ObjectID),
		RelatedObjectID: idString(e.RelatedID),
	}
	out.ContentTypeModel = slugModel(out.ContentType)
	link := func(key, typ string, id *int64) {
		if u := e.URL(c, typ, id); u != "" {
			out.Related[key] = u
		}
	}
	link("created_by", audit.TypeUser, e.ActorID)
	if e.RoleID != nil && e.RoleName != nil {
		link("role_definition", audit.TypeRoleDefinition, e.RoleID)
		out.SummaryFields.RoleDefinition = &orgSummary{ID: *e.RoleID, Name: *e.RoleName}
	}
	if c.Detail {
		link("content_object", e.ObjectType, e.ObjectID)
		out.SummaryFields.ContentObject = objectSummary(e.ObjectType, e.ObjectID, e.ObjectName)
	}
	if e.RelatedType != nil && e.RelatedName != nil {
		slug := activitySlug(*e.RelatedType)
		out.RelatedContentType, out.RelatedContentTypeModel = &slug, new(slugModel(slug))
		if c.Detail {
			link("related_content_object", *e.RelatedType, e.RelatedID)
			out.SummaryFields.RelatedContentObject = objectSummary(*e.RelatedType, e.RelatedID, *e.RelatedName)
		}
	}
	return out
}

// changesJSON 把 changes 轉成 DAB 的格式；沒有內容時（例如指派角色）是 null。
func changesJSON(e activityapi.Entry) *activityChanges {
	changes := e.MaskedChanges(encrypted)
	if len(changes) == 0 {
		return nil
	}
	out := &activityChanges{Added: map[string]any{}, Changed: map[string]any{}, Removed: map[string]any{}}
	switch e.Operation {
	case audit.Create:
		out.Added = changes
	case audit.Delete:
		out.Removed = changes
	default:
		out.Changed = changes
	}
	return out
}

// objectSummary 是紀錄當時的物件摘要；沒有 id 的物件（session、設定）為 nil。
func objectSummary(typ string, id *int64, name string) any {
	switch {
	case id == nil:
		return nil
	case typ == audit.TypeUser:
		return activityUser{*id, name}
	}
	return orgSummary{ID: *id, Name: name}
}

// slugModel 回傳 slug 的 model 名稱（後半）。
func slugModel(slug string) string { return slug[strings.LastIndexByte(slug, '.')+1:] }

func idString(id *int64) *string {
	if id == nil {
		return nil
	}
	return new(strconv.FormatInt(*id, 10))
}
