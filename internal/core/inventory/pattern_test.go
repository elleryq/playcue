package inventory_test

import (
	"testing"

	"github.com/elleryq/playcue/internal/core/inventory"
)

func TestPatternReadsFile(t *testing.T) {
	for limit, want := range map[string]bool{
		"": false, "web": false, "web,db[0:2]:&prod:!old": false, "user@web": false, "~web@.*": false,
		"@/etc/passwd": true, " @f": true, "web,@f": true, "web, @f": true, "web:@f": true, "web @f": true, "web\x1c@f": true,
		"web\u00a0@f": true, "x]@f": true, "fe80::1%a:@f": true,
	} {
		if got := inventory.PatternReadsFile(limit); got != want {
			t.Errorf("%q = %v, want %v", limit, got, want)
		}
	}
}
