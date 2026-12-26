package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

// credentialType 是列表中的 credential type。
type credentialType struct{ credential.Type }

// credentialTypeJSON 是 AWX CredentialTypeSerializer 的欄位與順序。
type credentialTypeJSON struct {
	ID            int64                 `json:"id"`
	Type          string                `json:"type"`
	URL           string                `json:"url"`
	Related       links                 `json:"related"`
	SummaryFields struct{}              `json:"summary_fields"`
	Created       time.Time             `json:"created"`
	Modified      time.Time             `json:"modified"`
	Name          string                `json:"name"`
	Description   string                `json:"description"`
	Kind          string                `json:"kind"`
	Namespace     *string               `json:"namespace"`
	Managed       bool                  `json:"managed"`
	Inputs        credential.Definition `json:"inputs"`
	Injectors     struct{}              `json:"injectors"`
}

// credentialKinds 是 AWX CredentialType.KIND_CHOICES 中目前提供的類型。
var credentialKinds = [][2]any{
	{"ssh", "Machine"}, {"vault", "Vault"}, {"scm", "Source Control"}, {"registry", "Container Registry"},
}

func credentialTypeFields() []render.Field {
	ro := func(name, typ, label, help string, filterable bool) render.Field {
		return field(name, render.FieldInfo{Type: typ, ReadOnly: true, Label: label, HelpText: help, Filterable: new(filterable)})
	}
	kind := ro("kind", "choice", "Kind", "", true)
	kind.Info.Choices = credentialKinds
	return append(commonFields("credential type", "Credential Type", true),
		ro("name", "string", "Name", "Name of this credential type.", true),
		ro("description", "string", "Description", "Optional description of this credential type.", true),
		kind,
		ro("namespace", "string", "Namespace", "", true),
		ro("managed", "boolean", "Managed", "", true),
		ro("inputs", "json", "Inputs", "Enter inputs using either JSON or YAML syntax. Refer to the documentation for example syntax.", false),
		ro("injectors", "json", "Injectors", "Enter injectors using either JSON or YAML syntax. Refer to the documentation for example syntax.", false),
	)
}

// credentialTypes 是 credential_types/：目前只有內建的類型，唯讀（ADR 0044）。所有已驗證的使用者都看得到。
func (s *Server) credentialTypes() *resource.Resource[credentialType] {
	return &resource.Resource[credentialType]{
		ListName: "Credential Type List", DetailName: "Credential Type Detail", Path: "credential_types",
		Schema:   credential.TypeSchema,
		Fields:   credentialTypeFields(),
		NamedURL: [][]string{{"name", "kind"}},
		List: func(ctx context.Context, q *query.Query, limit, offset int) ([]credentialType, error) {
			items, err := s.Credentials.ListTypes(ctx, q, limit, offset)
			out := make([]credentialType, len(items))
			for i, t := range items {
				out[i] = credentialType{t}
			}
			return out, err
		},
		Count: s.Credentials.CountTypes,
		ID:    func(t credentialType) int64 { return t.ID },
		Render: func(c *resource.Context, t credentialType) any {
			return credentialTypeJSON{
				ID: t.ID, Type: "credential_type", URL: c.URL("credential_types", t.ID),
				Related: append(related(c, "credential_types", resource.NamedURL([]string{t.Name, t.Kind}), nil, nil),
					sub(c, "credential_types", t.ID, "credentials")...),
				Created: t.Created, Modified: t.Modified, Name: t.Name, Description: t.Description,
				Kind: t.Kind, Namespace: t.Namespace, Managed: t.Managed, Inputs: t.Inputs(),
			}
		},
	}
}

// cred 是列表中的 credential 與它的關聯物件。
type cred struct {
	credential.Credential
	identityapi.Common
	typ     credential.Type
	org     *orgSummary
	users   []*userSummary       // 有 Credential Admin 直接指派的使用者
	teams   []rbac.ObjectSummary // 同上，團隊
	display map[string]any       // 遮蔽後的 inputs
}

// credentialJSON 是 AWX CredentialSerializer 的欄位與順序。
type credentialJSON struct {
	ID             int64             `json:"id"`
	Type           string            `json:"type"`
	URL            string            `json:"url"`
	Related        links             `json:"related"`
	SummaryFields  credentialSummary `json:"summary_fields"`
	Created        time.Time         `json:"created"`
	Modified       time.Time         `json:"modified"`
	Name           string            `json:"name"`
	Description    string            `json:"description"`
	Organization   *int64            `json:"organization"`
	CredentialType int64             `json:"credential_type"`
	Managed        bool              `json:"managed"`
	Inputs         map[string]any    `json:"inputs"`
	Kind           string            `json:"kind"`
	Cloud          bool              `json:"cloud"`
	Kubernetes     bool              `json:"kubernetes"`
}

type credentialSummary struct {
	Organization   *orgSummary       `json:"organization,omitempty"`
	CredentialType orgSummary        `json:"credential_type"`
	CreatedBy      *userSummary      `json:"created_by,omitempty"`
	ModifiedBy     *userSummary      `json:"modified_by,omitempty"`
	Owners         []credentialOwner `json:"owners"`
}

type credentialOwner struct {
	ID          int64  `json:"id"`
	Type        string `json:"type"`
	Name        string `json:"name"`
	Description string `json:"description"`
	URL         string `json:"url"`
}

func credentialFields() []render.Field {
	return append(commonFields("credential", "Credential", true),
		field("name", render.FieldInfo{
			Type: "string", Required: true, Label: "Name", HelpText: "Name of this credential.",
			MaxLength: new(maxResourceName), Filterable: new(true),
		}),
		field("description", render.FieldInfo{
			Type: "string", Label: "Description", HelpText: "Optional description of this credential.",
			Filterable: new(true), HasDefault: true, Default: "",
		}),
		field("organization", render.FieldInfo{
			Type: "id", Label: "Organization", Filterable: new(true), HasDefault: true,
			HelpText: "Inherit permissions from organization roles. If provided on creation, do not give either user or team.",
		}),
		field("credential_type", render.FieldInfo{
			Type: "id", Required: true, Label: "Credential Type", Filterable: new(true),
			HelpText: "Specify the type of credential you want to create. Refer to the documentation for details on each type.",
		}),
		field("managed", render.FieldInfo{Type: "boolean", ReadOnly: true, Label: "Managed", Filterable: new(false)}),
		field("inputs", render.FieldInfo{
			Type: "json", Label: "Inputs", Filterable: new(false), HasDefault: true, Default: map[string]any{},
			HelpText: "Enter inputs using either JSON or YAML syntax. Refer to the documentation for example syntax.",
		}),
		field("kind", render.FieldInfo{Type: "field", ReadOnly: true, Label: "Kind", Filterable: new(false)}),
		field("cloud", render.FieldInfo{Type: "field", ReadOnly: true, Label: "Cloud", Filterable: new(false)}),
		field("kubernetes", render.FieldInfo{Type: "field", ReadOnly: true, Label: "Kubernetes", Filterable: new(false)}),
	)
}

// credentialCreateFields 另外有只用於建立的 user 與 team（AWX 的 CredentialSerializerCreate）。
func credentialCreateFields() []render.Field {
	owner := func(name, label, others string) render.Field {
		return field(name, render.FieldInfo{
			Type: "id", WriteOnly: true, Label: label, Filterable: new(false), HasDefault: true,
			HelpText: "Write-only field used to add " + name + " to owner role. If provided, do not give either " + others + ". Only valid for creation.",
		})
	}
	return append(credentialFields(), owner("user", "User", "team or organization"), owner("team", "Team", "user or organization"))
}

func (s *Server) credentials() *resource.Resource[cred] {
	return &resource.Resource[cred]{
		ListName: "Credential List", DetailName: "Credential Detail", Path: "credentials",
		Schema:       credential.Schema,
		Fields:       credentialCreateFields(),
		DetailFields: credentialFields(),
		NamedURL:     [][]string{{"name"}, {"credential_type__name", "credential_type__kind"}, {"organization__name"}},
		List:         s.listCredentials,
		Count:        s.Credentials.Count,
		Visible: func(ctx context.Context) (query.Cond, error) {
			return s.RBAC.Visible(ctx, currentUser(ctx), rbac.ViewCredential)
		},
		ID:     func(c cred) int64 { return c.ID },
		Render: renderCredential,
		// 任何人都可以建立自己的 credential，所以 OPTIONS 一律列出 POST。
		Create: s.createCredential,
		Update: s.updateCredential,
		Delete: s.deleteCredential,
		CanUpdate: func(ctx context.Context, c cred) (bool, error) {
			return s.RBAC.Has(ctx, currentUser(ctx), rbac.ChangeCredential, &rbac.Object{Type: rbac.TypeCredential, ID: c.ID})
		},
	}
}

func (s *Server) listCredentials(ctx context.Context, q *query.Query, limit, offset int) ([]cred, error) {
	items, err := s.Credentials.List(ctx, q, limit, offset)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	cs, err := s.ops.WithCommon(ctx, len(items), func(i int) (*int64, *int64) {
		return items[i].CreatedByID, items[i].ModifiedByID
	})
	if err != nil {
		return nil, err
	}
	types, err := s.Credentials.ListTypes(ctx, query.New(credential.TypeSchema), -1, 0)
	if err != nil {
		return nil, err
	}
	typeByID := make(map[int64]credential.Type, len(types))
	for _, t := range types {
		typeByID[t.ID] = t
	}
	ids := make([]int64, len(items))
	var orgIDs []int64
	for i, c := range items {
		ids[i] = c.ID
		if c.OrganizationID != nil {
			orgIDs = append(orgIDs, *c.OrganizationID)
		}
	}
	orgs, err := s.ops.Organizations(ctx, orgIDs)
	if err != nil {
		return nil, err
	}
	userIDs, teamIDs, err := s.RBAC.DirectAssignees(ctx, rbac.TypeCredential, rbac.CredentialAdmin, ids)
	if err != nil {
		return nil, err
	}
	users, err := s.ops.Summaries(ctx, flatten(userIDs))
	if err != nil {
		return nil, err
	}
	teams, err := s.RBAC.ObjectSummaries(ctx, rbac.TypeTeam, flatten(teamIDs))
	if err != nil {
		return nil, err
	}
	out := make([]cred, len(items))
	for i, c := range items {
		out[i] = cred{Credential: c, Common: cs[i], typ: typeByID[c.CredentialTypeID]}
		if out[i].display, err = c.Display(out[i].typ); err != nil {
			return nil, err
		}
		if c.OrganizationID != nil {
			if o, ok := orgs[*c.OrganizationID]; ok {
				out[i].org = &orgSummary{ID: o.ID, Name: o.Name, Description: o.Description}
			}
		}
		for _, id := range userIDs[c.ID] {
			if u := users[id]; u != nil {
				out[i].users = append(out[i].users, u)
			}
		}
		for _, id := range teamIDs[c.ID] {
			if t, ok := teams[id]; ok {
				out[i].teams = append(out[i].teams, t)
			}
		}
	}
	return out, nil
}

// flatten 回傳 m 所有的值。
func flatten(m map[int64][]int64) []int64 {
	var out []int64
	for _, ids := range m {
		out = append(out, ids...)
	}
	return out
}

func renderCredential(c *resource.Context, x cred) any {
	var orgName []string
	if x.org != nil {
		orgName = []string{x.org.Name}
	}
	rel := related(c, "credentials", resource.NamedURL([]string{x.Name}, []string{x.typ.Name, x.typ.Kind}, orgName), x.CreatedByID, x.ModifiedByID)
	owners := []credentialOwner{}
	for _, u := range x.users {
		owners = append(owners, credentialOwner{u.ID, "user", u.Username, strings.TrimSpace(u.FirstName + " " + u.LastName), c.URL("users", u.ID)})
	}
	if x.org != nil {
		rel = append(rel, link{"organization", c.URL("organizations", x.org.ID)})
		owners = append(owners, credentialOwner{x.org.ID, "organization", x.org.Name, x.org.Description, c.URL("organizations", x.org.ID)})
	}
	for _, t := range x.teams {
		owners = append(owners, credentialOwner{t.ID, "team", t.Name, t.Description, c.URL("teams", t.ID)})
	}
	rel = append(rel, sub(c, "credentials", x.ID, "activity_stream", "owner_users", "owner_teams")...)
	rel = append(rel, link{"credential_type", c.URL("credential_types", x.CredentialTypeID)})
	if x.org == nil && len(x.users) > 0 {
		rel = append(rel, link{"user", c.URL("users", x.users[0].ID)})
	}
	return credentialJSON{
		ID: x.ID, Type: "credential", URL: c.URL("credentials", x.ID), Related: rel,
		SummaryFields: credentialSummary{
			Organization: x.org, CredentialType: orgSummary{x.typ.ID, x.typ.Name, x.typ.Description},
			CreatedBy: x.CreatedBy, ModifiedBy: x.ModifiedBy, Owners: owners,
		},
		Created: x.Created, Modified: x.Modified, Name: x.Name, Description: x.Description,
		Organization: x.OrganizationID, CredentialType: x.CredentialTypeID, Inputs: x.display,
		Kind: x.typ.NamespaceName(), Cloud: x.typ.Kind == "cloud", Kubernetes: x.typ.Kind == "kubernetes",
	}
}

// owner 是建立 credential 時指定的擁有者，恰好有一個。
type owner struct {
	user, team *int64
	org        *int64 // 直接指定的組織
}

const (
	msgOwnerMissing = "Missing 'user', 'team', or 'organization'."
	msgOwnerOne     = "Only one of 'user', 'team', or 'organization' should be provided, received %s fields."
)

// ownerInput 取出擁有者。看不到的使用者、團隊、組織與不存在相同，不透露它是否存在。
func (s *Server) ownerInput(ctx context.Context, p *resource.Payload) (owner, error) {
	var o owner
	var given []string
	actor := currentUser(ctx)
	for _, f := range []struct { // 依名稱排序，同 AWX 的訊息
		name    string
		dest    **int64
		visible func(id int64) (bool, error)
	}{
		{"organization", &o.org, func(id int64) (bool, error) {
			return s.RBAC.CanViewObject(ctx, actor, rbac.Object{Type: rbac.TypeOrganization, ID: id})
		}},
		{"team", &o.team, func(id int64) (bool, error) {
			c, err := s.RBAC.VisibleTeams(ctx, actor)
			return found(ctx, identity.TeamSchema, id, c, err, s.Users.CountTeams)
		}},
		{"user", &o.user, func(id int64) (bool, error) {
			c, err := s.RBAC.VisibleUsers(ctx, actor)
			return found(ctx, identity.UserSchema, id, c, err, s.Users.CountUsers)
		}},
	} {
		id, ok := p.Ref(f.name, resource.RefField{AllowNull: true})
		if !ok || id == nil {
			continue
		}
		ok, err := f.visible(*id)
		if err != nil {
			return o, err
		}
		if !ok {
			p.RefNotFound(f.name, *id)
		}
		*f.dest = id
		given = append(given, f.name)
	}
	if err := p.Err(); err != nil {
		return o, err
	}
	switch len(given) {
	case 0:
		if !actor.IsSuperuser && !p.Empty() {
			return o, resource.ErrPermissionDenied // AWX 的 CredentialAccess.can_add
		}
		return o, resource.FieldError("detail", msgOwnerMissing)
	case 1:
		return o, nil
	}
	return o, resource.FieldError("detail", strings.Replace(msgOwnerOne, "%s", strings.Join(given, ", "), 1))
}

// found 回傳 id 的物件是否存在且符合可見範圍 visible（nil 表示沒有限制）；err 是計算可見範圍的錯誤。
func found(ctx context.Context, schema *query.Schema, id int64, visible query.Cond, err error, count func(context.Context, *query.Query) (int64, error)) (bool, error) {
	if err != nil {
		return false, err
	}
	q := query.New(schema)
	q.And(schema.Eq("id", id))
	if visible != nil {
		q.And(visible)
	}
	n, err := count(ctx, q)
	return n > 0, err
}

// canOwn 回傳 actor 能不能替擁有者建立 credential（AWX 的 CredentialAccess.can_add）：自己或能修改的使用者、
// 能修改的團隊，或在組織上有 add_credential。
func (s *Server) canOwn(ctx context.Context, rb *rbac.Service, actor identity.User, o owner) (bool, error) {
	switch {
	case o.user != nil:
		if *o.user == actor.ID {
			return true, nil
		}
		target, err := s.Users.GetUser(ctx, *o.user)
		if err != nil {
			return false, err
		}
		return rb.CanChangeUser(ctx, actor, target)
	case o.team != nil:
		return rb.Has(ctx, actor, rbac.ChangeTeam, &rbac.Object{Type: rbac.TypeTeam, ID: *o.team})
	default:
		return rb.Has(ctx, actor, rbac.AddCredential, &rbac.Object{Type: rbac.TypeOrganization, ID: *o.org})
	}
}

// createCredential 建立 credential 並指派擁有者的角色，全部在一個交易中（ADR 0044）。與 AWX 相同，先檢查
// 擁有者與權限，再驗證其他欄位。
func (s *Server) createCredential(ctx context.Context, p *resource.Payload) (cred, error) {
	o, err := s.ownerInput(ctx, p)
	if err != nil {
		return cred{}, err
	}
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return cred{}, err
	}
	if err := allowed(s.canOwn(ctx, rb, currentUser(ctx), o)); err != nil {
		return cred{}, err
	}
	ch, err := s.credentialInput(ctx, p)
	if err != nil {
		return cred{}, err
	}
	c := ch.Apply(credential.Credential{OrganizationID: o.org})
	var created credential.Credential
	err = s.ops.Write(ctx, rb,
		func(ctx context.Context, tx pgx.Tx) error {
			if err := s.Credentials.Hold(ctx, tx); err != nil {
				return err
			}
			users := s.Users.WithTx(tx)
			switch {
			case o.team != nil:
				// credential 屬於團隊的組織。先讀取組織，才能依組織、團隊的順序鎖住。
				t, err := users.GetTeam(ctx, *o.team)
				if err == nil {
					t, err = users.LockTeam(ctx, *o.team, &t.OrganizationID)
				}
				if err != nil {
					return ownerGone(err, "team", *o.team)
				}
				c.OrganizationID = &t.OrganizationID
			case o.org != nil:
				return users.ShareOrganization(ctx, *o.org)
			case *o.user != currentUser(ctx).ID:
				// 依 id 的順序鎖住對象與 actor。
				_, err := users.LockUser(ctx, *o.user, currentUser(ctx).ID)
				return ownerGone(err, "user", *o.user)
			}
			return nil
		},
		func(ctx context.Context, tx pgx.Tx, rb *rbac.Service, actor identity.User) error {
			txs := *s
			txs.Users = s.Users.WithTx(tx)
			if err := allowed(txs.canOwn(ctx, rb, actor, o)); err != nil {
				return err
			}
			var ownerID int64
			if o.user != nil {
				ownerID = *o.user
			}
			var err error
			if created, err = s.Credentials.WithTx(tx).Create(ctx, &actor.ID, c, ch.Inputs, ownerID); err != nil {
				return err
			}
			return grantOwner(ctx, rb, actor, o, created.ID)
		})
	if err != nil {
		return cred{}, credentialError(err)
	}
	return reload(ctx, s.credentials(), created.ID)
}

// ownerGone 把擁有者在檢查之後被刪除的錯誤轉成與一開始就不存在相同的欄位錯誤。
func ownerGone(err error, field string, id int64) error {
	if errors.Is(err, core.ErrNotFound) {
		return resource.FieldError(field, fmt.Sprintf(`Invalid pk "%d" - object does not exist.`, id))
	}
	return err
}

// deleteCredential 刪除 credential，在交易中以鎖住後的內容重新檢查權限：它可能剛移到其他組織。
func (s *Server) deleteCredential(ctx context.Context, c cred) error {
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return err
	}
	if err := requireAs(ctx, rb, currentUser(ctx), rbac.DeleteCredential, rbac.TypeCredential, c.ID); err != nil {
		return err
	}
	var locked credential.Credential
	return s.ops.Write(ctx, rb,
		func(ctx context.Context, tx pgx.Tx) error {
			var err error
			locked, err = s.Credentials.Lock(ctx, tx, c.ID, credential.Changes{})
			return err
		},
		func(ctx context.Context, tx pgx.Tx, rb *rbac.Service, actor identity.User) error {
			if err := requireAs(ctx, rb, actor, rbac.DeleteCredential, rbac.TypeCredential, c.ID); err != nil {
				return err
			}
			return s.Credentials.Delete(ctx, tx, &actor.ID, locked)
		})
}

// grantOwner 指派建立時的角色：指定的使用者是 Credential Admin；指定的團隊是 Credential Use。不是個人的
// credential 時，建立者如果不能管理它（例如團隊的管理者），也是 Credential Admin。
func grantOwner(ctx context.Context, rb *rbac.Service, actor identity.User, o owner, id int64) error {
	role := func(name string) (int64, error) {
		rd, err := rb.GetRoleDefinitionByName(ctx, name)
		if err != nil {
			return 0, errors.New("managed role " + name + ": " + err.Error()) // 不保留 core.ErrNotFound，避免回 404
		}
		return rd.ID, nil
	}
	admin, err := role(rbac.CredentialAdmin)
	if err != nil {
		return err
	}
	if o.user != nil {
		_, err := rb.AssignUser(ctx, &actor.ID, admin, *o.user, &id)
		return err
	}
	ok, err := rb.Has(ctx, actor, rbac.ChangeCredential, &rbac.Object{Type: rbac.TypeCredential, ID: id})
	if err != nil {
		return err
	}
	if !ok {
		if _, err := rb.AssignUser(ctx, &actor.ID, admin, actor.ID, &id); err != nil {
			return err
		}
	}
	if o.team == nil {
		return nil
	}
	use, err := role(rbac.CredentialUse)
	if err != nil {
		return err
	}
	_, err = rb.AssignTeam(ctx, &actor.ID, use, *o.team, &id)
	return err
}

// credentialInput 取出名稱、說明、類型與輸入。建立時沒有送出的 inputs 是空的；PUT 時保留原本的值，不像
// AWX 設為預設值而清空機密（ADR 0044）。
func (s *Server) credentialInput(ctx context.Context, p *resource.Payload) (credential.Changes, error) {
	var ch credential.Changes
	if v, ok := p.String("name", resource.StringField{Required: true, MaxLength: maxResourceName, NullAsEmpty: true}); ok {
		ch.Name = &v
	}
	if v, ok := p.String("description", resource.StringField{AllowBlank: true, NullAsEmpty: true}); ok {
		ch.Description = &v
	} else if !p.Partial && !p.Has("description") {
		ch.Description = new("")
	}
	if id, ok := p.Ref("credential_type", resource.RefField{Required: true}); ok && id != nil {
		_, err := s.Credentials.GetType(ctx, *id)
		switch {
		case errors.Is(err, core.ErrNotFound):
			p.RefNotFound("credential_type", *id)
		case err != nil:
			return ch, err
		default:
			ch.TypeID = id
		}
	}
	if v, ok := rawValue(p, "inputs"); ok {
		switch v := v.(type) {
		case nil:
			p.AddError("inputs", "This field may not be null.")
		case map[string]any:
			ch.Inputs = v
		default:
			raw, _ := p.Raw("inputs")
			p.AddError("inputs", "Expected a dictionary of items but got type \""+resource.PythonType(raw)+"\".")
		}
	}
	return ch, p.Err()
}

// updateCredential 修改 credential。需要 change_credential；換到其他組織時另外需要新組織的 add_credential，
// 改為不屬於任何組織只有 superuser 可以（組織會失去對它的控制）。user 與 team 只用於建立，會被忽略。
func (s *Server) updateCredential(ctx context.Context, cur cred, p *resource.Payload) (cred, error) {
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return cred{}, err
	}
	actor := currentUser(ctx)
	if err := requireAs(ctx, rb, actor, rbac.ChangeCredential, rbac.TypeCredential, cur.ID); err != nil {
		return cred{}, err
	}
	var org **int64
	if id, ok := p.Ref("organization", resource.RefField{AllowNull: true}); ok {
		if id != nil && (cur.OrganizationID == nil || *id != *cur.OrganizationID) {
			visible, err := s.RBAC.CanViewObject(ctx, actor, rbac.Object{Type: rbac.TypeOrganization, ID: *id})
			if err != nil {
				return cred{}, err
			}
			if !visible {
				p.RefNotFound("organization", *id)
			}
		}
		org = &id
	}
	ch, err := s.credentialInput(ctx, p)
	if err != nil {
		return cred{}, err
	}
	ch.Organization = org
	check := func(ctx context.Context, rb *rbac.Service, actor identity.User, cur credential.Credential) error {
		if err := requireAs(ctx, rb, actor, rbac.ChangeCredential, rbac.TypeCredential, cur.ID); err != nil {
			return err
		}
		next := ch.Apply(cur).OrganizationID
		switch {
		case actor.IsSuperuser, next == nil && cur.OrganizationID == nil, next != nil && cur.OrganizationID != nil && *next == *cur.OrganizationID:
			return nil
		case next == nil:
			return resource.ErrPermissionDenied
		}
		return requireAs(ctx, rb, actor, rbac.AddCredential, rbac.TypeOrganization, *next)
	}
	if err := check(ctx, rb, actor, cur.Credential); err != nil {
		return cred{}, err
	}
	var locked credential.Credential
	err = s.ops.Write(ctx, rb,
		func(ctx context.Context, tx pgx.Tx) error {
			var err error
			locked, err = s.Credentials.Lock(ctx, tx, cur.ID, ch)
			return err
		},
		func(ctx context.Context, tx pgx.Tx, rb *rbac.Service, actor identity.User) error {
			if err := check(ctx, rb, actor, locked); err != nil {
				return err
			}
			_, err := s.Credentials.Update(ctx, tx, &actor.ID, locked, ch)
			return err
		})
	if err != nil {
		return cred{}, credentialError(err)
	}
	return reload(ctx, s.credentials(), cur.ID)
}

// credentialError 把 inputs 的驗證錯誤轉成 AWX 的格式：{"inputs": {欄位: [訊息]}} 或 {"inputs": [訊息]}。
func credentialError(err error) error {
	ie, ok := errors.AsType[*credential.InputError](err)
	switch {
	case !ok:
		return err
	case ie.Message != "":
		return resource.FieldError("inputs", ie.Message)
	}
	return &resource.NestedError{Field: "inputs", Fields: ie.Fields}
}

// registerCredentials 掛上 credential_types/、credentials/ 與它們的子端點。
func (s *Server) registerCredentials(mux *http.ServeMux, prefix string, creds *resource.Resource[cred],
	orgs *resource.Resource[organization], teams *resource.Resource[team], users *resource.Resource[user],
) {
	types := s.credentialTypes()
	resource.Register(mux, s.api, prefix, types)
	resource.Register(mux, s.api, prefix, creds)
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[credentialType, cred]{
		Name: "Credential Type Credential List", Parent: types, Child: creds, Path: "credentials",
		Filter: func(t credentialType) query.Cond { return credential.Schema.Eq("credential_type", t.ID) },
	})
	object := func(c cred) rbac.Object { return rbac.Object{Type: rbac.TypeCredential, ID: c.ID} }
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[cred, user]{
		Name: "Credential Owner Users List", Parent: creds, Child: users, Path: "owner_users",
		Filter: func(c cred) query.Cond { return rbac.DirectUsers(object(c), rbac.CredentialAdmin) },
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[cred, team]{
		Name: "Credential Owner Teams List", Parent: creds, Child: teams, Path: "owner_teams",
		Filter: func(c cred) query.Cond { return rbac.DirectTeams(object(c), rbac.CredentialAdmin) },
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[organization, cred]{
		Name: "Organization Credential List", Parent: orgs, Child: creds, Path: "credentials", Fields: credentialFields(),
		Filter: func(o organization) query.Cond { return credential.Schema.Eq("organization", o.ID) },
		Create: func(ctx context.Context, o organization, p *resource.Payload) (cred, error) {
			return s.createOwned(ctx, p, "organization", o.ID)
		},
		CanCreate: func(ctx context.Context, o organization) (bool, error) {
			return s.canOwn(ctx, s.RBAC, currentUser(ctx), owner{org: &o.ID})
		},
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[team, cred]{
		Name: "Team Credentials List", Parent: teams, Child: creds, Path: "credentials", Fields: credentialFields(),
		Filter: func(t team) query.Cond { return rbac.TeamObjects(t.ID, rbac.TypeCredential) },
		Create: func(ctx context.Context, t team, p *resource.Payload) (cred, error) {
			return s.createOwned(ctx, p, "team", t.ID)
		},
		CanCreate: func(ctx context.Context, t team) (bool, error) {
			return s.canOwn(ctx, s.RBAC, currentUser(ctx), owner{team: &t.ID})
		},
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[user, cred]{
		Name: "User Credentials List", Parent: users, Child: creds, Path: "credentials", Fields: credentialFields(),
		Filter: func(u user) query.Cond { return rbac.AccessibleTo(u.User, rbac.ViewCredential) },
		Create: func(ctx context.Context, u user, p *resource.Payload) (cred, error) {
			return s.createOwned(ctx, p, "user", u.ID)
		},
		CanCreate: func(ctx context.Context, u user) (bool, error) {
			return s.canOwn(ctx, s.RBAC, currentUser(ctx), owner{user: &u.ID})
		},
	})
}

// createOwned 在父物件（AWX 的 parent_key）之下建立 credential，請求中其他的擁有者會被忽略。
func (s *Server) createOwned(ctx context.Context, p *resource.Payload, key string, id int64) (cred, error) {
	for _, name := range []string{"organization", "team", "user"} {
		p.Set(name, nil)
	}
	p.Set(key, id)
	return s.createCredential(ctx, p)
}
