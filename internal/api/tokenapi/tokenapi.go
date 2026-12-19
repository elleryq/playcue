// Package tokenapi 是 personal access token 的端點在 controller API 與 gateway API 共用的部分
// （ADR 0032）：可見範圍、權限、請求內容與寫入。表示與 OPTIONS 的欄位由各 API 提供。
//
// token 的 scope 對請求方法的限制不在這裡，由 endpoint 套件對所有端點檢查。
package tokenapi

import (
	"context"
	"net/http"

	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/auth"
	"github.com/elleryq/playcue/internal/query"
)

// Token 是一個 token、它的共同欄位與使用者的摘要。
type Token struct {
	auth.AccessToken
	identityapi.Common
	User *identityapi.UserSummary
	// Value 是 token 的值，只有建立的回應有；其他情況是空字串。
	Value string
}

// Display 回傳 API 輸出的 token 欄位：建立的回應是它的值，其他是 censored。
func (t Token) Display(censored string) string {
	if t.Value != "" {
		return t.Value
	}
	return censored
}

// Server 提供一套 API 的 token 端點。
type Server struct {
	API    *resource.API
	Ops    *identityapi.Service
	Tokens *auth.Tokens
	// ListName、DetailName 與 Fields 出現在 OPTIONS 的 metadata。
	ListName, DetailName string
	Fields               []render.Field
	// DetailFields 與 PersonalFields 是詳細頁與 personal_tokens/ 的欄位；nil 時使用 Fields。
	DetailFields, PersonalFields []render.Field
	Render                       func(c *resource.Context, t Token) any
	// AWX 為 true 時依 AWX 的 serializer 取值：description 接受 null，PUT 沒有 description 時設為
	// 空字串，建立之後 application 唯讀。
	AWX bool
}

// Register 把 tokens/ 與使用者之下的 tokens/、personal_tokens/ 掛到 mux 的 prefix 之下。userID 回傳
// 父物件的 id；create 決定使用者之下的端點能不能以 POST 建立。
func Register[U any](mux *http.ServeMux, s *Server, prefix string, users *resource.Resource[U], userID func(U) int64, create bool) {
	tokens := s.resource()
	resource.Register(mux, s.API, prefix, tokens)
	for _, l := range []struct {
		name, path string
		personal   bool // 只有沒有 application 的 token
	}{
		{"User Tokens List", "tokens", false},
		{"User Personal Tokens List", "personal_tokens", true},
	} {
		sub := &resource.SubList[U, Token]{
			Name: l.name, Parent: users, Child: tokens, Path: l.path,
			Filter: func(u U) query.Cond {
				c := auth.TokenSchema.Eq("user", userID(u))
				if l.personal {
					c = query.And(c, query.SQL(func(_ func(any) string, t string) string { return t + ".application_id IS NULL" }))
				}
				return c
			},
		}
		if l.personal {
			sub.Fields = s.PersonalFields
		}
		if create {
			sub.Create = func(ctx context.Context, u U, p *resource.Payload) (Token, error) {
				// 只能替自己建立。AWX 忽略路徑中的使用者，建立的是發出請求的人的 token（ADR 0032）。
				if userID(u) != identityapi.CurrentUser(ctx).ID {
					return Token{}, resource.ErrPermissionDenied
				}
				return s.create(ctx, p, l.personal)
			}
			sub.CanCreate = func(ctx context.Context, u U) (bool, error) {
				return userID(u) == identityapi.CurrentUser(ctx).ID, nil
			}
		}
		resource.RegisterSubList(mux, s.API, prefix, sub)
	}
}

func (s *Server) resource() *resource.Resource[Token] {
	return &resource.Resource[Token]{
		ListName: s.ListName, DetailName: s.DetailName, Path: "tokens",
		Schema:       auth.TokenSchema,
		Fields:       s.Fields,
		DetailFields: s.DetailFields,
		List:         s.list,
		Count:        s.Tokens.Count,
		Visible:      s.visible,
		ID:           func(t Token) int64 { return t.ID },
		Render:       s.Render,
		Create:       func(ctx context.Context, p *resource.Payload) (Token, error) { return s.create(ctx, p, false) },
		Update:       s.update,
		Delete: func(ctx context.Context, t Token) error {
			if !canChange(ctx, t) {
				return resource.ErrPermissionDenied
			}
			return s.Tokens.Delete(ctx, identityapi.ActorID(ctx), t.ID)
		},
		CanUpdate: func(ctx context.Context, t Token) (bool, error) { return canChange(ctx, t), nil },
	}
}

// visible 是看得到的 token：自己的；superuser 與 Platform Auditor 是全部。
func (s *Server) visible(ctx context.Context) (query.Cond, error) {
	u := identityapi.CurrentUser(ctx)
	if u.IsSuperuser {
		return nil, nil
	}
	auditors, err := s.Ops.RBAC.PlatformAuditors(ctx, []int64{u.ID})
	if err != nil || auditors[u.ID] {
		return nil, err
	}
	return auth.TokenSchema.Eq("user", u.ID), nil
}

// canChange 回傳目前的使用者能不能修改、刪除 t：自己的，或是 superuser。
func canChange(ctx context.Context, t Token) bool {
	u := identityapi.CurrentUser(ctx)
	return u.IsSuperuser || u.ID == t.UserID
}

func (s *Server) list(ctx context.Context, q *query.Query, limit, offset int) ([]Token, error) {
	items, err := s.Tokens.List(ctx, q, limit, offset)
	if err != nil {
		return nil, err
	}
	cs, err := s.Ops.WithCommon(ctx, len(items), func(i int) (*int64, *int64) {
		return items[i].CreatedByID, items[i].ModifiedByID
	})
	if err != nil {
		return nil, err
	}
	ids := make([]int64, len(items))
	for i, t := range items {
		ids[i] = t.UserID
	}
	users, err := s.Ops.Summaries(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]Token, len(items))
	for i, t := range items {
		out[i] = Token{AccessToken: t, Common: cs[i], User: users[t.UserID]}
	}
	return out, nil
}

// get 讀取寫入之後的 token。
func (s *Server) get(ctx context.Context, id int64) (Token, error) {
	q := query.New(auth.TokenSchema)
	q.And(auth.TokenSchema.Eq("id", id))
	items, err := s.list(ctx, q, 1, 0)
	if err != nil {
		return Token{}, err
	}
	if len(items) == 0 {
		return Token{}, resource.ErrNotFound
	}
	return items[0], nil
}

// input 取出請求內容；checkApplication 為 false 時 application 唯讀（忽略）。
func (s *Server) input(p *resource.Payload, checkApplication bool) (auth.TokenChanges, error) {
	var c auth.TokenChanges
	if v, ok := p.String("description", resource.StringField{AllowBlank: true, NullAsEmpty: s.AWX}); ok {
		c.Description = &v
	}
	if checkApplication {
		// 還沒有 OAuth2 application：只接受 null，其他 id 都不存在。
		if id, ok := p.Ref("application", resource.RefField{AllowNull: true}); ok && id != nil {
			p.RefNotFound("application", *id)
		}
	}
	if v, ok := p.String("scope", resource.StringField{AllowBlank: s.AWX}); ok {
		scope, valid := auth.ParseScope(v)
		if !valid {
			p.AddError("scope", "Must be a simple space-separated string with allowed scopes ['read', 'write'].")
		}
		c.Scope = &scope
	}
	return c, p.Err()
}

// create 替目前的使用者建立 token。回傳的 Token 有 Value。
func (s *Server) create(ctx context.Context, p *resource.Payload, personal bool) (Token, error) {
	c, err := s.input(p, !personal)
	if err != nil {
		return Token{}, err
	}
	scope, description := auth.ScopeWrite, ""
	if c.Scope != nil {
		scope = *c.Scope
	}
	if c.Description != nil {
		description = *c.Description
	}
	id, value, err := s.Tokens.Create(ctx, auth.FromContext(ctx).Identity, scope, description)
	if err != nil {
		return Token{}, err
	}
	t, err := s.get(ctx, id)
	if err != nil {
		return Token{}, err
	}
	t.Value = value
	return t, nil
}

// update 修改 description 與 scope。PUT 沒有 scope 時保留原本的值：設回預設值會把 read 的 token 變成
// write（ADR 0032）。
func (s *Server) update(ctx context.Context, t Token, p *resource.Payload) (Token, error) {
	if !canChange(ctx, t) {
		return Token{}, resource.ErrPermissionDenied
	}
	c, err := s.input(p, !s.AWX)
	if err != nil {
		return Token{}, err
	}
	if s.AWX && !p.Partial && c.Description == nil {
		c.Description = new("")
	}
	if err := s.Tokens.Update(ctx, identityapi.ActorID(ctx), t.ID, c); err != nil {
		return Token{}, err
	}
	return s.get(ctx, t.ID)
}
