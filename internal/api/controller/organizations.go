package controller

import (
	"context"
	"math"
	"time"

	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

// organization 是列表中的組織與它的共同欄位。
type organization struct {
	identity.Organization
	identityapi.Common
	env *environmentRef
}

type organizationSummary struct {
	DefaultEnvironment *environmentRef `json:"default_environment,omitempty"`
	CreatedBy          *userSummary    `json:"created_by,omitempty"`
	ModifiedBy         *userSummary    `json:"modified_by,omitempty"`
}

// organizationJSON 是 AWX OrganizationSerializer 的欄位與順序。
type organizationJSON struct {
	ID                 int64               `json:"id"`
	Type               string              `json:"type"`
	URL                string              `json:"url"`
	Related            links               `json:"related"`
	SummaryFields      organizationSummary `json:"summary_fields"`
	Created            time.Time           `json:"created"`
	Modified           time.Time           `json:"modified"`
	Name               string              `json:"name"`
	Description        string              `json:"description"`
	MaxHosts           int32               `json:"max_hosts"`
	CustomVirtualenv   *string             `json:"custom_virtualenv"`
	DefaultEnvironment *int64              `json:"default_environment"`
	OPAQueryPath       *string             `json:"opa_query_path"`
}

const (
	maxResourceName = 512
	msgMaxHosts     = "Cannot change max_hosts."
)

// organizationFields 是 OPTIONS 的欄位。custom_virtualenv、opa_query_path 沒有存在
// 資料庫，不能篩選（AWX 可以），filterable 為 false。
func organizationFields() []render.Field {
	return append(commonFields("organization", "Organization", true),
		field("name", render.FieldInfo{
			Type: "string", Required: true, Label: "Name", HelpText: "Name of this organization.",
			MaxLength: new(maxResourceName), Filterable: new(true),
		}),
		field("description", render.FieldInfo{
			Type: "string", Label: "Description", HelpText: "Optional description of this organization.",
			Filterable: new(true), HasDefault: true, Default: "",
		}),
		field("max_hosts", render.FieldInfo{
			Type: "integer", Label: "Max hosts", HelpText: "Maximum number of hosts allowed to be managed by this organization.",
			MinValue: new(int64(0)), MaxValue: new(int64(math.MaxInt32)), Filterable: new(true), HasDefault: true, Default: 0,
		}),
		field("custom_virtualenv", render.FieldInfo{
			Type: "string", ReadOnly: true, Label: "Custom virtualenv",
			HelpText: "Local absolute file path containing a custom Python virtualenv to use", Filterable: new(false),
		}),
		field("default_environment", render.FieldInfo{
			Type: "id", Label: "Default environment", HelpText: "The default execution environment for jobs run by this organization.",
			Filterable: new(true), HasDefault: true,
		}),
		field("opa_query_path", render.FieldInfo{
			Type: "string", ReadOnly: true, Label: "Opa query path",
			HelpText: "The query path for the OPA policy to evaluate prior to job execution. " +
				"The query path should be formatted as package/rule.",
			Filterable: new(false),
		}),
	)
}

func (s *Server) organizations() *resource.Resource[organization] {
	return &resource.Resource[organization]{
		ListName: "Organization List", DetailName: "Organization Detail", Path: "organizations",
		Schema:   identity.OrganizationSchema,
		Fields:   organizationFields(),
		NamedURL: [][]string{{"name"}},
		List:     s.listOrganizations,
		Count:    s.Users.CountOrganizations,
		Visible: func(ctx context.Context) (query.Cond, error) {
			return s.RBAC.Visible(ctx, currentUser(ctx), rbac.ViewOrganization)
		},
		ID:     func(o organization) int64 { return o.ID },
		Render: renderOrganization,
		Create: s.createOrganization,
		Update: s.updateOrganization,
		Delete: func(ctx context.Context, o organization) error {
			if err := s.require(ctx, rbac.DeleteOrganization, rbac.TypeOrganization, o.ID); err != nil {
				return err
			}
			return s.Users.DeleteOrganization(ctx, actorID(ctx), o.ID)
		},
		CanCreate: func(ctx context.Context) (bool, error) {
			return s.RBAC.HasGlobal(ctx, currentUser(ctx), rbac.AddOrganization)
		},
		CanUpdate: func(ctx context.Context, o organization) (bool, error) {
			return s.RBAC.Has(ctx, currentUser(ctx), rbac.ChangeOrganization, &rbac.Object{Type: rbac.TypeOrganization, ID: o.ID})
		},
	}
}

func (s *Server) listOrganizations(ctx context.Context, q *query.Query, limit, offset int) ([]organization, error) {
	items, err := s.Users.ListOrganizations(ctx, q, limit, offset)
	if err != nil {
		return nil, err
	}
	cs, err := s.ops.WithCommon(ctx, len(items), func(i int) (*int64, *int64) {
		return items[i].CreatedByID, items[i].ModifiedByID
	})
	if err != nil {
		return nil, err
	}
	var envIDs []int64
	for _, o := range items {
		if o.DefaultEnvironmentID != nil {
			envIDs = append(envIDs, *o.DefaultEnvironmentID)
		}
	}
	envs, err := s.Environments.ByID(ctx, envIDs)
	if err != nil {
		return nil, err
	}
	out := make([]organization, len(items))
	for i, o := range items {
		out[i] = organization{Organization: o, Common: cs[i]}
		if o.DefaultEnvironmentID != nil {
			if e, ok := envs[*o.DefaultEnvironmentID]; ok {
				out[i].env = &environmentRef{ID: e.ID, Name: e.Name, Description: e.Description, Image: e.Image}
			}
		}
	}
	return out, nil
}

func renderOrganization(c *resource.Context, o organization) any {
	rel := related(c, "organizations", resource.NamedURL([]string{o.Name}), o.CreatedByID, o.ModifiedByID)
	rel = append(rel, sub(c, "organizations", o.ID, "users", "admins", "teams", "credentials", "projects", "inventories", "job_templates", eePath, "activity_stream")...)
	if o.DefaultEnvironmentID != nil {
		rel = append(rel, link{"default_environment", c.URL(eePath, *o.DefaultEnvironmentID)})
	}
	return organizationJSON{
		ID: o.ID, Type: "organization", URL: c.URL("organizations", o.ID),
		Related:       rel,
		SummaryFields: organizationSummary{DefaultEnvironment: o.env, CreatedBy: o.CreatedBy, ModifiedBy: o.ModifiedBy},
		Created:       o.Created, Modified: o.Modified,
		Name: o.Name, Description: o.Description, MaxHosts: o.MaxHosts, DefaultEnvironment: o.DefaultEnvironmentID,
	}
}

// organizationInput 從請求內容取出要修改的組織欄位。沒有出現的欄位在 PATCH 時不修改；建立與 PUT 時，
// 有預設值的欄位（description、max_hosts）與 AWX 相同設為預設值（AWX 的 BaseSerializer 把模型的預設值
// 傳給欄位）。max_hosts 的權限另外以 checkMaxHosts 檢查。cur 是目前的 default_environment：送出目前的值不需要看得到
// 它；PUT 沒有送出時保留原本的值（ADR 0050）。
func (s *Server) organizationInput(ctx context.Context, p *resource.Payload, cur *int64) (identityapi.OrganizationChanges, error) {
	var c identityapi.OrganizationChanges
	useDefault := func(name string) bool { return !p.Partial && !p.Has(name) }
	if v, ok := p.String("name", resource.StringField{Required: true, MaxLength: maxResourceName, NullAsEmpty: true}); ok {
		c.Name = &v
	}
	if v, ok := p.String("description", resource.StringField{AllowBlank: true, NullAsEmpty: true}); ok {
		c.Description = &v
	} else if useDefault("description") {
		c.Description = new("")
	}
	if v, ok := p.Int("max_hosts", resource.IntField{Min: new(int64(0)), Max: new(int64(math.MaxInt32))}); ok {
		c.MaxHosts = new(int32(v)) //nolint:gosec // 上面的 Max 已限制在 int32 的範圍
	} else if useDefault("max_hosts") {
		c.MaxHosts = new(int32(0))
	}
	if id, ok := p.Ref("default_environment", resource.RefField{AllowNull: true}); ok {
		c.DefaultEnvironment = &id
		if id != nil && (cur == nil || *cur != *id) {
			visible, err := s.RBAC.CanViewObject(ctx, currentUser(ctx), rbac.Object{Type: rbac.TypeExecutionEnvironment, ID: *id})
			if err != nil {
				return c, err
			}
			if !visible {
				p.RefNotFound("default_environment", *id)
			}
		}
	}
	return c, p.Err()
}

// checkMaxHosts 依 AWX OrganizationSerializer.validate 檢查只有 superuser 能修改的 max_hosts（非欄位
// 錯誤），在欄位本身沒有錯之後呼叫。AWX 比較的是請求的值與物件目前的值；建立時物件不存在（cur 為
// nil），送出任何值都算修改。
func checkMaxHosts(actor identity.User, c identityapi.OrganizationChanges, cur *identity.Organization) error {
	if actor.IsSuperuser || c.MaxHosts == nil || cur != nil && *c.MaxHosts == cur.MaxHosts {
		return nil
	}
	ve := &core.ValidationError{}
	ve.AddNonField(msgMaxHosts)
	return ve
}

func (s *Server) createOrganization(ctx context.Context, p *resource.Payload) (organization, error) {
	// 權限在欄位驗證之前檢查（DRF 的 check_permissions）。
	ok, err := s.RBAC.HasGlobal(ctx, currentUser(ctx), rbac.AddOrganization)
	if err != nil {
		return organization{}, err
	}
	if !ok {
		return organization{}, resource.ErrPermissionDenied
	}
	c, err := s.organizationInput(ctx, p, nil)
	if err != nil {
		return organization{}, err
	}
	if err := checkMaxHosts(currentUser(ctx), c, nil); err != nil {
		return organization{}, err
	}
	created, err := s.Users.CreateOrganization(ctx, actorID(ctx), c.Apply(identity.Organization{}))
	if err != nil {
		return organization{}, err
	}
	return reload(ctx, s.organizations(), created.ID)
}

// updateOrganization 修改組織。先以讀取到的 cur 檢查，再由 identityapi 在交易中鎖住組織、以最新的內容
// 重新檢查後，只寫入請求中的欄位。
func (s *Server) updateOrganization(ctx context.Context, cur organization, p *resource.Payload) (organization, error) {
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return organization{}, err
	}
	actor := currentUser(ctx)
	if err := requireAs(ctx, rb, actor, rbac.ChangeOrganization, rbac.TypeOrganization, cur.ID); err != nil {
		return organization{}, err
	}
	c, err := s.organizationInput(ctx, p, cur.DefaultEnvironmentID)
	if err != nil {
		return organization{}, err
	}
	if err := checkMaxHosts(actor, c, &cur.Organization); err != nil {
		return organization{}, err
	}
	err = s.ops.UpdateOrganization(ctx, rb, cur.ID, c, func(ctx context.Context, rb *rbac.Service, actor identity.User, cur identity.Organization) error {
		if err := requireAs(ctx, rb, actor, rbac.ChangeOrganization, rbac.TypeOrganization, cur.ID); err != nil {
			return err
		}
		return checkMaxHosts(actor, c, &cur)
	})
	if err != nil {
		return organization{}, err
	}
	return reload(ctx, s.organizations(), cur.ID)
}
