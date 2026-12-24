package identity

import (
	"net/netip"
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

// 依 Django 4.2（AWX 使用的版本，BSD-3-Clause）的 EmailValidator（django/core/validators.py）的規則檢查
// email（#31），正規表示式依它改寫，不是 RFC 5322 的完整語法（net/mail 接受 a@foo 這類沒有 TLD 的網域）。
var (
	// emailDotAtom 是一般的 local part（dot-atom），不分大小寫。
	emailDotAtom = regexp.MustCompile("(?i)^[-!#$%&'*+/=?^_`{}|~0-9a-z]+(\\.[-!#$%&'*+/=?^_`{}|~0-9a-z]+)*$")
	// emailQuoted 是以雙引號包起來的 local part：可以有反斜線跳脫，不能有未跳脫的引號、反斜線與 CR、LF。
	emailQuoted = regexp.MustCompile(`^"([\x01-\x08\x0b\x0c\x0e-\x1f!#-\[\]-\x7f]|\\[\x01-\x09\x0b\x0c\x0e-\x7f])*"$`)
	// emailDomainLabels 是最後一個 label 之前的部分：每個 label 1 到 63 個字元，不以 - 開頭或結尾。
	emailDomainLabels = regexp.MustCompile(`(?i)^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+$`)
	// emailTLD 是最後一個 label：2 到 63 個字元，不以 - 結尾（Django 以 lookbehind 表示）。
	emailTLD = regexp.MustCompile(`(?i)^[a-z0-9-]{2,63}$`)
	// emailLiteral 是以方括號包起來的 IP 位址。
	emailLiteral = regexp.MustCompile(`(?i)^\[([a-f0-9:.]+)\]$`)
)

// maxEmailLength 是 EmailValidator 接受的長度上限（RFC 3696，以字元計算）；欄位的上限（maxEmail）另外檢查。
const maxEmailLength = 320

// validEmail 回傳 s 是否通過 Django 的 EmailValidator：
//   - local part 是 dot-atom 或以雙引號包起來的字串（ASCII；不分大小寫的比對讓 ſ、K 也符合，與 Python 相同）。
//   - 網域要有 TLD（最後一個 label 至少 2 個字元），只有 localhost 例外（大小寫相符）。
//   - 網域可以是方括號包起來的 IPv4 或 IPv6 位址（不接受 IPv6: 前綴）。
//   - 國際化網域依 UTS 46 的 transitional 處理（最接近 Python 的 IDNA 2003）轉成 punycode 後再檢查一次。
func validEmail(s string) bool {
	if s == "" || utf8.RuneCountInString(s) > maxEmailLength {
		return false
	}
	i := strings.LastIndexByte(s, '@')
	if i < 0 {
		return false
	}
	user, domain := s[:i], s[i+1:]
	if !emailDotAtom.MatchString(user) && !emailQuoted.MatchString(user) {
		return false
	}
	if domain == "localhost" || validEmailDomain(domain) {
		return true
	}
	ascii, err := emailIDNA.ToASCII(domain)
	return err == nil && ascii != domain && validEmailDomain(ascii)
}

// emailIDNA 轉換國際化網域：對應 Python 的 idna codec（IDNA 2003），例如 。 視為點、拒絕 NBSP。
var emailIDNA = idna.New(idna.MapForLookup(), idna.Transitional(true))

// validEmailDomain 對應 EmailValidator.validate_domain_part。
func validEmailDomain(domain string) bool {
	if i := strings.LastIndexByte(domain, '.'); i > 0 {
		labels, tld := domain[:i+1], domain[i+1:]
		if emailDomainLabels.MatchString(labels) && emailTLD.MatchString(tld) && !strings.HasSuffix(tld, "-") {
			return true
		}
	}
	m := emailLiteral.FindStringSubmatch(domain)
	if m == nil {
		return false
	}
	_, err := netip.ParseAddr(m[1])
	return err == nil
}
