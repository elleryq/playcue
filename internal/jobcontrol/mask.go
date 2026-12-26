package jobcontrol

import (
	"regexp"
	"slices"
	"strings"
)

// masked 取代機密的值，同 AWX。
const masked = "**********"

var (
	// 名稱含有這些字的環境變數視為機密，同 AWX 的 build_safe_env。
	secretName = regexp.MustCompile(`(?i)API|TOKEN|KEY|SECRET|PASS`)
	// 網址中的密碼。AWX 只檢查整個值是一個網址的情況，這裡也遮蔽出現在中間的。
	urlPassword = regexp.MustCompile(`(://[^:/?#\s]*:)[^/?#\s]*@`)
)

// masker 遮蔽一個工作的機密。
type masker struct{ r *strings.Replacer }

func newMasker(secrets []string) masker {
	// 較長的先比對，避免其中一個是另一個的開頭時留下後半段。
	s := slices.Clone(secrets)
	slices.SortFunc(s, func(a, b string) int { return len(b) - len(a) })
	var pairs []string
	add := func(v string) {
		if strings.TrimSpace(v) != "" {
			pairs = append(pairs, v, masked)
		}
	}
	for _, v := range s {
		add(v)
		// 多行的機密（私鑰）可能只出現其中一行，或換行被改寫。
		if strings.Contains(v, "\n") {
			for line := range strings.Lines(v) {
				if line = strings.TrimSpace(line); len(line) >= 16 {
					add(line)
				}
			}
		}
	}
	return masker{strings.NewReplacer(pairs...)}
}

func (m masker) text(s string) string {
	return urlPassword.ReplaceAllString(m.r.Replace(s), "${1}"+masked+"@")
}

func (m masker) args(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = m.text(a)
	}
	return out
}

func (m masker) env(env map[string]string) map[string]string {
	out := make(map[string]string, len(env))
	for k, v := range env {
		if v != "" && hiddenName(k) {
			v = masked
		}
		out[k] = m.text(v)
	}
	return out
}

func hiddenName(name string) bool {
	if name == "AWS_ACCESS_KEY_ID" {
		return false
	}
	if strings.HasPrefix(name, "ANSIBLE_") && !strings.HasPrefix(name, "ANSIBLE_NET") && !strings.HasPrefix(name, "ANSIBLE_GALAXY_SERVER") {
		return false // ansible 的設定，例如 ANSIBLE_HOST_KEY_CHECKING
	}
	return secretName.MatchString(name)
}
