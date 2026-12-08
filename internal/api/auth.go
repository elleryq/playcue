package api

import (
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/elleryq/playcue/internal/api/endpoint"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/auth"
)

// 401 的 WWW-Authenticate 與說明（ADR 0024）。
var (
	// controllerChallenge 與 AWX 相同；還沒有 OAuth2，不帶 authorization_url。
	controllerChallenge = endpoint.Challenge{
		Header: "Bearer realm=api",
		Hint:   " To establish a login session, visit /api/login/.",
	}
	// gatewayChallenge 是 django-ansible-base 的 SessionAuthentication 的 challenge。
	gatewayChallenge = endpoint.Challenge{Header: "Session"}
)

func challengeFor(path string) endpoint.Challenge {
	if strings.HasPrefix(path, "/api/gateway/") {
		return gatewayChallenge
	}
	return controllerChallenge
}

// withAuth 以驗證器鏈驗證每個請求，結果放進 context（見 auth.FromContext），
// 是否放行由各 endpoint 決定。驗證器的內部錯誤（例如資料庫）回應 500。
//
// 以 session 驗證時回傳 Session-Timeout header，延長了到期時間時重送 cookie。
func withAuth(chain auth.Authenticator, sessions *auth.Sessions, logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st, err := auth.Result(chain.Authenticate(r))
		if err != nil {
			render.ServerError(w, r, logger, err)
			return
		}
		if id := st.Identity; id != nil && id.Session != nil {
			w.Header().Set("Session-Timeout", strconv.FormatInt(int64(id.Session.Age/time.Second), 10))
			if id.Session.Refreshed {
				http.SetCookie(w, sessions.Cookie(id.Session))
			}
		}
		ctx := auth.NewContext(r.Context(), st)
		ctx = endpoint.WithChallenge(ctx, challengeFor(r.URL.Path))
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
