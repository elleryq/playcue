package auth

import (
	"log/slog"
	"net/http"

	"github.com/elleryq/playcue/internal/settings"
)

// CSRF 以 http.CrossOriginProtection 檢查 session 的寫入請求，另外信任執行期設定 CSRF_TRUSTED_ORIGINS 中
// 的來源（AWX 的同名設定，給改寫 Host 的反向代理使用，ADR 0040）。設定在每個寫入請求讀取，修改後
// 所有副本立即生效。
type CSRF struct {
	Settings *settings.Store
	Logger   *slog.Logger
}

// Check 在請求不通過時回傳 ErrCSRF；讀取設定失敗等其他錯誤原樣回傳（500）。安全的方法（GET、HEAD、
// OPTIONS）不檢查，也不讀取設定。
func (c *CSRF) Check(r *http.Request) error {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return nil
	}
	origins, err := c.Settings.StringList(r.Context(), settings.CSRFTrustedOrigins)
	if err != nil {
		return err
	}
	p := http.NewCrossOriginProtection()
	for _, origin := range origins {
		// 寫入時已經檢查（settings 的 checkTrustedOrigins）；之後的版本放寬格式時，舊版略過不認得的值。
		if err := p.AddTrustedOrigin(origin); err != nil && c.Logger != nil {
			c.Logger.WarnContext(r.Context(), "ignoring invalid CSRF trusted origin", "origin", origin, "error", err)
		}
	}
	if p.Check(r) != nil {
		return ErrCSRF
	}
	return nil
}
