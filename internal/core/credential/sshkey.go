package credential

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

var (
	pemBegin = regexp.MustCompile(`^-{4,} *BEGIN ([A-Z0-9 ]+?) *-{4,}`)
	// pemHeader 是 PEM 內容開頭的標頭，例如 Proc-Type: 4,ENCRYPTED。
	pemHeader = regexp.MustCompile(`^[A-Za-z0-9-]+:`)
	// opensshPlain 是沒有加密的 OpenSSH 私鑰的開頭：識別字串，以及長度為 4 的 ciphername "none"。
	opensshPlain = []byte("openssh-key-v1\x00\x00\x00\x00\x04none")
)

const privateKey = "PRIVATE KEY"

// parseSSHKey 檢查 s 是一到多個 PEM 物件，至少有一把私鑰，可以附上憑證；encrypted 表示其中有加密的私鑰。
// 接受的內容同 AWX 的 validate_ssh_private_key。錯誤訊息不包含 s 的內容。
func parseSSHKey(s string) (encrypted bool, err error) {
	keys := 0
	for s = strings.TrimSpace(s); s != ""; s = strings.TrimSpace(s) {
		m := pemBegin.FindStringSubmatch(s)
		if m == nil {
			return false, errors.New("Invalid certificate or key") //nolint:staticcheck // 訊息沿用 AWX
		}
		kind := m[1]
		end := regexp.MustCompile(`-{4,} *END ` + regexp.QuoteMeta(kind) + ` *-{4,}`).FindStringIndex(s[len(m[0]):])
		if end == nil {
			return false, errors.New("Invalid certificate or key") //nolint:staticcheck // 訊息沿用 AWX
		}
		body := s[len(m[0]):][:end[0]]
		s = s[len(m[0])+end[1]:]

		data, headers, ok := decodePEMBody(body)
		algorithm, isKey := strings.CutSuffix(kind, privateKey)
		switch {
		case !isKey && kind != "CERTIFICATE":
			return false, fmt.Errorf("Unsupported PEM object type: %q", kind) //nolint:staticcheck // 訊息沿用 AWX
		case isKey && !slices.Contains([]string{"", "RSA", "DSA", "EC", "OPENSSH", "ENCRYPTED"}, strings.TrimSpace(algorithm)):
			return false, fmt.Errorf("Invalid private key: unsupported type %q", strings.TrimSpace(algorithm)) //nolint:staticcheck // 訊息沿用 AWX
		case !ok:
			return false, errors.New("Invalid base64-encoded data") //nolint:staticcheck // 訊息沿用 AWX
		case !isKey:
			continue
		}
		keys++
		switch strings.TrimSpace(algorithm) {
		case "OPENSSH":
			encrypted = encrypted || !bytes.HasPrefix(data, opensshPlain)
		case "ENCRYPTED":
			encrypted = true
		default:
			encrypted = encrypted || strings.Contains(headers, "ENCRYPTED")
		}
	}
	if keys == 0 {
		return false, errors.New("At least one private key is required.") //nolint:staticcheck // 訊息沿用 AWX
	}
	return encrypted, nil
}

// decodePEMBody 分開標頭與 base64 的內容；內容不是 base64 或是空的時 ok 為 false。
func decodePEMBody(body string) (data []byte, headers string, ok bool) {
	var h, b strings.Builder
	continued := false
	for line := range strings.Lines(body) {
		line = strings.TrimSpace(line)
		if continued || pemHeader.MatchString(line) {
			h.WriteString(line + "\n")
			continued = strings.HasSuffix(line, `\`)
			continue
		}
		b.WriteString(line)
	}
	data, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(b.String(), "="))
	return data, h.String(), err == nil && len(data) > 0
}
