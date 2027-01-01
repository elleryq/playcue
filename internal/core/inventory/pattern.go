package inventory

import (
	"strings"
	"unicode"
)

// PatternReadsFile 回報 host pattern（工作的 limit）中有沒有以 @ 開頭的。ansible 會讀取它指的檔案，並在找不到 host 時印出
// 內容，只能啟動工作的人可以藉此取得注入的 credential。ansible 切開 pattern 的規則不只一種，所以 @ 之前是任何可能的分隔
// 字元時都算。
func PatternReadsFile(pattern string) bool {
	prev := ','
	for _, r := range pattern {
		if r == '@' && (strings.ContainsRune(",:[]", prev) || unicode.IsSpace(prev) || unicode.IsControl(prev)) {
			return true
		}
		prev = r
	}
	return false
}
