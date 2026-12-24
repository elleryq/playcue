package endpoint

import (
	"context"
	"net/http"
	"strconv"

	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/auth"
)

// Challenge 是 401 回應的 WWW-Authenticate 與附加在 detail 後面的說明，依 API 而不同
// （見 ADR 0024）。DRF 沒有 WWW-Authenticate 時改回 403，因此 Header 不可為空。
type Challenge struct {
	Header string // WWW-Authenticate
	Hint   string // 附加在 401 的 detail 後面，例如 AWX 的 " To establish a login session, ..."
}

// DefaultChallenge 是 context 中沒有 Challenge 時使用的值。
var DefaultChallenge = Challenge{Header: "Bearer realm=api"}

type challengeKey struct{}

// WithChallenge 回傳帶有 Challenge 的 context，由 API 層依前綴設定。
func WithChallenge(ctx context.Context, c Challenge) context.Context {
	return context.WithValue(ctx, challengeKey{}, c)
}

func challengeFrom(ctx context.Context) Challenge {
	if c, ok := ctx.Value(challengeKey{}).(Challenge); ok {
		return c
	}
	return DefaultChallenge
}

// writeAuthError 回應驗證錯誤：401 帶 WWW-Authenticate（依路徑前綴，WithChallenge），detail 加上 Hint。
func writeAuthError(w http.ResponseWriter, r *http.Request, e *auth.Error) {
	detail := e.Detail
	if e.Status == http.StatusUnauthorized {
		c := challengeFrom(r.Context())
		w.Header().Set("WWW-Authenticate", c.Header)
		detail += c.Hint
	}
	if e.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.FormatInt(e.RetryAfter, 10))
	}
	render.JSON(w, e.Status, render.Detail{Detail: detail})
}

// WriteActorGone 回應操作期間目前的使用者被刪除（core.ErrUnknownActor）：視為驗證失效，回 401。
// detail 與這個使用者下一個請求會得到的相同：以 session 驗證時 session 隨使用者刪除，
// 回「沒有提供憑證」；token 也隨使用者刪除，回「token 不正確」；Basic 等帶帳號密碼的驗證回「帳號或密碼錯誤」。
func WriteActorGone(w http.ResponseWriter, r *http.Request) {
	e := auth.ErrInvalidCredentials
	if id := auth.FromContext(r.Context()).Identity; id != nil {
		switch {
		case id.Session != nil:
			e = auth.ErrNotAuthenticated
		case id.Token != nil:
			e = auth.ErrInvalidToken
		}
	}
	writeAuthError(w, r, e)
}
