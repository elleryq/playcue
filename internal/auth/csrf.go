package auth

import (
	"log/slog"
	"net/http"
	"sync"

	"github.com/elleryq/playcue/internal/settings"
)

// CSRF 以 http.CrossOriginProtection 檢查 session 的寫入請求，另外信任執行期設定 CSRF_TRUSTED_ORIGINS 中
// 的來源（AWX 的同名設定，ADR 0040）。信任的來源可以送出帶 cookie 的跨來源寫入請求：瀏覽器送出
// Sec-Fetch-Site: same-origin 時本來就通過，設定影響的是 same-site、cross-site 的請求與沒有
// Sec-Fetch-Site 但帶 Origin 的客戶端。
type CSRF struct {
	Settings *settings.Store
	Logger   *slog.Logger

	mu     sync.Mutex
	warned map[string]bool // 已經記過 warning 的不合格來源
}

// base 是沒有信任來源的檢查；設定只會增加例外，通過它的請求不必讀取設定。
var base = http.NewCrossOriginProtection()

// Check 在請求不通過時回傳 ErrCSRF；讀取設定失敗等其他錯誤原樣回傳（500）。
func (c *CSRF) Check(r *http.Request) error {
	if base.Check(r) == nil {
		return nil
	}
	origins, err := c.Settings.StringList(r.Context(), settings.CSRFTrustedOrigins)
	if err != nil {
		return err
	}
	p := http.NewCrossOriginProtection()
	for _, origin := range origins {
		// 寫入時已經檢查（settings 的 checkTrustedOrigins）；之後的版本放寬格式時，舊版略過不認得的值。
		if err := p.AddTrustedOrigin(origin); err != nil {
			c.warn(r, origin, err)
		}
	}
	if p.Check(r) != nil {
		return ErrCSRF
	}
	return nil
}

// warn 對每個不合格的來源只記一次 warning（每個請求都會讀取設定）。
func (c *CSRF) warn(r *http.Request, origin string, err error) {
	if c.Logger == nil {
		return
	}
	c.mu.Lock()
	seen := c.warned[origin]
	if !seen {
		if c.warned == nil {
			c.warned = map[string]bool{}
		}
		c.warned[origin] = true
	}
	c.mu.Unlock()
	if !seen {
		c.Logger.WarnContext(r.Context(), "ignoring invalid CSRF trusted origin", "origin", origin, "error", err)
	}
}
