// Package tztest 確認 API 輸出的時間不依主機的時區，一律是以 Z 結尾的 UTC（#75）。
//
// TestMain 修改 time.Local，所以放在獨立的套件，不影響其他測試。
package tztest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/elleryq/playcue/internal/api/apitest"
	"github.com/elleryq/playcue/internal/core/rbac"
)

func TestMain(m *testing.M) {
	// 其他 goroutine 開始之前修改，避免 data race。
	time.Local = time.FixedZone("UTC+8", 8*60*60)
	os.Exit(m.Run())
}

var timestamp = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}`)

// timestamps 回傳 v 中所有看起來是時間的字串。
func timestamps(v any) []string {
	switch v := v.(type) {
	case string:
		if timestamp.MatchString(v) {
			return []string{v}
		}
	case []any:
		var out []string
		for _, x := range v {
			out = append(out, timestamps(x)...)
		}
		return out
	case map[string]any:
		var out []string
		for _, x := range v {
			out = append(out, timestamps(x)...)
		}
		return out
	}
	return nil
}

func TestTimesAreUTC(t *testing.T) {
	e := apitest.New(t)
	team := e.Team("t", e.OrgA)
	e.Assign(rbac.TeamMember, e.MemberA, &team.ID)
	// 以 session 登入，讓 last_login 不是 null。
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/login/",
		strings.NewReader(url.Values{"username": {e.Super.Username}, "password": {apitest.Password}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	login := httptest.NewRecorder()
	e.H.ServeHTTP(login, req)
	if login.Code != http.StatusFound {
		t.Fatalf("login = %d %s", login.Code, login.Body)
	}

	for _, c := range []struct {
		prefix  string
		gateway bool
		paths   []string
	}{
		{"/api/v2/", false, []string{"users/", "organizations/", "teams/", "tokens/", "activity_stream/",
			"role_definitions/", "role_user_assignments/", "me/"}},
		{"/api/gateway/v1/", true, []string{"users/", "organizations/", "teams/", "tokens/", "activitystream/",
			"role_definitions/", "role_user_assignments/", "me/"}},
	} {
		t.Run(strings.Trim(c.prefix, "/"), func(t *testing.T) {
			rec := e.Do(&e.Super, http.MethodPost, c.prefix+"tokens/", map[string]any{"scope": "read"})
			created := apitest.Want(t, rec, http.StatusCreated)
			got := timestamps(created)
			// 以 token 送一次請求，讓 last_used 不是 null。
			apitest.Want(t, e.Do(nil, http.MethodGet, c.prefix+"me/", nil,
				"Authorization: Bearer "+created["token"].(string)), http.StatusOK)
			for _, p := range c.paths {
				rec := e.Do(&e.Super, http.MethodGet, c.prefix+p, nil)
				var body any
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
					t.Fatalf("GET %s = %d %s", p, rec.Code, rec.Body)
				}
				ts := timestamps(body)
				if len(ts) == 0 {
					t.Errorf("GET %s: no timestamps", p)
				}
				got = append(got, ts...)
			}
			// 可以為 null 的時間要有值，才確實檢查到（controller 的 token 沒有 last_used，同 AWX）。
			nullable := map[string]string{"users/?username=super": `"last_login":"`}
			if c.gateway {
				nullable["tokens/"] = `"last_used":"`
			}
			for p, field := range nullable {
				if rec := e.Do(&e.Super, http.MethodGet, c.prefix+p, nil); !strings.Contains(rec.Body.String(), field) {
					t.Errorf("GET %s: %s is null or missing: %s", p, field, rec.Body)
				}
			}
			for _, ts := range got {
				if !strings.HasSuffix(ts, "Z") {
					t.Errorf("timestamp %q is not UTC", ts)
				}
			}
		})
	}
}
