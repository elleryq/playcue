package resource

import (
	"net/url"
	"strings"

	"github.com/elleryq/playcue/internal/query"
)

// Named URL 的格式與 AWX 相同（awx/main/utils/named_url_graph.py）：
// 每個節點的欄位以 + 連接，節點之間以 ++ 連接，例如 team 為 <name>++<organization.name>。
// 值中的 + 寫成 [+]，;/?:@=&[] 以百分比編碼。
const (
	namedURLSep      = "++"
	namedURLInnerSep = "+"
)

// namedURLConds 把 named URL 轉成查詢條件。format 是每一段的欄位路徑。
// 格式不符時回傳 ok 為 false（回應 404）。
//
// 與 AWX 相同，關聯不存在的段落是空字串（例如沒有組織的 team 為 "name++"），
// 這一段不加條件。
//
// 限制：格式是扁平的段落清單，無法表示 AWX 中「巢狀節點為空時整棵子樹都略過」
// 的情況（例如 workflow node 的 workflow job template 為 null 時，其下的
// organization 段落也一併省略）。需要時再擴充格式。
func namedURLConds(s *query.Schema, format [][]string, key string) ([]query.Cond, bool) {
	key = strings.ReplaceAll(key, "[+]", "%2B")
	segments := strings.Split(key, namedURLSep)
	if len(segments) != len(format) {
		return nil, false
	}
	var conds []query.Cond
	for i, fields := range format {
		seg := segments[i]
		if seg == "" {
			if i == 0 {
				return nil, false
			}
			continue
		}
		parts := strings.Split(seg, namedURLInnerSep)
		if len(parts) != len(fields) {
			return nil, false
		}
		for j, field := range fields {
			// 值依欄位型別轉換；轉換失敗（例如整數欄位不是數字）時視為不存在。
			c, err := s.Filter(field, unquote(parts[j]))
			if err != nil {
				return nil, false
			}
			conds = append(conds, c)
		}
	}
	return conds, true
}

// unquote 對應 Python 的 urllib.parse.unquote：解碼合法的 %XX，其餘原樣保留。
// 路徑在進到 handler 前已經解碼過一次，這裡處理的是 [+] 換成的 %2B，
// 以及值本身含有 % 的情況（例如 "100%" 不是合法的編碼，原樣保留）。
func unquote(s string) string {
	if v, err := url.PathUnescape(s); err == nil {
		return v
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]) {
			v, _ := url.PathUnescape(s[i : i+3])
			b.WriteString(v)
			i += 2
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

// namedURLEscaper 對應 GraphNode._encode_uri：保留字元以百分比編碼，+ 寫成 [+]。
var namedURLEscaper = strings.NewReplacer(
	";", "%3B", "/", "%2F", "?", "%3F", ":", "%3A", "@", "%40", "=", "%3D",
	"&", "%26", "[", "%5B", "]", "%5D", "+", "[+]",
)

// NamedURL 產生物件的 named URL，給 Render 放在 related.named_url。
// segments 的每一段是該節點的欄位值；關聯不存在時傳入 nil，該段為空字串。
// 例如 NamedURL([]string{"ops"}, []string{"Default"}) 為 "ops++Default"。
func NamedURL(segments ...[]string) string {
	out := make([]string, len(segments))
	for i, seg := range segments {
		vals := make([]string, len(seg))
		for j, v := range seg {
			vals[j] = namedURLEscaper.Replace(v)
		}
		out[i] = strings.Join(vals, namedURLInnerSep)
	}
	return strings.Join(out, namedURLSep)
}
