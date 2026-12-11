package endpoint

import (
	"context"
	"net/http"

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

// WriteAuthError 回應驗證錯誤：401 帶 WWW-Authenticate（依路徑前綴，WithChallenge），detail 加上 Hint。
func WriteAuthError(w http.ResponseWriter, r *http.Request, e *auth.Error) {
	detail := e.Detail
	if e.Status == http.StatusUnauthorized {
		c := challengeFrom(r.Context())
		w.Header().Set("WWW-Authenticate", c.Header)
		detail += c.Hint
	}
	render.JSON(w, e.Status, render.Detail{Detail: detail})
}
