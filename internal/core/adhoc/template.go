package adhoc

import (
	"regexp"
	"strconv"
	"strings"
)

// escapes 是 ansible 在 JSON 與 key=value 的參數中解開的跳脫字元，其中可能是大括號或百分號的。
var escapes = regexp.MustCompile(`\\+(?:U([0-9a-fA-F]{8})|u([0-9a-fA-F]{4})|x([0-9a-fA-F]{2})|N\{([^}]*)\})`)

// hasTemplate 回報 module_args 會不會被 ansible 當作 Jinja2 範本執行。範本在 execution environment 中執行，可以讀出注入的
// credential。跳脫字元是在 ansible 檢查範本之前解開的，所以解開之後再檢查一次；不計算反斜線的數量，寧可多拒絕。
//
// 只看開頭的分隔字元，原因同 jobrun 的 hasJinja。{# #} 是註解，不會執行內容。
func hasTemplate(args string) bool {
	for {
		if strings.Contains(args, "{{") || strings.Contains(args, "{%") {
			return true
		}
		next := escapes.ReplaceAllStringFunc(args, unescape)
		if next == args {
			return false
		}
		args = next // 每次都會變短，所以一定會結束
	}
}

func unescape(s string) string {
	m := escapes.FindStringSubmatch(s)
	if name := strings.ToUpper(m[4]); name != "" {
		switch {
		case strings.Contains(name, "CURLY"):
			return "{"
		case strings.Contains(name, "PERCENT"):
			return "%"
		}
		return "?"
	}
	n, err := strconv.ParseUint(m[1]+m[2]+m[3], 16, 32)
	if err != nil || n > 0x10ffff {
		return "?"
	}
	return string(rune(n))
}
