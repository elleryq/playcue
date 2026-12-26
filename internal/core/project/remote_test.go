package project

import (
	"fmt"
	"strings"
	"testing"
)

func TestParseRemote(t *testing.T) {
	for raw, want := range map[string]string{
		"https://example.com/a/b.git":       "https://example.com/a/b.git https://example.com:443  ",
		"https://u:p%40@example.com:8443/b": "https://example.com:8443/b https://example.com:8443 u p@",
		"HTTP://Example.com/b#x":            "http://Example.com/b http://example.com:80  ",
		"ssh://git@example.com:2222/a.git":  "ssh://git@example.com:2222/a.git ssh://example.com:2222 git ",
		"ssh://git:secret@[fd00::1]/a.git":  "ssh://git@[fd00::1]/a.git ssh://[fd00::1]:22 git secret",
		"git@example.com:a/b.git":           "git@example.com:a/b.git ssh://example.com:22 git ",
		"example.com:~/b.git":               "example.com:~/b.git ssh://example.com:22  ",
		" git://example.com/b ":             "git://example.com/b git://example.com:9418  ", //nolint:gocritic // mapKey：前後的空白是要測試的內容
	} {
		r, err := parseRemote(raw)
		if got := fmt.Sprintf("%s %s %s %s", r.url, r.origin, r.user, r.password); err != nil || got != want {
			t.Errorf("%s = %q, %v, want %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{
		"", "/srv/repo", "./repo", "../a:b", "repo", "file:///srv/repo", "FILE:///srv/repo", "ftp://example.com/a", "git+ssh://example.com/a",
		"https:///a", "https://u:hunter2@exa mple.com/", "https://u:hunter2@example.com:port/", "a@b@c:d", "[fd00::1]:a", "ext::sh -c id", "ext::id", "git@ext::id", "git:hunter2@127.0.0.1:1:a/b.git", "x:", "a\nb:c",
	} {
		if err := CheckURL(raw); err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%q: err = %v", raw, err)
		}
	}
}

func TestSubmoduleURL(t *testing.T) {
	for _, c := range [][3]string{
		{"https://u:p@example.com/a/b.git", "../c.git", "https://example.com/a/c.git"},
		{"https://example.com/a/b.git/", "../../x/c.git", "https://example.com/x/c.git"},
		{"https://example.com/a/b.git", "./c", "https://example.com/a/b.git/c"},
		{"git@example.com:a/b.git", "../c.git", "git@example.com:a/c.git"},
		{"git@example.com:b.git", "../c.git", "git@example.com:c.git"},
		{"ssh://git@example.com:22/a/b", "../c", "ssh://git@example.com:22/a/c"},
		{"https://example.com/a/b.git", "https://other.example/c", "https://other.example/c"},
		{"https://example.com/b.git", "../../evil.example/c", ""}, // 不能取代主機
		{"https://example.com/b.git", "/srv/repo", ""},
		{"https://example.com/b.git", "file:///srv/repo", ""},
	} {
		r, err := parseRemote(c[0])
		if err != nil {
			t.Fatal(err)
		}
		sub, err := r.submodule(c[1])
		if sub.url != c[2] || (err != nil) != (c[2] == "") {
			t.Errorf("%s + %s = %q, %v, want %q", c[0], c[1], sub.url, err, c[2])
		}
	}
}

func TestAuthHidden(t *testing.T) {
	a := Auth{Username: "u", Password: "hunter2", SSHKey: "hunter2"}
	if s := fmt.Sprintf("%v %+v %#v %s", a, a, a, a.LogValue()); strings.Contains(s, "hunter2") {
		t.Errorf("auth is printed: %s", s)
	}
}
