package controller

import (
	"context"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/api/activityapi"
	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/executionenv"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

// ee 是列表中的 execution environment 與它的關聯物件。
type ee struct {
	executionenv.ExecutionEnvironment
	identityapi.Common
	org  *orgSummary
	cred *credentialRef
}

// eeJSON 是 AWX ExecutionEnvironmentSerializer 的欄位與順序。
type eeJSON struct {
	ID            int64     `json:"id"`
	Type          string    `json:"type"`
	URL           string    `json:"url"`
	Related       links     `json:"related"`
	SummaryFields eeSummary `json:"summary_fields"`
	Created       time.Time `json:"created"`
	Modified      time.Time `json:"modified"`
	Name          string    `json:"name"`
	Description   string    `json:"description"`
	Organization  *int64    `json:"organization"`
	Image         string    `json:"image"`
	Managed       bool      `json:"managed"`
	Credential    *int64    `json:"credential"`
	Pull          string    `json:"pull"`
}

type eeSummary struct {
	Organization *orgSummary    `json:"organization,omitempty"`
	Credential   *credentialRef `json:"credential,omitempty"`
	CreatedBy    *userSummary   `json:"created_by,omitempty"`
	ModifiedBy   *userSummary   `json:"modified_by,omitempty"`
}

// credentialRef 是其他資源的 summary_fields 中的 credential（AWX 的 SUMMARIZABLE_FK_FIELDS['credential']）。
type credentialRef struct {
	ID               int64  `json:"id"`
	Name             string `json:"name"`
	Description      string `json:"description"`
	Kind             string `json:"kind"`
	Cloud            bool   `json:"cloud"`
	Kubernetes       bool   `json:"kubernetes"`
	CredentialTypeID int64  `json:"credential_type_id"`
}

// environmentRef 是其他資源的 summary_fields 中的 execution environment。
type environmentRef struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Image       string `json:"image"`
}

const eePath = "execution_environments"

func eeFields() []render.Field {
	return append(commonFields("execution environment", "Execution Environment", true),
		nameField("execution environment"),
		descriptionField("execution environment"),
		field("organization", render.FieldInfo{
			Type: "id", Label: "Organization", Filterable: new(true), HasDefault: true,
			HelpText: "The organization used to determine access to this execution environment.",
		}),
		field("image", render.FieldInfo{
			Type: "string", Required: true, Label: "Image location", MaxLength: new(1024), Filterable: new(true),
			HelpText: "The full image location, including the container registry, image name, and version tag.",
		}),
		readOnlyField("managed", "boolean", "Managed", "", true),
		field("credential", render.FieldInfo{Type: "id", Label: "Credential", Filterable: new(true), HasDefault: true}),
		field("pull", render.FieldInfo{
			Type: "choice", Label: "Pull", HelpText: "Pull image before running?", Filterable: new(true), HasDefault: true, Default: "",
			Choices: [][2]any{
				{executionenv.PullAlways, "Always pull container before running."},
				{executionenv.PullMissing, "Only pull the image if not present before running."},
				{executionenv.PullNever, "Never pull container before running."},
			},
		}),
	)
}

func (s *Server) executionEnvironments() *resource.Resource[ee] {
	return &resource.Resource[ee]{
		ListName: "Execution Environment List", DetailName: "Execution Environment Detail", Path: eePath,
		Schema:   executionenv.Schema,
		Fields:   eeFields(),
		NamedURL: [][]string{{"name"}},
		List:     s.listEEs,
		Count:    s.Environments.Count,
		Visible: func(ctx context.Context) (query.Cond, error) {
			return s.RBAC.Viewable(ctx, currentUser(ctx), rbac.TypeExecutionEnvironment)
		},
		ID:     func(e ee) int64 { return e.ID },
		Render: renderEE,
		Create: s.createEE,
		Update: s.updateEE,
		Delete: s.deleteEE,
		CanCreate: func(ctx context.Context) (bool, error) {
			return s.RBAC.HasAnywhere(ctx, currentUser(ctx), rbac.AddExecutionEnvironment)
		},
		CanUpdate: func(ctx context.Context, e ee) (bool, error) {
			return canManageEE(ctx, s.RBAC, currentUser(ctx), rbac.ChangeExecutionEnvironment, e.ExecutionEnvironment)
		},
	}
}

// canManageEE 回傳 actor 對 e 有沒有 perm。全域的只有 superuser 能修改，即使還有屬於組織時留下的角色指派。
func canManageEE(ctx context.Context, rb *rbac.Service, actor identity.User, perm string, e executionenv.ExecutionEnvironment) (bool, error) {
	if actor.IsSuperuser || e.OrganizationID == nil {
		return actor.IsSuperuser, nil
	}
	return rb.Has(ctx, actor, perm, &rbac.Object{Type: rbac.TypeExecutionEnvironment, ID: e.ID})
}

func (s *Server) listEEs(ctx context.Context, q *query.Query, limit, offset int) ([]ee, error) {
	items, err := s.Environments.List(ctx, q, limit, offset)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	cs, err := s.ops.WithCommon(ctx, len(items), func(i int) (*int64, *int64) {
		return items[i].CreatedByID, items[i].ModifiedByID
	})
	if err != nil {
		return nil, err
	}
	var orgIDs, credIDs []int64
	for _, e := range items {
		if e.OrganizationID != nil {
			orgIDs = append(orgIDs, *e.OrganizationID)
		}
		if e.CredentialID != nil {
			credIDs = append(credIDs, *e.CredentialID)
		}
	}
	orgs, err := s.ops.Organizations(ctx, orgIDs)
	if err != nil {
		return nil, err
	}
	creds, err := s.credentialRefs(ctx, credIDs)
	if err != nil {
		return nil, err
	}
	out := make([]ee, len(items))
	for i, e := range items {
		out[i] = ee{ExecutionEnvironment: e, Common: cs[i]}
		if e.OrganizationID != nil {
			if o, ok := orgs[*e.OrganizationID]; ok {
				out[i].org = &orgSummary{ID: o.ID, Name: o.Name, Description: o.Description}
			}
		}
		if e.CredentialID != nil {
			out[i].cred = creds[*e.CredentialID]
		}
	}
	return out, nil
}

// credentialRefs 以 id 查詢 credential 的摘要。
func (s *Server) credentialRefs(ctx context.Context, ids []int64) (map[int64]*credentialRef, error) {
	out := map[int64]*credentialRef{}
	if len(ids) == 0 {
		return out, nil
	}
	q := query.New(credential.Schema)
	q.And(identityapi.IDIn(ids))
	items, err := s.Credentials.List(ctx, q, -1, 0)
	if err != nil {
		return nil, err
	}
	types, err := s.Credentials.ListTypes(ctx, query.New(credential.TypeSchema), -1, 0)
	if err != nil {
		return nil, err
	}
	for _, c := range items {
		ref := &credentialRef{ID: c.ID, Name: c.Name, Description: c.Description, CredentialTypeID: c.CredentialTypeID}
		for _, t := range types {
			if t.ID == c.CredentialTypeID {
				ref.Kind, ref.Cloud, ref.Kubernetes = t.NamespaceName(), t.Kind == "cloud", t.Kind == "kubernetes"
			}
		}
		out[c.ID] = ref
	}
	return out, nil
}

func renderEE(c *resource.Context, e ee) any {
	rel := related(c, eePath, resource.NamedURL([]string{e.Name}), e.CreatedByID, e.ModifiedByID)
	rel = append(rel, sub(c, eePath, e.ID, "activity_stream")...)
	if e.OrganizationID != nil {
		rel = append(rel, link{"organization", c.URL("organizations", *e.OrganizationID)})
	}
	if e.CredentialID != nil {
		rel = append(rel, link{"credential", c.URL("credentials", *e.CredentialID)})
	}
	return eeJSON{
		ID: e.ID, Type: "execution_environment", URL: c.URL(eePath, e.ID), Related: rel,
		SummaryFields: eeSummary{Organization: e.org, Credential: e.cred, CreatedBy: e.CreatedBy, ModifiedBy: e.ModifiedBy},
		Created:       e.Created, Modified: e.Modified, Name: e.Name, Description: e.Description,
		Organization: e.OrganizationID, Image: e.Image, Credential: e.CredentialID, Pull: e.Pull,
	}
}

// eeInput 取出請求中的欄位。cur 是目前的內容（建立時是零值）：送出目前的組織與 credential 不需要看得到它們。PUT 沒有
// 送出的 organization 與 credential 保留原本的值，不像 AWX 設為 null 而變成全域的（ADR 0050）。
func (s *Server) eeInput(ctx context.Context, p *resource.Payload, cur executionenv.ExecutionEnvironment) (executionenv.Changes, error) {
	var ch executionenv.Changes
	required := func(name string, limit int) *string {
		if v, ok := p.String(name, resource.StringField{Required: true, MaxLength: limit, NullAsEmpty: true}); ok {
			return &v
		}
		return nil
	}
	ch.Name, ch.Description = required("name", maxResourceName), textInput(p, "description", 0)
	ch.Image, ch.Pull = required("image", 1024), textInput(p, "pull", 0)
	for _, f := range []struct {
		name, typ string
		cur       *int64
		dest      ***int64
	}{
		{"organization", rbac.TypeOrganization, cur.OrganizationID, &ch.Organization},
		{"credential", rbac.TypeCredential, cur.CredentialID, &ch.Credential},
	} {
		id, ok := p.Ref(f.name, resource.RefField{AllowNull: true})
		if !ok {
			continue
		}
		*f.dest = &id
		if id == nil || f.cur != nil && *f.cur == *id {
			continue
		}
		visible, err := s.RBAC.CanViewObject(ctx, currentUser(ctx), rbac.Object{Type: f.typ, ID: *id})
		if err != nil {
			return ch, err
		}
		if !visible {
			p.RefNotFound(f.name, *id)
		}
	}
	return ch, p.Err()
}

// requireCredentialUse 檢查 actor 能使用新指定的 credential。AWX 沒有這項檢查，知道 id 就能借用別人的 credential。
func requireCredentialUse(ctx context.Context, rb *rbac.Service, actor identity.User, cur, next *int64) error {
	if next == nil || cur != nil && *cur == *next {
		return nil
	}
	return requireAs(ctx, rb, actor, rbac.UseCredential, rbac.TypeCredential, *next)
}

func (s *Server) createEE(ctx context.Context, p *resource.Payload) (ee, error) {
	if err := s.checkRelated(ctx, p, "organization", "Organization", rbac.TypeOrganization, rbac.AddExecutionEnvironment); err != nil {
		return ee{}, err
	}
	// 只有 superuser 能建立全域的。
	if v, _ := rawValue(p, "organization"); v == nil && !p.Empty() && !currentUser(ctx).IsSuperuser {
		return ee{}, resource.ErrPermissionDenied
	}
	ch, err := s.eeInput(ctx, p, executionenv.ExecutionEnvironment{})
	if err != nil {
		return ee{}, err
	}
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return ee{}, err
	}
	next := ch.Apply(executionenv.ExecutionEnvironment{})
	check := func(ctx context.Context, rb *rbac.Service, actor identity.User) error {
		if next.OrganizationID != nil {
			if err := requireAs(ctx, rb, actor, rbac.AddExecutionEnvironment, rbac.TypeOrganization, *next.OrganizationID); err != nil {
				return err
			}
		} else if !actor.IsSuperuser {
			return resource.ErrPermissionDenied
		}
		return requireCredentialUse(ctx, rb, actor, nil, next.CredentialID)
	}
	if err := check(ctx, rb, currentUser(ctx)); err != nil {
		return ee{}, err
	}
	var created executionenv.ExecutionEnvironment
	err = s.ops.Write(ctx, rb,
		func(ctx context.Context, tx pgx.Tx) error { return s.Environments.Hold(ctx, tx, ch) },
		func(ctx context.Context, tx pgx.Tx, rb *rbac.Service, actor identity.User) error {
			err := check(ctx, rb, actor)
			if err == nil {
				created, err = s.Environments.Create(ctx, tx, &actor.ID, next)
			}
			return err
		})
	if err != nil {
		return ee{}, err
	}
	return reload(ctx, s.executionEnvironments(), created.ID)
}

// updateEE 修改 execution environment。需要 change_execution_environment；改為全域的只有 superuser 可以。
func (s *Server) updateEE(ctx context.Context, cur ee, p *resource.Payload) (ee, error) {
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return ee{}, err
	}
	actor := currentUser(ctx)
	if err := allowed(canManageEE(ctx, rb, actor, rbac.ChangeExecutionEnvironment, cur.ExecutionEnvironment)); err != nil {
		return ee{}, err
	}
	ch, err := s.eeInput(ctx, p, cur.ExecutionEnvironment)
	if err != nil {
		return ee{}, err
	}
	check := func(ctx context.Context, rb *rbac.Service, actor identity.User, cur executionenv.ExecutionEnvironment) error {
		if err := allowed(canManageEE(ctx, rb, actor, rbac.ChangeExecutionEnvironment, cur)); err != nil {
			return err
		}
		if err := executionenv.CheckOrganization(cur, ch); err != nil {
			return err
		}
		next := ch.Apply(cur)
		if next.OrganizationID == nil && !actor.IsSuperuser {
			return resource.ErrPermissionDenied
		}
		return requireCredentialUse(ctx, rb, actor, cur.CredentialID, next.CredentialID)
	}
	if err := check(ctx, rb, actor, cur.ExecutionEnvironment); err != nil {
		return ee{}, err
	}
	var locked executionenv.ExecutionEnvironment
	err = s.ops.Write(ctx, rb,
		func(ctx context.Context, tx pgx.Tx) error {
			var err error
			locked, err = s.Environments.Lock(ctx, tx, cur.ID, ch)
			return err
		},
		func(ctx context.Context, tx pgx.Tx, rb *rbac.Service, actor identity.User) error {
			err := check(ctx, rb, actor, locked)
			if err == nil {
				_, err = s.Environments.Update(ctx, tx, &actor.ID, locked, ch)
			}
			return err
		})
	if err != nil {
		return ee{}, err
	}
	return reload(ctx, s.executionEnvironments(), cur.ID)
}

func (s *Server) deleteEE(ctx context.Context, e ee) error {
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return err
	}
	if err := allowed(canManageEE(ctx, rb, currentUser(ctx), rbac.DeleteExecutionEnvironment, e.ExecutionEnvironment)); err != nil {
		return err
	}
	var locked executionenv.ExecutionEnvironment
	return s.ops.Write(ctx, rb,
		func(ctx context.Context, tx pgx.Tx) error {
			var err error
			locked, err = s.Environments.LockForDelete(ctx, tx, e.ID)
			return err
		},
		func(ctx context.Context, tx pgx.Tx, rb *rbac.Service, actor identity.User) error {
			if err := allowed(canManageEE(ctx, rb, actor, rbac.DeleteExecutionEnvironment, locked)); err != nil {
				return err
			}
			return s.Environments.Delete(ctx, tx, &actor.ID, locked)
		})
}

// registerEEs 掛上 execution_environments/ 與它的子端點（ADR 0050）。
func (s *Server) registerEEs(mux *http.ServeMux, prefix string, orgs *resource.Resource[organization], activity *resource.Resource[activityapi.Entry]) {
	ees := s.executionEnvironments()
	resource.Register(mux, s.api, prefix, ees)
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[organization, ee]{
		Name: "Organization Execution Environments List", Parent: orgs, Child: ees, Path: eePath,
		Filter: func(o organization) query.Cond { return executionenv.Schema.Eq("organization", o.ID) },
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[ee, activityapi.Entry]{
		Name: "Execution Environment Activity Stream List", Parent: ees, Child: activity, Path: "activity_stream",
		Filter: func(e ee) query.Cond { return audit.ObjectIs(audit.TypeExecutionEnvironment, e.ID) },
	})
}
