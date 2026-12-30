package project

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"unicode"

	"github.com/elleryq/playcue/internal/core/credential"
)

// Auth 是取得原始碼的憑證，零值表示沒有。內容不可記錄。
type Auth struct {
	Username, Password string
	// SSHKey 是私鑰，SSHKeyPassphrase 是它的密碼（沒有加密時為空字串）。
	SSHKey, SSHKeyPassphrase string
}

// AuthFrom 取出 Source Control credential 的值；v 為 nil 時沒有憑證。
func AuthFrom(v *credential.Values) Auth {
	if v == nil {
		return Auth{}
	}
	return Auth{
		Username: v.Get("username"), Password: v.Get("password"),
		SSHKey: v.Get("ssh_key_data"), SSHKeyPassphrase: v.Get("ssh_key_unlock"),
	}
}

// String 不輸出內容。
func (Auth) String() string { return "project.Auth" }

// GoString 不輸出內容。
func (a Auth) GoString() string { return a.String() }

// LogValue 不輸出內容。
func (a Auth) LogValue() slog.Value { return slog.StringValue(a.String()) }

// remote 是檢查過的 git 網址。
type remote struct {
	// url 不含帳號密碼（ssh 的帳號除外），可以出現在錯誤訊息中。
	url string
	// scheme 是 http、https、ssh 或 git。
	scheme string
	// origin 是 scheme、主機與 port，用來判斷憑證可不可以用在另一個網址。
	origin string
	// hostPort 是 ssh 的主機與 port。
	hostPort string
	// user 與 password 是網址中的帳號密碼。
	user, password string
}

var defaultPorts = map[string]string{"http": "80", "https": "443", "ssh": "22", "git": "9418"}

// CheckURL 檢查 git 的網址：http、https、ssh、git，或 [user@]host:path。本機的路徑與 file:// 會讀取控制平面的
// 檔案，不支援。錯誤訊息不包含網址，其中可能有密碼。
func CheckURL(raw string) error {
	_, err := parseRemote(raw)
	return err
}

// DisplayURL 回傳可以顯示的網址，不含帳號密碼（ssh 的帳號除外）；不是合法的 git 網址時是空字串。
func DisplayURL(raw string) string {
	r, _ := parseRemote(raw)
	return r.url
}

func parseRemote(raw string) (remote, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return remote{}, errors.New("the git URL is empty")
	}
	if strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return remote{}, errors.New("invalid git URL: it contains spaces or control characters")
	}
	if !strings.Contains(raw, "://") {
		return parseSCP(raw)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return remote{}, errors.New("invalid git URL") // err 含有網址
	}
	u.Scheme = strings.ToLower(u.Scheme)
	port, ok := defaultPorts[u.Scheme]
	if !ok {
		return remote{}, fmt.Errorf("unsupported git URL scheme %q", u.Scheme)
	}
	if u.Hostname() == "" {
		return remote{}, fmt.Errorf("host is required for %s URL", u.Scheme)
	}
	if u.Port() != "" {
		port = u.Port()
	}
	r := remote{scheme: u.Scheme, hostPort: joinHostPort(u.Hostname(), port)}
	r.origin = r.scheme + "://" + r.hostPort
	r.user = u.User.Username()
	r.password, _ = u.User.Password()
	u.User = nil
	if r.scheme == "ssh" && r.user != "" {
		u.User = url.User(r.user)
	}
	u.Fragment, u.RawFragment = "", ""
	r.url = u.String()
	return r, nil
}

func joinHostPort(host, port string) string {
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return strings.ToLower(host) + ":" + port
}

// parseSCP 解析 [user@]host:path。path 相對於使用者的家目錄，與 ssh://host/path 不同，所以原樣交給 go-git。
func parseSCP(raw string) (remote, error) {
	hostPart, path, ok := strings.Cut(raw, ":")
	if !ok || strings.Contains(hostPart, "/") {
		return remote{}, errors.New("local paths are not supported as a git URL")
	}
	// go-git 以第一個 @ 分開帳號與主機；user:password@host:path 會與這裡的解析不同，而且密碼會出現在訊息中。
	if !strings.Contains(hostPart, "@") && strings.Contains(path, "@") {
		return remote{}, errors.New("invalid git URL: passwords are not supported in this form")
	}
	user, host, ok := strings.Cut(hostPart, "@")
	if !ok {
		user, host = "", hostPart
	}
	// path 以 : 開頭是 git 的 remote helper（ext::...），不是主機。
	if host == "" || path == "" || strings.HasPrefix(path, `\`) || strings.HasPrefix(path, ":") || strings.Contains(host, "@") {
		return remote{}, errors.New("invalid git URL")
	}
	if strings.HasPrefix(host, "[") {
		return remote{}, errors.New("use ssh://[address]/path for IPv6 addresses")
	}
	port := defaultPorts["ssh"]
	// go-git 把 host:123:path 的數字視為 port。
	if p, _, ok := strings.Cut(path, ":"); ok && p != "" && strings.Trim(p, "0123456789") == "" {
		port = p
	}
	r := remote{url: raw, scheme: "ssh", user: user, hostPort: joinHostPort(host, port)}
	r.origin = "ssh://" + r.hostPort
	return r, nil
}

// submodule 解析 .gitmodules 中的網址。./ 與 ../ 開頭時相對於 r，同 git。
func (r remote) submodule(raw string) (remote, error) {
	if !strings.HasPrefix(raw, "./") && !strings.HasPrefix(raw, "../") {
		return parseRemote(raw)
	}
	// 主機的部分不能被 ../ 取代。
	prefix, path := "", r.url
	if i := strings.Index(path, "://"); i >= 0 {
		j := strings.Index(path[i+3:], "/")
		if j < 0 {
			return remote{}, errors.New("invalid relative submodule URL")
		}
		prefix, path = path[:i+3+j], path[i+3+j:]
	} else {
		i := strings.Index(path, ":")
		prefix, path = path[:i+1], "/"+path[i+1:]
	}
	path = strings.TrimRight(path, "/")
	for {
		if rest, ok := strings.CutPrefix(raw, "./"); ok {
			raw = rest
			continue
		}
		rest, ok := strings.CutPrefix(raw, "../")
		if !ok {
			break
		}
		i := strings.LastIndex(path, "/")
		if i < 0 {
			return remote{}, errors.New("invalid relative submodule URL")
		}
		raw, path = rest, path[:i]
	}
	path += "/" + raw
	if strings.HasSuffix(prefix, ":") { // host:path
		path = strings.TrimPrefix(path, "/")
	}
	sub, err := parseRemote(prefix + path)
	if err != nil {
		return remote{}, err
	}
	sub.user, sub.password = r.user, r.password
	return sub, nil
}

// authFor 回傳用在 sub 的憑證。帳號密碼只送到相同的來源：submodule 的網址由 repo 的內容決定，不能把它送到任意
// 的主機。SSH 金鑰不會因為登入而洩漏，可以用在其他主機，同 git。
func (r remote) authFor(sub remote, a Auth) Auth {
	if r.origin == sub.origin {
		return a
	}
	return Auth{SSHKey: a.SSHKey, SSHKeyPassphrase: a.SSHKeyPassphrase}
}
