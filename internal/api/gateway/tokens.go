package gateway

import (
	"net/http"
	"time"

	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/api/tokenapi"
	"github.com/elleryq/playcue/internal/secret"
)

// encrypted 是 django-ansible-base 的 ENCRYPTED_STRING：token 的值只在建立時輸出。
const encrypted = secret.Placeholder

type tokenSummary struct {
	ModifiedBy *userSummary `json:"modified_by,omitempty"`
	CreatedBy  *userSummary `json:"created_by,omitempty"`
	User       *userSummary `json:"user,omitempty"`
}

// tokenJSON 是 django-ansible-base 的 OAuth2TokenSerializer 的欄位。
type tokenJSON struct {
	ID            int64             `json:"id"`
	URL           string            `json:"url"`
	Related       map[string]string `json:"related"`
	SummaryFields tokenSummary      `json:"summary_fields"`
	Created       time.Time         `json:"created"`
	CreatedBy     *int64            `json:"created_by"`
	Modified      time.Time         `json:"modified"`
	ModifiedBy    *int64            `json:"modified_by"`
	Expires       time.Time         `json:"expires"`
	User          int64             `json:"user"`
	Application   *int64            `json:"application"`
	Description   string            `json:"description"`
	LastUsed      *time.Time        `json:"last_used"`
	Scope         string            `json:"scope"`
	Token         string            `json:"token"`
	RefreshToken  *string           `json:"refresh_token"` // 只有 application 的 token 才有
}

func tokenFields() []render.Field {
	f := func(name string, info render.FieldInfo) render.Field { return render.Field{Name: name, Info: info} }
	return append(commonFields(),
		f("expires", render.FieldInfo{Type: "datetime", ReadOnly: true, Label: "Expires"}),
		f("user", render.FieldInfo{Type: "field", ReadOnly: true, Label: "User", HelpText: "The user representing the token owner."}),
		f("application", render.FieldInfo{
			Type: "field", Label: "Application",
			HelpText: "The related application. If None, this is a user token instead of an application token.",
		}),
		f("description", render.FieldInfo{Type: "string", Label: "Description", HelpText: "A description for this token."}),
		f("last_used", render.FieldInfo{Type: "datetime", ReadOnly: true, Label: "Last used", HelpText: "A timestamp of when this token was last used."}),
		f("scope", render.FieldInfo{
			Type: "string", Label: "Scope", HelpText: "Allowed scopes, further restricts user permissions. " +
				"Must be a simple space-separated string with allowed scopes ['read', 'write'].",
		}),
		f("token", render.FieldInfo{Type: "string", ReadOnly: true, Label: "Token", HelpText: "The generated token value."}),
		f("refresh_token", render.FieldInfo{Type: "field", ReadOnly: true, Label: "Refresh token"}),
	)
}

// registerTokens 掛上 tokens/ 與唯讀的 users/<id>/tokens/、personal_tokens/（ADR 0032）。
func (s *Server) registerTokens(mux *http.ServeMux, users *resource.Resource[user]) {
	tokenapi.Register(mux, &tokenapi.Server{
		API: s.api, Ops: s.ops, Tokens: s.Tokens,
		ListName: "Token List", DetailName: "Token Detail",
		Fields: tokenFields(), Render: renderToken,
	}, Prefix, users, func(u user) int64 { return u.ID }, false)
}

func renderToken(c *resource.Context, t tokenapi.Token) any {
	return tokenJSON{
		ID: t.ID, URL: c.URL("tokens", t.ID),
		Related:       relatedLinks(c, t.CreatedByID, t.ModifiedByID, map[string]string{"user": c.URL("users", t.UserID)}),
		SummaryFields: tokenSummary{ModifiedBy: t.ModifiedBy, CreatedBy: t.CreatedBy, User: t.User},
		Created:       t.Created, CreatedBy: t.CreatedByID, Modified: t.Modified, ModifiedBy: t.ModifiedByID,
		Expires: t.Expires, User: t.UserID, Application: t.ApplicationID, Description: t.Description,
		LastUsed: t.LastUsed, Scope: t.Scope, Token: t.Display(encrypted),
	}
}
