package identity

import (
	"strings"
	"testing"
)

// 對照 Django 4.2 的 EmailValidator（#31）。
func TestValidEmail(t *testing.T) {
	long := strings.Repeat("a", 64) + "@" + strings.Repeat(strings.Repeat("b", 63)+".", 4) + "com" // 323 個字元
	for _, c := range []struct {
		email string
		want  bool
	}{
		{"a@example.com", true},
		{"A.B+c_d-e@Sub.Example.CO", true},
		{"!#$%&'*+/=?^_`{}|~@example.com", true},
		{`"a\ b"@example.com`, true},
		{`"a\"b"@example.com`, true},
		{"a@localhost", true},
		{"a@[127.0.0.1]", true},
		{"a@[::1]", true},
		{"a@bücher.de", true},
		{"a@xn--bcher-kva.de", true},
		{"a@a.b-c", true},

		{"", false},
		{"a", false},
		{"a@", false},
		{"@example.com", false},
		{"a@foo", false},       // 沒有 TLD
		{"a@LOCALHOST", false}, // 例外只有小寫的 localhost
		{"a@foo.c", false},     // TLD 至少 2 個字元
		{"a@foo.co-", false},   // TLD 不以 - 結尾
		{"a@-foo.com", false},
		{"a@foo-.com", false},
		{"a@example.com.", false},
		{"a@[1.2.3]", false},
		{"a@[IPv6:::1]", false},
		{"a@[300.1.1.1]", false},
		{"a..b@example.com", false},
		{".a@example.com", false},
		{"a b@example.com", false},
		{`"a"b"@example.com`, false},
		{`"a b"@example.com`, false}, // 引號中的空白也要跳脫
		{"ü@example.com", false},     // local part 只有 ASCII
		{"a@b@example.com", false},
		{"Alice <a@example.com>", false},
		{"a@example.com\n", false},
		{long, false},
	} {
		if got := validEmail(c.email); got != c.want {
			t.Errorf("validEmail(%q) = %v, want %v", c.email, got, c.want)
		}
	}
}

func TestNormalizeUsername(t *testing.T) {
	for in, want := range map[string]string{"ａｄｍｉｎ": "admin", "admin": "admin", "ﬁ": "fi", "王小明": "王小明", "Admin": "Admin"} {
		if got := NormalizeUsername(in); got != want {
			t.Errorf("NormalizeUsername(%q) = %q, want %q", in, got, want)
		}
	}
}
