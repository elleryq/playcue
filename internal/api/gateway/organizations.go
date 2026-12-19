package gateway

import (
	"context"
	"time"

	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

// organization 是列表中的組織與它的共同欄位。
type organization struct {
	identity.Organization
	identityapi.Common
}

type organizationSummary struct {
	ModifiedBy *userSummary `json:"modified_by,omitempty"`
	CreatedBy  *userSummary `json:"created_by,omitempty"`
}

type organizationJSON struct {
	ID            int64               `json:"id"`
	URL           string              `json:"url"`
	Related       map[string]string   `json:"related"`
	SummaryFields organizationSummary `json:"summary_fields"`
	Created       time.Time           `json:"created"`
	CreatedBy     *int64              `json:"created_by"`
	Modified      time.Time           `json:"modified"`
	ModifiedBy    *int64              `json:"modified_by"`
	Name          string              `json:"name"`
	Description   string              `json:"description"`
	Managed       bool                `json:"managed"`
}

func organizationFields() []render.Field {
	return append(commonFields(),
		render.Field{Name: "name", Info: render.FieldInfo{
			Type: "string", Required: true, Label: "Name", HelpText: "The name of this resource.", MaxLength: new(512),
		}},
		render.Field{Name: "description", Info: render.FieldInfo{
			Type: "string", Label: "Description", HelpText: "The organization description.",
		}},
		render.Field{Name: "managed", Info: render.FieldInfo{
			Type: "boolean", ReadOnly: true, Label: "Managed",
			HelpText: "Indicates if this organization is managed by the system. It cannot be modified once created.",
		}},
	)
}

func (s *Server) organizations() *resource.Resource[organization] {
	return &resource.Resource[organization]{
		ListName: "Organization List", DetailName: "Organization Detail", Path: "organizations",
		Schema:   identity.OrganizationSchema,
		Fields:   organizationFields(),
		NamedURL: [][]string{{"name"}},
		List: func(ctx context.Context, q *query.Query, limit, offset int) ([]organization, error) {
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
			out := make([]organization, len(items))
			for i := range items {
				out[i] = organization{items[i], cs[i]}
			}
			return out, nil
		},
		Count: s.Users.CountOrganizations,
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

func renderOrganization(c *resource.Context, o organization) any {
	return organizationJSON{
		ID: o.ID, URL: c.URL("organizations", o.ID),
		Related: relatedLinks(c, o.CreatedByID, o.ModifiedByID, map[string]string{
			"activity_stream": activityLink(c, audit.TypeOrganization, o.ID),
			"admins":          c.URL("organizations", o.ID, "admins"),
			"teams":           c.URL("organizations", o.ID, "teams"),
			"users":           c.URL("organizations", o.ID, "users"),
		}),
		SummaryFields: organizationSummary{ModifiedBy: o.ModifiedBy, CreatedBy: o.CreatedBy},
		Created:       o.Created, CreatedBy: o.CreatedByID, Modified: o.Modified, ModifiedBy: o.ModifiedByID,
		Name: o.Name, Description: o.Description,
	}
}

// organizationInput 從請求內容取出要修改的組織欄位，沒有出現的欄位不修改。
func organizationInput(p *resource.Payload) (identityapi.OrganizationChanges, error) {
	var c identityapi.OrganizationChanges
	if v, ok := p.String("name", resource.StringField{Required: true, MaxLength: 512}); ok {
		c.Name = &v
	}
	if v, ok := p.String("description", resource.StringField{AllowBlank: true}); ok {
		c.Description = &v
	}
	return c, p.Err()
}

func (s *Server) createOrganization(ctx context.Context, p *resource.Payload) (organization, error) {
	// 同 AnsibleBaseObjectPermissions.has_create_permission：沒有父資源，只看全域的 add。
	ok, err := s.RBAC.HasGlobal(ctx, currentUser(ctx), rbac.AddOrganization)
	if err != nil {
		return organization{}, err
	}
	if !ok {
		return organization{}, resource.ErrPermissionDenied
	}
	c, err := organizationInput(p)
	if err != nil {
		return organization{}, err
	}
	created, err := s.Users.CreateOrganization(ctx, actorID(ctx), c.Apply(identity.Organization{}))
	if err != nil {
		return organization{}, err
	}
	return s.reloadOrganization(ctx, created.ID)
}

// updateOrganization 修改組織。先以讀取到的 cur 檢查，再由 identityapi 在交易中鎖住組織、重新檢查後，
// 只寫入請求中的欄位。
func (s *Server) updateOrganization(ctx context.Context, cur organization, p *resource.Payload) (organization, error) {
	if err := s.require(ctx, rbac.ChangeOrganization, rbac.TypeOrganization, cur.ID); err != nil {
		return organization{}, err
	}
	c, err := organizationInput(p)
	if err != nil {
		return organization{}, err
	}
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return organization{}, err
	}
	err = s.ops.UpdateOrganization(ctx, rb, cur.ID, c, func(ctx context.Context, rb *rbac.Service, actor identity.User, cur identity.Organization) error {
		return requireAs(ctx, rb, actor, rbac.ChangeOrganization, rbac.TypeOrganization, cur.ID)
	})
	if err != nil {
		return organization{}, err
	}
	return s.reloadOrganization(ctx, cur.ID)
}

// reloadOrganization 重新讀取組織與它的共同欄位（不套用可見範圍：寫入之後的回應）。
func (s *Server) reloadOrganization(ctx context.Context, id int64) (organization, error) {
	return reload(ctx, s.organizations(), id)
}

// require 回傳使用者對物件沒有 perm 時的錯誤。物件已經通過可見範圍（看得到），
// 所以沒有權限是 403（AnsibleBaseObjectPermissions.has_object_permission）。
func (s *Server) require(ctx context.Context, perm, typ string, id int64) error {
	return requireAs(ctx, s.RBAC, currentUser(ctx), perm, typ, id)
}

// requireAs 同 require，以 rb 檢查 actor，給交易中的重新檢查使用。
func requireAs(ctx context.Context, rb *rbac.Service, actor identity.User, perm, typ string, id int64) error {
	ok, err := rb.Has(ctx, actor, perm, &rbac.Object{Type: typ, ID: id})
	if err != nil {
		return err
	}
	if !ok {
		return resource.ErrPermissionDenied
	}
	return nil
}

// reload 以資源的 List 讀取一個物件，不套用可見範圍。
func reload[T any](ctx context.Context, res *resource.Resource[T], id int64) (T, error) {
	q := query.New(res.Schema)
	q.And(res.Schema.Eq("id", id))
	items, err := res.List(ctx, q, 1, 0)
	if err != nil || len(items) == 0 {
		var zero T
		if err == nil {
			err = resource.ErrNotFound
		}
		return zero, err
	}
	return items[0], nil
}
