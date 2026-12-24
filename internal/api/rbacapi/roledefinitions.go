package rbacapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

// roleDefinition 是列表中的 role definition 與它的共同欄位。
type roleDefinition struct {
	rbac.RoleDefinition
	identityapi.Common
}

// roleDefinitionJSON 是 DAB 的 RoleDefinitionSerializer（fields = '__all__'）的欄位與順序。
type roleDefinitionJSON struct {
	ID            int64                 `json:"id"`
	URL           string                `json:"url"`
	Related       roleDefinitionRelated `json:"related"`
	SummaryFields roleDefinitionSummary `json:"summary_fields"`
	Permissions   []string              `json:"permissions"`
	ContentType   *string               `json:"content_type"`
	Modified      time.Time             `json:"modified"`
	Created       time.Time             `json:"created"`
	Name          string                `json:"name"`
	Description   string                `json:"description"`
	Managed       bool                  `json:"managed"`
	ModifiedBy    *int64                `json:"modified_by"`
	CreatedBy     *int64                `json:"created_by"`
}

type roleDefinitionRelated struct {
	CreatedBy       string `json:"created_by,omitempty"`
	ModifiedBy      string `json:"modified_by,omitempty"`
	TeamAssignments string `json:"team_assignments"`
	UserAssignments string `json:"user_assignments"`
}

type roleDefinitionSummary struct {
	ModifiedBy *identityapi.UserSummary `json:"modified_by,omitempty"`
	CreatedBy  *identityapi.UserSummary `json:"created_by,omitempty"`
}

// msgContentTypeFixed：DAB 的 PUT 忽略 content_type，PATCH 可以修改；Playcue 一律不能修改（ADR 0025），
// 內容不同時回報錯誤，不默默忽略（ADR 0030）。
const msgContentTypeFixed = "The content type of a role definition can not be changed."

func roleDefinitionFields() []render.Field {
	return []render.Field{
		readOnly("id", "integer", "ID", ""),
		readOnly("url", "field", "Url", ""),
		readOnly("related", "field", "Related", ""),
		readOnly("summary_fields", "field", "Summary fields", ""),
		field("permissions", render.FieldInfo{Type: "field", Required: true, Label: "Permissions"}),
		field("content_type", render.FieldInfo{
			Type: "field", Label: "Content type", HasDefault: true,
			HelpText: "The type of resource this can apply to; used for validation and user assistance.",
		}),
		readOnly("modified", "datetime", "Modified", "The date/time this resource was created."),
		readOnly("created", "datetime", "Created", "The date/time this resource was created."),
		field("name", render.FieldInfo{Type: "string", Required: true, Label: "Name", HelpText: "The name of this role."}),
		field("description", render.FieldInfo{Type: "string", Label: "Description", HelpText: "A description of this role."}),
		readOnly("managed", "boolean", "Managed", "Is this role managed by the system (not changeable by the users)."),
		readOnly("modified_by", "field", "Modified by", "The user who last modified this resource."),
		readOnly("created_by", "field", "Created by", "The user who created this resource."),
	}
}

func (s *Server) roleDefinitions() *resource.Resource[roleDefinition] {
	isSuperuser := func(ctx context.Context) (bool, error) { return identityapi.CurrentUser(ctx).IsSuperuser, nil }
	return &resource.Resource[roleDefinition]{
		ListName: "Role Definition List", DetailName: "Role Definition Detail", Path: "role_definitions",
		Schema:    rbac.RoleDefinitionSchema,
		Fields:    roleDefinitionFields(),
		List:      s.listRoleDefinitions,
		Count:     s.Ops.RBAC.CountRoleDefinitions,
		ID:        func(rd roleDefinition) int64 { return rd.ID },
		Render:    renderRoleDefinition,
		Create:    s.createRoleDefinition,
		Update:    s.updateRoleDefinition,
		Delete:    s.deleteRoleDefinition,
		CanCreate: isSuperuser,
		CanUpdate: func(ctx context.Context, _ roleDefinition) (bool, error) { return isSuperuser(ctx) },
	}
}

func (s *Server) listRoleDefinitions(ctx context.Context, q *query.Query, limit, offset int) ([]roleDefinition, error) {
	items, err := s.Ops.RBAC.ListRoleDefinitions(ctx, q, limit, offset)
	if err != nil {
		return nil, err
	}
	cs, err := s.Ops.WithCommon(ctx, len(items), func(i int) (*int64, *int64) {
		return items[i].CreatedByID, items[i].ModifiedByID
	})
	if err != nil {
		return nil, err
	}
	out := make([]roleDefinition, len(items))
	for i := range items {
		out[i] = roleDefinition{items[i], cs[i]}
	}
	return out, nil
}

func renderRoleDefinition(c *resource.Context, rd roleDefinition) any {
	return roleDefinitionJSON{
		ID: rd.ID, URL: c.URL("role_definitions", rd.ID),
		Related: roleDefinitionRelated{
			CreatedBy: optionalURL(c, "users", rd.CreatedByID), ModifiedBy: optionalURL(c, "users", rd.ModifiedByID),
			TeamAssignments: c.URL("role_definitions", rd.ID, "team_assignments"),
			UserAssignments: c.URL("role_definitions", rd.ID, "user_assignments"),
		},
		SummaryFields: roleDefinitionSummary{ModifiedBy: rd.ModifiedBy, CreatedBy: rd.CreatedBy},
		Permissions:   rbac.PermissionSlugs(rd.Permissions), ContentType: contentTypeSlug(rd.ContentType),
		Modified: rd.Modified, Created: rd.Created, Name: rd.Name, Description: rd.Description,
		Managed: rd.Managed, ModifiedBy: rd.ModifiedByID, CreatedBy: rd.CreatedByID,
	}
}

func contentTypeSlug(ct *string) *string {
	if ct == nil {
		return nil
	}
	return new(rbac.ContentTypeSlug(*ct))
}

// roleDefinitionInput 從請求內容取出欄位，沒有出現的欄位保留 rd 原本的值。
//
// 其他欄位有錯誤時不會交給 rbac，名稱是否重複由 rb 在這裡查詢，與其他欄位的錯誤一起回傳
// （DRF 的 UniqueValidator 是欄位的驗證，#86）；沒有錯誤時由 rbac 在交易中檢查。
func roleDefinitionInput(ctx context.Context, rb *rbac.Service, p *resource.Payload, rd *rbac.RoleDefinition) error {
	if perms, ok := permissionsInput(p); ok {
		rd.Permissions = perms
	}
	contentTypeInput(p, rd)
	// DAB 的 name 與 description 是 TextField，不限長度。
	name, nameOK := p.String("name", resource.StringField{Required: true})
	if nameOK {
		rd.Name = name
	}
	if v, ok := p.String("description", resource.StringField{AllowBlank: true}); ok {
		rd.Description = v
	}
	err := p.Err()
	if err == nil || !nameOK {
		return err
	}
	taken, terr := rb.RoleDefinitionNameTaken(ctx, name, rd.ID)
	if terr != nil {
		return terr
	}
	if taken {
		p.AddError("name", rbac.MsgRoleNameTaken)
	}
	return p.Err()
}

// permissionsInput 取出 permissions（DRF 的 ManyRelatedField 與 SlugRelatedField）。
func permissionsInput(p *resource.Payload) ([]string, bool) {
	raw, ok := p.Raw("permissions")
	if !ok {
		if !p.Partial {
			p.AddError("permissions", "This field is required.")
		}
		return nil, false
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil || v == nil {
		p.AddError("permissions", "This field may not be null.")
		return nil, false
	}
	items, ok := v.([]any)
	if !ok {
		p.AddError("permissions", fmt.Sprintf("Expected a list of items but got type %q.", resource.PythonType(raw)))
		return nil, false
	}
	perms := make([]string, 0, len(items))
	for _, it := range items {
		slug, ok := it.(string)
		if !ok {
			p.AddError("permissions", "Each content type must be a valid slug string")
			return nil, false
		}
		perm, ok := rbac.ParsePermissionSlug(slug)
		if !ok {
			p.AddError("permissions", fmt.Sprintf("Cannot use permission with api_slug '%s', object does not exist", slug))
			return nil, false
		}
		perms = append(perms, perm)
	}
	return perms, true
}

// contentTypeInput 取出 content_type。建立時沒有、null 或空字串都是全域角色（由 rbac 拒絕）；修改時
// 必須與原本的相同。
func contentTypeInput(p *resource.Payload, rd *rbac.RoleDefinition) {
	slug, ok := p.NullableString("content_type", resource.StringField{AllowBlank: true})
	if !ok {
		return
	}
	var ct *string
	if slug != nil && *slug != "" {
		name, known := rbac.ParseContentTypeSlug(*slug)
		if !known {
			p.AddError("content_type", fmt.Sprintf("Cannot use type with api_slug '%s', object does not exist", *slug))
			return
		}
		ct = &name
	}
	if rd.ID == 0 {
		rd.ContentType = ct
		return
	}
	if (ct == nil) != (rd.ContentType == nil) || ct != nil && *ct != *rd.ContentType {
		p.AddError("content_type", msgContentTypeFixed)
	}
}

// writeRoleDefinition 在交易中確認 actor 仍是 superuser 後執行 fn。
func (s *Server) writeRoleDefinition(ctx context.Context, fn func(rb *rbac.Service) error) error {
	rb, err := s.Ops.RBAC.PinSettings(ctx)
	if err != nil {
		return err
	}
	err = s.Ops.WithActor(ctx, rb, requireSuperuser, fn)
	if errors.Is(err, rbac.ErrManagedRole) {
		return &resource.MessagesError{Messages: []string{rbac.ErrManagedRole.Error()}}
	}
	return err
}

func (s *Server) createRoleDefinition(ctx context.Context, p *resource.Payload) (roleDefinition, error) {
	if err := requireSuperuser(ctx, nil, identityapi.CurrentUser(ctx)); err != nil {
		return roleDefinition{}, err
	}
	var rd rbac.RoleDefinition
	if err := roleDefinitionInput(ctx, s.Ops.RBAC, p, &rd); err != nil {
		return roleDefinition{}, err
	}
	err := s.writeRoleDefinition(ctx, func(rb *rbac.Service) (err error) {
		rd, err = rb.CreateRoleDefinition(ctx, identityapi.ActorID(ctx), rd)
		return err
	})
	if err != nil {
		return roleDefinition{}, err
	}
	return reload(ctx, s.roleDefinitions(), rd.ID)
}

func (s *Server) updateRoleDefinition(ctx context.Context, cur roleDefinition, p *resource.Payload) (roleDefinition, error) {
	if err := requireSuperuser(ctx, nil, identityapi.CurrentUser(ctx)); err != nil {
		return roleDefinition{}, err
	}
	// 先驗證格式，不必為了不合法的內容開始交易。
	if err := roleDefinitionInput(ctx, s.Ops.RBAC, p, &cur.RoleDefinition); err != nil {
		return roleDefinition{}, err
	}
	err := s.writeRoleDefinition(ctx, func(rb *rbac.Service) error {
		_, err := rb.ModifyRoleDefinition(ctx, identityapi.ActorID(ctx), cur.ID, func(rd *rbac.RoleDefinition) error {
			// 以鎖住後的內容套用請求中的欄位，同時進行的 PATCH 不會蓋掉彼此沒有修改的欄位。
			return roleDefinitionInput(ctx, rb, p, rd)
		})
		return err
	})
	if err != nil {
		return roleDefinition{}, err
	}
	return reload(ctx, s.roleDefinitions(), cur.ID)
}

func (s *Server) deleteRoleDefinition(ctx context.Context, rd roleDefinition) error {
	if err := requireSuperuser(ctx, nil, identityapi.CurrentUser(ctx)); err != nil {
		return err
	}
	return s.writeRoleDefinition(ctx, func(rb *rbac.Service) error {
		return rb.DeleteRoleDefinition(ctx, identityapi.ActorID(ctx), rd.ID)
	})
}
