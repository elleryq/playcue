package controller

import (
	"net/http"
	"time"

	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/api/tokenapi"
)

// censored 是 AWX 的 CENSOR_VALUE：token 的值只在建立時輸出。
const censored = "************"

type tokenSummary struct {
	User *userSummary `json:"user,omitempty"`
}

// tokenJSON 是 AWX 24.6.1 的 OAuth2TokenSerializer 的欄位與順序。
type tokenJSON struct {
	ID            int64        `json:"id"`
	Type          string       `json:"type"`
	URL           string       `json:"url"`
	Related       links        `json:"related"`
	SummaryFields tokenSummary `json:"summary_fields"`
	Created       time.Time    `json:"created"`
	Modified      time.Time    `json:"modified"`
	Description   string       `json:"description"`
	User          int64        `json:"user"`
	Token         string       `json:"token"`
	RefreshToken  *string      `json:"refresh_token"` // 只有 application 的 token 才有
	Application   *int64       `json:"application"`
	Expires       time.Time    `json:"expires"`
	Scope         string       `json:"scope"`
}

const tokenScopeHelp = "Allowed scopes, further restricts user's permissions. " +
	"Must be a simple space-separated string with allowed scopes ['read', 'write']."

// tokenFields 是 OAuth2TokenSerializer 的欄位；application 是否唯讀由 appReadOnly 決定。AWX 的
// OAuth2TokenDetailSerializer（詳細頁）與 UserPersonalTokenSerializer（personal_tokens/）把它列為唯讀。
func tokenFields(appReadOnly bool) []render.Field {
	return append(commonFields("o_auth2_access_token", "Access Token", true),
		field("description", render.FieldInfo{
			Type: "string", Label: "Description", HelpText: "Optional description of this access token.",
			Filterable: new(true), HasDefault: true, Default: "",
		}),
		field("user", render.FieldInfo{
			Type: "id", ReadOnly: true, Label: "User", HelpText: "The user representing the token owner", Filterable: new(true),
		}),
		field("token", render.FieldInfo{Type: "string", ReadOnly: true, Label: "Token", Filterable: new(false)}),
		field("refresh_token", render.FieldInfo{Type: "string", ReadOnly: true, Label: "Refresh token", Filterable: new(false)}),
		field("application", render.FieldInfo{Type: "id", ReadOnly: appReadOnly, Label: "Application", Filterable: new(true)}),
		field("expires", render.FieldInfo{Type: "datetime", ReadOnly: true, Label: "Expires", Filterable: new(true)}),
		field("scope", render.FieldInfo{
			Type: "string", Label: "Scope", HelpText: tokenScopeHelp, Filterable: new(true), HasDefault: true, Default: "write",
		}),
	)
}

// registerTokens 掛上 tokens/ 與 users/<id>/tokens/、personal_tokens/（ADR 0032）。
func (s *Server) registerTokens(mux *http.ServeMux, prefix string, users *resource.Resource[user]) {
	tokenapi.Register(mux, &tokenapi.Server{
		API: s.api, Ops: s.ops, Tokens: s.Tokens,
		ListName: "OAuth2 Tokens", DetailName: "OAuth Token Detail",
		Fields: tokenFields(false), DetailFields: tokenFields(true), PersonalFields: tokenFields(true),
		Render: renderToken, AWX: true,
	}, prefix, users, func(u user) int64 { return u.ID }, true)
}

func renderToken(c *resource.Context, t tokenapi.Token) any {
	return tokenJSON{
		ID: t.ID, Type: "o_auth2_access_token", URL: c.URL("tokens", t.ID),
		Related:       links{{"user", c.URL("users", t.UserID)}},
		SummaryFields: tokenSummary{User: t.User},
		Created:       t.Created, Modified: t.Modified,
		Description: t.Description, User: t.UserID, Token: t.Display(censored),
		Application: t.ApplicationID, Expires: t.Expires, Scope: t.Scope,
	}
}
