package gateway

import (
	"context"
	"errors"
	"time"

	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

// team 是列表中的團隊、它的共同欄位與所屬組織的摘要。
type team struct {
	identity.Team
	identityapi.Common
	org *orgSummary
}

type orgSummary struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type teamSummary struct {
	ModifiedBy   *userSummary `json:"modified_by,omitempty"`
	CreatedBy    *userSummary `json:"created_by,omitempty"`
	Organization *orgSummary  `json:"organization,omitempty"`
}

type teamJSON struct {
	ID            int64             `json:"id"`
	URL           string            `json:"url"`
	Related       map[string]string `json:"related"`
	SummaryFields teamSummary       `json:"summary_fields"`
	Created       time.Time         `json:"created"`
	CreatedBy     *int64            `json:"created_by"`
	Modified      time.Time         `json:"modified"`
	ModifiedBy    *int64            `json:"modified_by"`
	Name          string            `json:"name"`
	Organization  int64             `json:"organization"`
	Description   string            `json:"description"`
}

// msgNoObjectPermission 是 django-ansible-base 的 check_related_permissions 的訊息。
const msgNoObjectPermission = "You do not have permission to use this object."

func teamFields() []render.Field {
	return append(commonFields(),
		render.Field{Name: "name", Info: render.FieldInfo{
			Type: "string", Required: true, Label: "Name", HelpText: "The name of this resource.", MaxLength: new(512),
		}},
		render.Field{Name: "organization", Info: render.FieldInfo{
			Type: "field", Required: true, Label: "Organization", HelpText: "The organization of this team.",
		}},
		render.Field{Name: "description", Info: render.FieldInfo{
			Type: "string", Label: "Description", HelpText: "The team description.",
		}},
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
			if err := s.requireManageTeams(ctx); err != nil {
				return err
			}
			if err := s.require(ctx, rbac.DeleteTeam, rbac.TypeTeam, t.ID); err != nil {
				return err
			}
			return s.Users.DeleteTeam(ctx, actorID(ctx), t.ID)
		},
		// 同 AnsibleBaseObjectPermissions.abstract_create_permission：在任一個組織上有 add_team，
		// 另外加上 MANAGE_ORGANIZATION_AUTH（見 requireManageTeams）。
		CanCreate: func(ctx context.Context) (bool, error) {
			if ok, err := s.RBAC.CanManageTeams(ctx, currentUser(ctx)); err != nil || !ok {
				return false, err
			}
			return s.RBAC.HasAnywhere(ctx, currentUser(ctx), rbac.AddTeam)
		},
		CanUpdate: func(ctx context.Context, t team) (bool, error) {
			if ok, err := s.RBAC.CanManageTeams(ctx, currentUser(ctx)); err != nil || !ok {
				return false, err
			}
			return s.RBAC.Has(ctx, currentUser(ctx), rbac.ChangeTeam, &rbac.Object{Type: rbac.TypeTeam, ID: t.ID})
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
	names := make(map[int64]*orgSummary, len(orgs))
	for id, o := range orgs {
		names[id] = &orgSummary{ID: o.ID, Name: o.Name}
	}
	out := make([]team, len(items))
	for i := range items {
		out[i] = team{items[i], cs[i], names[items[i].OrganizationID]}
	}
	return out, nil
}

func renderTeam(c *resource.Context, t team) any {
	return teamJSON{
		ID: t.ID, URL: c.URL("teams", t.ID),
		Related: relatedLinks(c, t.CreatedByID, t.ModifiedByID, map[string]string{
			"activity_stream": activityLink(c, audit.TypeTeam, t.ID),
			"admins":          c.URL("teams", t.ID, "admins"),
			"organization":    c.URL("organizations", t.OrganizationID),
			"users":           c.URL("teams", t.ID, "users"),
		}),
		SummaryFields: teamSummary{ModifiedBy: t.ModifiedBy, CreatedBy: t.CreatedBy, Organization: t.org},
		Created:       t.Created, CreatedBy: t.CreatedByID, Modified: t.Modified, ModifiedBy: t.ModifiedByID,
		Name: t.Name, Organization: t.OrganizationID, Description: t.Description,
	}
}

// teamInput 從請求內容取出要修改的團隊欄位，沒有出現的欄位不修改。組織不存在時是驗證錯誤。
func (s *Server) teamInput(ctx context.Context, p *resource.Payload) (identityapi.TeamChanges, error) {
	var c identityapi.TeamChanges
	if v, ok := p.String("name", resource.StringField{Required: true, MaxLength: 512}); ok {
		c.Name = &v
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
	if v, ok := p.String("description", resource.StringField{AllowBlank: true}); ok {
		c.Description = &v
	}
	return c, p.Err()
}

// requireManageTeams 在 MANAGE_ORGANIZATION_AUTH 為 false 且不是 superuser 時回傳 403。
// django-ansible-base 只在使用者的寫入檢查這個設定，AWX 也用於團隊；兩套 API 的權限要一致，所以
// 這裡也檢查（ADR 0028）。在欄位驗證之前檢查，與使用者的建立相同。
func (s *Server) requireManageTeams(ctx context.Context) error {
	return requireManageTeamsAs(ctx, s.RBAC, currentUser(ctx))
}

// requireManageTeamsAs 同 requireManageTeams，以 rb 檢查 actor，給交易中的重新檢查使用。
func requireManageTeamsAs(ctx context.Context, rb *rbac.Service, actor identity.User) error {
	ok, err := rb.CanManageTeams(ctx, actor)
	if err != nil {
		return err
	}
	if !ok {
		return resource.ErrPermissionDenied
	}
	return nil
}

// requireAddTeam 檢查使用者能在組織中建立團隊（django-ansible-base 的 check_related_permissions：
// 父物件的欄位需要 add_team），沒有時回 403 與欄位的訊息。
func (s *Server) requireAddTeam(ctx context.Context, orgID int64) error {
	return requireAddTeamAs(ctx, s.RBAC, currentUser(ctx), orgID)
}

// requireAddTeamAs 同 requireAddTeam，以 rb 檢查 actor，給交易中的重新檢查使用。
func requireAddTeamAs(ctx context.Context, rb *rbac.Service, actor identity.User, orgID int64) error {
	ok, err := rb.Has(ctx, actor, rbac.AddTeam, &rbac.Object{Type: rbac.TypeOrganization, ID: orgID})
	if err != nil {
		return err
	}
	if !ok {
		return &resource.PermissionError{Fields: map[string][]string{"organization": {msgNoObjectPermission}}}
	}
	return nil
}

func (s *Server) createTeam(ctx context.Context, p *resource.Payload) (team, error) {
	if err := s.requireManageTeams(ctx); err != nil {
		return team{}, err
	}
	c, err := s.teamInput(ctx, p)
	if err != nil {
		return team{}, err
	}
	t := c.Apply(identity.Team{})
	if err := s.requireAddTeam(ctx, t.OrganizationID); err != nil {
		return team{}, err
	}
	created, err := s.Users.CreateTeam(ctx, actorID(ctx), t)
	if err != nil {
		return team{}, err
	}
	return reload(ctx, s.teams(), created.ID)
}

// updateTeam 修改團隊。先以讀取到的 cur 檢查，再由 identityapi 在交易中鎖住團隊、以最新的內容重新檢查
// 後，只寫入請求中的欄位。
func (s *Server) updateTeam(ctx context.Context, cur team, p *resource.Payload) (team, error) {
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return team{}, err
	}
	actor := currentUser(ctx)
	if err := canChangeTeam(ctx, rb, actor, cur.ID); err != nil {
		return team{}, err
	}
	c, err := s.teamInput(ctx, p)
	if err != nil {
		return team{}, err
	}
	if err := canMoveTeam(ctx, rb, actor, cur.Team, c); err != nil {
		return team{}, err
	}
	err = s.ops.UpdateTeam(ctx, rb, cur.ID, c, func(ctx context.Context, rb *rbac.Service, actor identity.User, cur identity.Team) error {
		if err := canChangeTeam(ctx, rb, actor, cur.ID); err != nil {
			return err
		}
		return canMoveTeam(ctx, rb, actor, cur, c)
	})
	if err != nil {
		return team{}, err
	}
	return reload(ctx, s.teams(), cur.ID)
}

// canChangeTeam 檢查 actor 能不能修改團隊：MANAGE_ORGANIZATION_AUTH 與 change_team。
func canChangeTeam(ctx context.Context, rb *rbac.Service, actor identity.User, id int64) error {
	if err := requireManageTeamsAs(ctx, rb, actor); err != nil {
		return err
	}
	return requireAs(ctx, rb, actor, rbac.ChangeTeam, rbac.TypeTeam, id)
}

// canMoveTeam 在 c 把團隊 cur 移到其他組織時，檢查 actor 在新的組織上有 add_team。
func canMoveTeam(ctx context.Context, rb *rbac.Service, actor identity.User, cur identity.Team, c identityapi.TeamChanges) error {
	org := c.Apply(cur).OrganizationID
	if org == cur.OrganizationID {
		return nil
	}
	return requireAddTeamAs(ctx, rb, actor, org)
}
