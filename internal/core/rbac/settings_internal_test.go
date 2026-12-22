package rbac

import (
	"testing"

	"github.com/elleryq/playcue/internal/settings"
)

// 每個 policySetting 都有 key，而且是 bool 的內建設定（#50）。
func TestPolicySettingKeys(t *testing.T) {
	reg := settings.NewDefaultRegistry()
	for i, key := range policySettingKeys {
		if key == "" {
			t.Errorf("policySetting %d has no key", i)
			continue
		}
		d, ok := reg.Lookup(key)
		if !ok || d.Type != settings.Bool {
			t.Errorf("%s: defined = %v, type = %v, want a bool setting", key, ok, d.Type)
		}
	}
}
