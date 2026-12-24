package auth

import (
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/settings"
)

// Basic 是 HTTP Basic 驗證器，行為與 DRF 的 BasicAuthentication 相同。
// 執行期設定 AUTH_BASIC_ENABLED 為 false 時視為沒有這種憑證。
// 不建立 session，也不更新 last_login。
type Basic struct {
	Users    *identity.Service
	Settings *settings.Store
	Logger   *slog.Logger
	// Limiter 限制驗證失敗的次數（ADR 0041）；nil 表示不限制。
	Limiter *Limiter
}

// Authenticate 實作 Authenticator。
func (b *Basic) Authenticate(r *http.Request) (*Identity, error) {
	fields := strings.Fields(r.Header.Get("Authorization"))
	if len(fields) == 0 || !strings.EqualFold(fields[0], "basic") {
		return nil, nil
	}
	ctx := r.Context()
	enabled, err := b.Settings.Bool(ctx, "AUTH_BASIC_ENABLED")
	if err != nil {
		return nil, err
	}
	if !enabled {
		return nil, nil
	}
	username, pw, perr := parseBasic(fields)
	if perr != nil {
		return nil, perr
	}
	var att *Attempt
	if b.Limiter != nil {
		// 鎖定中時回 429，不驗證密碼（ADR 0041）。
		if att, err = b.Limiter.Begin(ctx, MethodBasic, username, r.RemoteAddr); err != nil {
			return nil, err
		}
	}
	u, version, err := b.Users.AuthenticateVersion(ctx, username, pw)
	if errors.Is(err, identity.ErrInvalidCredentials) {
		logFailure(r, b.Logger, MethodBasic, username)
		if att != nil {
			if err := att.Fail(ctx); err != nil {
				return nil, err
			}
		}
		return nil, ErrInvalidCredentials
	}
	if err != nil {
		return nil, err
	}
	if att != nil {
		if err := att.Succeed(ctx); err != nil {
			return nil, err
		}
	}
	return &Identity{User: u, Method: MethodBasic, PasswordVersion: version}, nil
}

// parseBasic 解析 Authorization header 以空白分開的欄位（第一個是 "Basic"）。
func parseBasic(fields []string) (username, pw string, _ *Error) {
	switch {
	case len(fields) == 1:
		return "", "", failed(msgBasicNoCredentials)
	case len(fields) > 2:
		return "", "", failed(msgBasicContainsSpaces)
	}
	decoded, err := base64.StdEncoding.DecodeString(fields[1])
	if err != nil {
		return "", "", failed(msgBasicNotBase64)
	}
	username, pw, ok := strings.Cut(string(decoded), ":")
	if !ok {
		return "", "", failed(msgBasicNotBase64)
	}
	return username, pw, nil
}

// logFailure 記錄驗證失敗：帳號、方式與來源位址，不記密碼。
func logFailure(r *http.Request, logger *slog.Logger, method Method, username string) {
	if logger == nil {
		return
	}
	logger.WarnContext(r.Context(), "authentication failed",
		"method", string(method), "username", username, "remote_addr", r.RemoteAddr)
}
