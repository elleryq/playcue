package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/elleryq/playcue/internal/settings"
	"github.com/elleryq/playcue/internal/store/storetest/migrated"
)

func newTestHandler(t *testing.T, withDB bool) http.Handler {
	t.Helper()
	logger := slog.New(slog.DiscardHandler)
	o := Options{Version: "1.2.3", Node: "node-1", Logger: logger}
	if withDB {
		pool := migrated.NewPool(t)
		o.Settings = settings.NewStore(settings.NewDefaultRegistry(), pool, nil, logger)
	}
	return NewHandler(o)
}

func do(t *testing.T, h http.Handler, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), method, path, nil))
	return rec
}

func TestPing(t *testing.T) {
	h := newTestHandler(t, true)
	for _, path := range []string{"/api/v2/ping/", "/api/controller/v2/ping/"} {
		t.Run(path, func(t *testing.T) {
			rec := do(t, h, http.MethodGet, path)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q", ct)
			}
			// 欄位順序與 AWX 相同。
			body := rec.Body.String()
			keys := []string{`"ha"`, `"version"`, `"active_node"`, `"install_uuid"`, `"instances"`, `"instance_groups"`}
			last := -1
			for _, k := range keys {
				i := strings.Index(body, k)
				if i <= last {
					t.Fatalf("key %s missing or out of order in %s", k, body)
				}
				last = i
			}

			var got struct {
				HA             bool   `json:"ha"`
				Version        string `json:"version"`
				ActiveNode     string `json:"active_node"`
				InstallUUID    string `json:"install_uuid"`
				Instances      []any  `json:"instances"`
				InstanceGroups []any  `json:"instance_groups"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.HA || got.Version != "1.2.3" || got.ActiveNode != "node-1" {
				t.Errorf("got %+v", got)
			}
			if !regexp.MustCompile(`^[0-9a-f-]{36}$`).MatchString(got.InstallUUID) {
				t.Errorf("install_uuid = %q", got.InstallUUID)
			}
			if got.Instances == nil || got.InstanceGroups == nil {
				t.Errorf("instances and instance_groups must be [] not null: %s", body)
			}
		})
	}
}

// INSTALL_UUID 在同一個安裝中固定不變。
func TestPingInstallUUIDIsStable(t *testing.T) {
	h := newTestHandler(t, true)
	uuid := func() string {
		var v struct {
			InstallUUID string `json:"install_uuid"`
		}
		_ = json.Unmarshal(do(t, h, http.MethodGet, "/api/v2/ping/").Body.Bytes(), &v)
		return v.InstallUUID
	}
	if a, b := uuid(), uuid(); a == "" || a != b {
		t.Errorf("install_uuid changed: %q, %q", a, b)
	}
}

func TestPingHead(t *testing.T) {
	rec := do(t, newTestHandler(t, true), http.MethodHead, "/api/v2/ping/")
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d", rec.Code)
	}
}

func TestPingMethodNotAllowed(t *testing.T) {
	rec := do(t, newTestHandler(t, false), http.MethodPost, "/api/v2/ping/")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d", rec.Code)
	}
	if got := rec.Header().Get("Allow"); got != "GET, HEAD, OPTIONS" {
		t.Errorf("Allow = %q", got)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"detail":"Method \"POST\" not allowed."}` {
		t.Errorf("body = %s", got)
	}
}

// 與 Django 的 APPEND_SLASH 相同，少了結尾斜線時轉址。Django 用 301，
// ServeMux 用 307（會保留原本的方法）。
func TestPingRedirectsWithoutTrailingSlash(t *testing.T) {
	rec := do(t, newTestHandler(t, false), http.MethodGet, "/api/v2/ping")
	if rec.Code != http.StatusTemporaryRedirect || rec.Header().Get("Location") != "/api/v2/ping/" {
		t.Errorf("status = %d, Location = %q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestAPIHeaders(t *testing.T) {
	rec := do(t, newTestHandler(t, false), http.MethodPost, "/api/v2/ping/")
	if got := rec.Header().Get("X-API-Node"); got != "node-1" {
		t.Errorf("X-API-Node = %q", got)
	}
	if got := rec.Header().Get("X-API-Time"); !regexp.MustCompile(`^\d+\.\d{3}s$`).MatchString(got) {
		t.Errorf("X-API-Time = %q", got)
	}
	if got := rec.Header().Get("X-API-Product-Name"); got != "Playcue" {
		t.Errorf("X-API-Product-Name = %q", got)
	}
	// 有版本時 awx.awx 的每個模組都會警告（ADR 0054）。
	if got := rec.Header().Values("X-API-Product-Version"); got != nil {
		t.Errorf("X-API-Product-Version = %q", got)
	}
}

// handler 沒有寫出任何內容，或先 Flush 時，也要帶上 X-API-* header。
func TestAPIHeadersWithoutBodyOrFlush(t *testing.T) {
	tests := map[string]http.HandlerFunc{
		"empty": func(http.ResponseWriter, *http.Request) {},
		"flush": func(w http.ResponseWriter, _ *http.Request) {
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Errorf("flush: %v", err)
			}
		},
	}
	for name, h := range tests {
		t.Run(name, func(t *testing.T) {
			rec := do(t, withAPIHeaders("node-1", h), http.MethodGet, "/")
			if rec.Code != http.StatusOK || rec.Header().Get("X-API-Node") != "node-1" || rec.Header().Get("X-API-Time") == "" {
				t.Errorf("status = %d, headers = %v", rec.Code, rec.Header())
			}
		})
	}
}

func TestPingOptions(t *testing.T) {
	for _, path := range []string{"/api/v2/ping/", "/api/controller/v2/ping/"} {
		rec := do(t, newTestHandler(t, false), http.MethodOptions, path)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d", path, rec.Code)
		}
		if got := rec.Header().Get("Allow"); got != "GET, HEAD, OPTIONS" {
			t.Errorf("Allow = %q", got)
		}
		want := `{"name":"Ping","description":"Return basic information about this instance. No authentication is required.","renders":["application/json"],"parses":["application/json"]}`
		if got := rec.Body.String(); got != want {
			t.Errorf("body = %s", got)
		}
	}
}

// 與 DRF 相同，成功的回應也帶 Allow。
func TestPingAllowHeader(t *testing.T) {
	rec := do(t, newTestHandler(t, true), http.MethodGet, "/api/v2/ping/")
	if got := rec.Header().Get("Allow"); got != "GET, HEAD, OPTIONS" {
		t.Errorf("Allow = %q", got)
	}
}

func TestNotFound(t *testing.T) {
	h := newTestHandler(t, false)
	for _, path := range []string{"/api/v2/nope/", "/api/controller/v2/ping/extra/", "/api/v3/", "/api/"} {
		rec := do(t, h, http.MethodGet, path)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: status = %d", path, rec.Code)
			continue
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("%s: Content-Type = %q", path, ct)
		}
		if got := rec.Body.String(); got != `{"detail":"The requested resource could not be found."}` {
			t.Errorf("%s: body = %s", path, got)
		}
		if rec.Header().Get("Allow") != "" {
			t.Errorf("%s: unexpected Allow header", path)
		}
		if rec.Header().Get("X-API-Node") != "node-1" {
			t.Errorf("%s: missing X-API-Node", path)
		}
	}
	// /api/ 以外的路徑維持 ServeMux 的預設行為（AWX 回 HTML 頁面）。
	if rec := do(t, h, http.MethodGet, "/nope"); rec.Code != http.StatusNotFound || rec.Header().Get("Content-Type") == "application/json" {
		t.Errorf("/nope: status = %d, Content-Type = %q", rec.Code, rec.Header().Get("Content-Type"))
	}
}
