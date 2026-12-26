package controller

import (
	"context"
	"errors"
	"time"

	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

// team 是列表中的團隊、它的共同欄位與所屬組織。
type team struct {
	identity.Team
	identityapi.Common
	org *orgSummary
}

// orgSummary 是 summary_fields 中的組織摘要（AWX 的 DEFAULT_SUMMARY_FIELDS）。
type orgSummary struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

type teamSummary struct {
	Organization *orgSummary  `json:"organization,omitempty"`
	CreatedBy    *userSummary `json:"created_by,omitempty"`
	ModifiedBy   *userSummary `json:"modified_by,omitempty"`
}

// teamJSON 是 AWX TeamSerializer 的欄位與順序。
type teamJSON struct {
	ID            int64       `json:"id"`
	Type          string      `json:"type"`
	URL           string      `json:"url"`
	Related       links       `json:"related"`
	SummaryFields teamSummary `json:"summary_fields"`
	Created       time.Time   `json:"created"`
	Modified      time.Time   `json:"modified"`
	Name          string      `json:"name"`
	Description   string      `json:"description"`
	Organization  int64       `json:"organization"`
}

// AWX 在權限檢查時的訊息（TeamAccess、get_object_from_data）。
const (
	msgTeamOrgChange  = "Unable to change organization on a team."
	msgBadTeamOrg     = "Bad data found in related field organization."
	msgTeamOrgMissing = "Organization matching query does not exist."
)

func teamFields() []render.Field {
	return append(commonFields("team", "Team", true),
		field("name", render.FieldInfo{
			Type: "string", Required: true, Label: "Name", HelpText: "Name of this team.",
			MaxLength: new(maxResourceName), Filterable: new(true),
		}),
		field("description", render.FieldInfo{
			Type: "string", Label: "Description", HelpText: "Optional description of this team.",
			Filterable: new(true), HasDefault: true, Default: "",
		}),
		field("organization", render.FieldInfo{
			Type: "id", Required: true, Label: "Organization", Filterable: new(true),
		}),
	)
}

func (s *Server) teams() *resource.Resource[team] {
	return &resource.Resource[team]{
		ListName: "Team List", DetailName: "Team Detail", Path: "teams",
		Schema:   identity.TeamSchema,
		Fields:   teamFields(),
		NamedURL: [][]string{{"name"}, {"organization__name"}},
		List:     s.listTeams,
		Count:    s.Users.CountTeams,
		Visible: func(ctx context.Context) (query.Cond, error) {
			return s.RBAC.VisibleTeams(ctx, currentUser(ctx))
		},
		ID:     func(t team) int64 { return t.ID },
		Render: renderTeam,
		Create: s.createTeam,
		Update: s.updateTeam,
		Delete: func(ctx context.Context, t team) error {
			if err := s.requireTeam(ctx, rbac.DeleteTeam, rbac.Object{Type: rbac.TypeTeam, ID: t.ID}); err != nil {
				return err
			}
			return s.Users.DeleteTeam(ctx, actorID(ctx), t.ID)
		},
		CanCreate: s.canAddAnyTeam,
		CanUpdate: func(ctx context.Context, t team) (bool, error) {
			return s.canManageTeam(ctx, rbac.ChangeTeam, rbac.Object{Type: rbac.TypeTeam, ID: t.ID})
		},
	}
}

func (s *Server) listTeams(ctx context.Context, q *query.Query, limit, offset int) ([]team, error) {
	items, err := s.Users.ListTeams(ctx, q, limit, offset)
	if err != nil {
		return nil, err
	}
	cs, err := s.ops.WithCommon(ctx, len(items), func(i int) (*int64, *int64) {
		return items[i].CreatedByID, items[i].ModifiedByID
	})
	if err != nil {
		return nil, err
	}
	ids := make([]int64, len(items))
	for i, t := range items {
		ids[i] = t.OrganizationID
	}
	orgs, err := s.ops.Organizations(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]team, len(items))
	for i := range items {
		out[i] = team{Team: items[i], Common: cs[i]}
		if o, ok := orgs[items[i].OrganizationID]; ok {
			out[i].org = &orgSummary{ID: o.ID, Name: o.Name, Description: o.Description}
		}
	}
	return out, nil
}

func renderTeam(c *resource.Context, t team) any {
	var orgName []string
	if t.org != nil {
		orgName = []string{t.org.Name}
	}
	rel := related(c, "teams", resource.NamedURL([]string{t.Name}, orgName), t.CreatedByID, t.ModifiedByID)
	rel = append(rel, sub(c, "teams", t.ID, "users", "credentials", "activity_stream")...)
	rel = append(rel, link{"organization", c.URL("organizations", t.OrganizationID)})
	return teamJSON{
		ID: t.ID, Type: "team", URL: c.URL("teams", t.ID),
		Related:       rel,
		SummaryFields: teamSummary{Organization: t.org, CreatedBy: t.CreatedBy, ModifiedBy: t.ModifiedBy},
		Created:       t.Created, Modified: t.Modified,
		Name: t.Name, Description: t.Description, Organization: t.OrganizationID,
	}
}

// teamInput 從請求內容取出要修改的團隊欄位。沒有出現的欄位在 PATCH 時不修改，建立與 PUT 時
// description 設為預設值（空字串）。組織不存在時是欄位錯誤（PrimaryKeyRelatedField）。
func (s *Server) teamInput(ctx context.Context, p *resource.Payload) (identityapi.TeamChanges, error) {
	var c identityapi.TeamChanges
	if v, ok := p.String("name", resource.StringField{Required: true, MaxLength: maxResourceName, NullAsEmpty: true}); ok {
		c.Name = &v
	}
	if v, ok := p.String("description", resource.StringField{AllowBlank: true, NullAsEmpty: true}); ok {
		c.Description = &v
	} else if !p.Partial && !p.Has("description") {
		c.Description = new("")
	}
	if id, ok := p.Ref("organization", resource.RefField{Required: true}); ok && id != nil {
		_, err := s.Users.GetOrganization(ctx, *id)
		switch {
		case errors.Is(err, core.ErrNotFound):
			p.RefNotFound("organization", *id)
		case err != nil:
			return c, err
		default:
			c.OrganizationID = id
		}
	}
	return c, p.Err()
}

// canAddAnyTeam 是 AWX TeamAccess.can_add 在沒有資料時（OPTIONS 與空的 POST）的判斷：看得到任一個
// 組織。這時不看 MANAGE_ORGANIZATION_AUTH，也不看 add_team。
func (s *Server) canAddAnyTeam(ctx context.Context) (bool, error) {
	return s.RBAC.HasAnywhere(ctx, currentUser(ctx), rbac.ViewOrganization)
}

// canManageTeam 回傳使用者能不能寫入團隊：MANAGE_ORGANIZATION_AUTH 為 false 時只有 superuser
// （AWX 的 TeamAccess），否則需要 obj 上的 perm。建立時 obj 是組織，perm 是 add_team。
func (s *Server) canManageTeam(ctx context.Context, perm string, obj rbac.Object) (bool, error) {
	return canManageTeamAs(ctx, s.RBAC, currentUser(ctx), perm, obj)
}

// canManageTeamAs 同 canManageTeam，以 rb 檢查 actor，給交易中的重新檢查使用。
func canManageTeamAs(ctx context.Context, rb *rbac.Service, actor identity.User, perm string, obj rbac.Object) (bool, error) {
	ok, err := rb.CanManageTeams(ctx, actor)
	if err != nil || !ok {
		return false, err
	}
	return rb.Has(ctx, actor, perm, &obj)
}

// requireTeam 在 canManageTeam 為 false 時回傳 403。
func (s *Server) requireTeam(ctx context.Context, perm string, obj rbac.Object) error {
	ok, err := s.canManageTeam(ctx, perm, obj)
	if err != nil {
		return err
	}
	if !ok {
		return resource.ErrPermissionDenied
	}
	return nil
}

// requireAddTeam 檢查使用者能在組織中建立團隊。
func (s *Server) requireAddTeam(ctx context.Context, orgID int64) error {
	return s.requireTeam(ctx, rbac.AddTeam, rbac.Object{Type: rbac.TypeOrganization, ID: orgID})
}

// checkTeamCreate 是 AWX 在欄位驗證之前的權限檢查（TeamAccess.can_add），只對非 superuser：
//
//   - 請求內容為空時只看 canAddAnyTeam，之後交給欄位驗證。
//   - MANAGE_ORGANIZATION_AUTH 為 false 時 403。
//   - 請求中的組織要能解析、存在、看得到，而且使用者在組織上有 add_team（check_related）。組織沒有
//     出現或為 null 時交給欄位驗證（必填）。看不到的組織與不存在相同回 400，不透露它是否存在
//     （AWX 回 403）。
func (s *Server) checkTeamCreate(ctx context.Context, p *resource.Payload) error {
	actor := currentUser(ctx)
	if actor.IsSuperuser {
		return nil
	}
	allowed := func(ctx context.Context) (bool, error) { return s.RBAC.CanManageTeams(ctx, actor) }
	if p.Empty() {
		allowed = s.canAddAnyTeam
	}
	if ok, err := allowed(ctx); err != nil {
		return err
	} else if !ok {
		return resource.ErrPermissionDenied
	}
	v, ok := rawValue(p, "organization")
	if !ok || v == nil {
		return nil
	}
	id, ok := pythonInt(v)
	if !ok {
		return &resource.BadRequestError{Detail: msgBadTeamOrg}
	}
	// Has 對全域指派不看物件是否存在，先確認組織存在。
	if _, err := s.Users.GetOrganization(ctx, id); errors.Is(err, core.ErrNotFound) {
		return &resource.BadRequestError{Detail: msgTeamOrgMissing}
	} else if err != nil {
		return err
	}
	visible, err := s.RBAC.Has(ctx, actor, rbac.ViewOrganization, &rbac.Object{Type: rbac.TypeOrganization, ID: id})
	if err != nil {
		return err
	}
	if !visible {
		return &resource.BadRequestError{Detail: msgTeamOrgMissing}
	}
	return s.requireAddTeam(ctx, id)
}

func (s *Server) createTeam(ctx context.Context, p *resource.Payload) (team, error) {
	if err := s.checkTeamCreate(ctx, p); err != nil {
		return team{}, err
	}
	c, err := s.teamInput(ctx, p)
	if err != nil {
		return team{}, err
	}
	t := c.Apply(identity.Team{})
	// 以欄位驗證後的組織再檢查一次（superuser 不受影響）。
	if err := s.requireAddTeam(ctx, t.OrganizationID); err != nil {
		return team{}, err
	}
	return s.insertTeam(ctx, t)
}

// createOrganizationTeam 處理 POST organizations/<id>/teams/：組織固定為父物件（AWX 的 parent_key），
// 請求中的 organization 被取代。權限在欄位驗證之前檢查。
func (s *Server) createOrganizationTeam(ctx context.Context, parent organization, p *resource.Payload) (team, error) {
	if err := s.requireAddTeam(ctx, parent.ID); err != nil {
		return team{}, err
	}
	p.Set("organization", parent.ID)
	c, err := s.teamInput(ctx, p)
	if err != nil {
		return team{}, err
	}
	return s.insertTeam(ctx, c.Apply(identity.Team{}))
}

func (s *Server) insertTeam(ctx context.Context, t identity.Team) (team, error) {
	created, err := s.Users.CreateTeam(ctx, actorID(ctx), t)
	if err != nil {
		return team{}, err
	}
	return reload(ctx, s.teams(), created.ID)
}

// updateTeam 修改團隊。與 AWX 的 TeamAccess.can_change 相同，非 superuser 不能把團隊移到其他組織
// （以請求的原始內容判斷），之後需要 change_team 與 MANAGE_ORGANIZATION_AUTH。寫入時由 identityapi 在交易中
// 鎖住團隊、以最新的內容重新檢查，只寫入請求中的欄位。
func (s *Server) updateTeam(ctx context.Context, cur team, p *resource.Payload) (team, error) {
	if !currentUser(ctx).IsSuperuser {
		if v, ok := rawValue(p, "organization"); ok {
			if id, ok := pythonInt(v); ok && id != cur.OrganizationID {
				return team{}, &resource.PermissionError{Detail: msgTeamOrgChange}
			}
		}
	}
	if err := s.requireTeam(ctx, rbac.ChangeTeam, rbac.Object{Type: rbac.TypeTeam, ID: cur.ID}); err != nil {
		return team{}, err
	}
	c, err := s.teamInput(ctx, p)
	if err != nil {
		return team{}, err
	}
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return team{}, err
	}
	err = s.ops.UpdateTeam(ctx, rb, cur.ID, c, func(ctx context.Context, rb *rbac.Service, actor identity.User, cur identity.Team) error {
		// 以解析後的值與團隊目前的組織比對：等鎖期間團隊可能被移到其他組織。
		if c.Apply(cur).OrganizationID != cur.OrganizationID && !actor.IsSuperuser {
			return &resource.PermissionError{Detail: msgTeamOrgChange}
		}
		ok, err := canManageTeamAs(ctx, rb, actor, rbac.ChangeTeam, rbac.Object{Type: rbac.TypeTeam, ID: cur.ID})
		if err == nil && !ok {
			err = resource.ErrPermissionDenied
		}
		return err
	})
	if err != nil {
		return team{}, err
	}
	return reload(ctx, s.teams(), cur.ID)
}
