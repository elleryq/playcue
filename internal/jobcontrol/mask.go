package jobcontrol

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/elleryq/playcue/internal/core/job"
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
	var values []string
	add := func(v string) {
		if strings.TrimSpace(v) != "" {
			values = append(append(values, v), jsonForms(v)...)
		}
	}
	for _, v := range secrets {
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
	// 較長的先比對，避免其中一個是另一個的開頭時留下後半段。
	slices.SortFunc(values, func(a, b string) int { return len(b) - len(a) })
	pairs := make([]string, 0, 2*len(values))
	for _, v := range values {
		pairs = append(pairs, v, masked)
	}
	return masker{strings.NewReplacer(pairs...)}
}

// jsonForms 是 v 在 JSON 字串中的寫法（例如 -e 的變數）：Go 的兩種，以及 Python 預設把非 ASCII 字元跳脫的。
func jsonForms(v string) []string {
	var plain strings.Builder
	enc := json.NewEncoder(&plain)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) != nil {
		return nil // 字串不會失敗
	}
	html, _ := json.Marshal(v)
	unquote := func(s string) string { return strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(s), `"`), `"`) }
	raw := unquote(plain.String())
	var ascii strings.Builder
	for _, c := range raw {
		if c < 0x7f {
			ascii.WriteRune(c)
			continue
		}
		for _, u := range utf16.Encode([]rune{c}) {
			fmt.Fprintf(&ascii, `\u%04x`, u)
		}
	}
	return []string{raw, unquote(string(html)), ascii.String()}
}

// text 先移除寫入資料庫時會移除的內容，再遮蔽：否則夾著 NUL 的機密不會被認出，寫入時卻還原成明文。
func (m masker) text(s string) string {
	return urlPassword.ReplaceAllString(m.r.Replace(job.Clean(s)), "${1}"+masked+"@")
}

// event 遮蔽事件的內容，但保留判斷結果所需的部分，機密剛好是 changed 這類字時結果才不會錯誤：固定的 key、布林值、
// 各 host 的次數，以及 inventory 中的 host（hosts）的名稱。型別或名稱不符合的照常遮蔽。
func (m masker) event(data map[string]any, hosts map[string]int64) map[string]any {
	host := func(name string) string {
		if _, ok := hosts[name]; ok {
			return name
		}
		return m.text(name)
	}
	out := make(map[string]any, len(data))
	for k, v := range data {
		switch k {
		case "host":
			if name, ok := v.(string); ok {
				out[k] = host(name)
			} else {
				out[k] = m.value(v)
			}
		case "ignore_errors":
			out[k] = m.value(v) // 布林值不受影響
		case "changed", "dark", "failures", "ignored", "ok", "processed", "rescued", "skipped":
			counts, ok := v.(map[string]any)
			if !ok {
				out[k] = m.value(v)
				continue
			}
			safe := make(map[string]any, len(counts))
			for name, n := range counts {
				safe[host(name)] = m.value(n) // 很短的數字不遮蔽
			}
			out[k] = safe
		case "res":
			res, ok := v.(map[string]any)
			if !ok {
				out[k] = m.value(v)
				continue
			}
			safe, _ := m.value(res).(map[string]any)
			for _, key := range []string{"changed", "failed"} {
				if b, ok := res[key].(bool); ok {
					safe[key] = b
				}
			}
			out[k] = safe
		default:
			out[m.text(k)] = m.value(v)
		}
	}
	return out
}

// value 遮蔽 JSON 的值 v（以 json.Number 解析），物件的 key 也包含在內。
func (m masker) value(v any) any {
	switch v := v.(type) {
	case string:
		return m.text(v)
	case json.Number:
		// 機密可能被解析成數字。很短的不遮蔽，以免破壞結果中的計數。
		if n := strings.TrimPrefix(v.String(), "-"); len(n) >= 4 && m.text(n) == masked {
			return masked
		}
		return v
	case []any:
		out := make([]any, len(v))
		for i, x := range v {
			out[i] = m.value(x)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, x := range v {
			out[m.text(k)] = m.value(x)
		}
		return out
	}
	return v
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
