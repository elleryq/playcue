package adhoc

import "testing"

func TestHasTemplate(t *testing.T) {
	for args, want := range map[string]bool{
		"": false, "uptime": false, `awk '{print $1}'`: false, `{"cmd": "echo {}"}`: false, `a\x41 \u0041 \N{DIGIT ONE} \Uffffffff`: false,
		"echo {{ x }}": true, "{% if x %}": true, "{{": true,
		`msg=\x7b\x7b x }}`: true, `{"cmd": "\u007b{ x }}"}`: true, `{"cmd": "{\u0025 x %}"}`: true, `\U0000007b\x7b`: true,
		`\N{LEFT CURLY BRACKET}\N{left curly bracket} x`: true, `{\N{PERCENT SIGN}`: true,
		// 解開之後又出現跳脫字元。
		`\\x7b\\x7b`: true, `\u005cx7b\u005cx7b`: true,
	} {
		if got := hasTemplate(args); got != want {
			t.Errorf("hasTemplate(%q) = %v, want %v", args, got, want)
		}
	}
}
