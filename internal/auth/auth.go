package auth

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/elleryq/playcue/internal/core/identity"
)

// Method 是驗證方式。
type Method string

// 驗證方式。
const (
	MethodBasic   Method = "basic"
	MethodSession Method = "session"
	MethodToken   Method = "token"
)

// Identity 是驗證成功的結果。
type Identity struct {
	User   identity.User
	Method Method
	// Session 是以 session 驗證時的 session，其他方式為 nil。
	Session *Session
	// Token 是以 personal access token 驗證時的 token，其他方式為 nil。
	Token *TokenIdentity
	// PasswordVersion 是以 Basic 驗證時，通過驗證的密碼的版本（見 Recheck）。
	PasswordVersion int64
}

// Allows 回傳這次的驗證能不能送出 method 的請求：以 token 驗證時依它的 scope（ADR 0032），其他方式
// 沒有限制。通過之後仍要檢查使用者的權限。
func (id *Identity) Allows(method string) bool {
	if id.Token == nil {
		return true
	}
	scopes := strings.Fields(id.Token.Scope)
	if slices.Contains(scopes, ScopeWrite) {
		return true // write 包含 read
	}
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return slices.Contains(scopes, ScopeRead)
	}
	return false
}

// Error 是驗證失敗，回應的狀態碼為 Status（401 或 403），內容為 {"detail": Detail}。
type Error struct {
	Status int
	Detail string
	// RetryAfter 不是 0 時回應帶 Retry-After（秒），給 429 使用。
	RetryAfter int64
}

func (e *Error) Error() string { return e.Detail }

// DRF 的訊息。
const (
	msgNotProvided         = "Authentication credentials were not provided."
	msgInvalidCredentials  = "Invalid username/password."
	msgBasicNoCredentials  = "Invalid basic header. No credentials provided."
	msgBasicContainsSpaces = "Invalid basic header. Credentials string should not contain spaces."
	msgBasicNotBase64      = "Invalid basic header. Credentials not correctly base64 encoded."
	msgInvalidToken        = "Invalid token."
	msgTokenNoCredentials  = "Invalid token header. No credentials provided."
	msgTokenContainsSpaces = "Invalid token header. Token string should not contain spaces."
	// msgCSRFFailed 以 DRF 的 "CSRF Failed: " 開頭；不附上 CrossOriginProtection 的原因。
	msgCSRFFailed = "CSRF Failed: Cross-origin request rejected."
)

// 以下的錯誤是共用的值（指標，讓 errors.Is 可以比較），所有請求都會用到，不可修改其欄位。

// ErrNotAuthenticated 是沒有憑證時的錯誤（401），給需要驗證的 endpoint 使用。
var ErrNotAuthenticated = &Error{Status: http.StatusUnauthorized, Detail: msgNotProvided}

// ErrCSRF 是 CSRF 檢查失敗（403）。
var ErrCSRF = &Error{Status: http.StatusForbidden, Detail: msgCSRFFailed}

// ErrInvalidCredentials 是帳號或密碼錯誤（401），訊息與 DRF 的 Basic 驗證相同。
var ErrInvalidCredentials = &Error{Status: http.StatusUnauthorized, Detail: msgInvalidCredentials}

// ErrInvalidToken 是 token 不存在、已過期或格式不正確（401）。三種情況不區分。
var ErrInvalidToken = &Error{Status: http.StatusUnauthorized, Detail: msgInvalidToken}

func failed(detail string) *Error { return &Error{Status: http.StatusUnauthorized, Detail: detail} }

// Authenticator 是一種憑證的驗證器。
//
// 沒有這種憑證時回傳 (nil, nil)；驗證成功時回傳 Identity；憑證錯誤時回傳 *Error。
// 其他錯誤（例如資料庫無法連線）原樣回傳，由呼叫端回應 500。
type Authenticator interface {
	Authenticate(r *http.Request) (*Identity, error)
}

// Chain 依序嘗試驗證器，回傳第一個有結果（成功或錯誤）的驗證器的結果；
// 都沒有憑證時回傳 (nil, nil)。
type Chain []Authenticator

// Authenticate 實作 Authenticator。
func (c Chain) Authenticate(r *http.Request) (*Identity, error) {
	for _, a := range c {
		id, err := a.Authenticate(r)
		if id != nil || err != nil {
			return id, err
		}
	}
	return nil, nil
}

// State 是一個請求的驗證結果。Identity 與 Err 最多一個不是 nil；兩者都是 nil 表示匿名。
type State struct {
	Identity *Identity
	Err      *Error
}

// Result 把 Authenticate 的結果轉成 State；不是 *Error 的錯誤原樣回傳。
func Result(id *Identity, err error) (State, error) {
	if err == nil {
		return State{Identity: id}, nil
	}
	if ae, ok := errors.AsType[*Error](err); ok {
		return State{Err: ae}, nil
	}
	return State{}, err
}

type stateKey struct{}

// NewContext 回傳帶有驗證結果的 context。
func NewContext(ctx context.Context, s State) context.Context {
	return context.WithValue(ctx, stateKey{}, s)
}

// FromContext 回傳 context 中的驗證結果；沒有經過驗證時視為匿名。
func FromContext(ctx context.Context) State {
	s, _ := ctx.Value(stateKey{}).(State)
	return s
}
