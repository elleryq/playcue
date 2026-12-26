package project

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	gitproto "github.com/go-git/go-git/v5/plumbing/transport/git"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"golang.org/x/crypto/ssh"
	"golang.org/x/net/proxy"
)

// connectTimeout 是建立連線的時間上限。之後的等待由呼叫端的 context 限制。
const connectTimeout = 30 * time.Second

// installTransports 設定 go-git 的傳輸。設定是全域的，只在子行程中使用；只有這個套件可以 import go-git
// （.golangci.yml 的 depguard）。
func installTransports(allowLocal bool) {
	d := &net.Dialer{Timeout: connectTimeout}
	if !allowLocal {
		d.Control = func(_, address string, _ syscall.RawConn) error { return checkAddress(address) }
	}
	// file 會執行本機的 git-upload-pack，讀取控制平面的檔案。
	delete(client.Protocols, "file")
	h := githttp.NewClient(&http.Client{Transport: newHTTPTransport(d)})
	client.InstallProtocol("http", h)
	client.InstallProtocol("https", h)
	proxy.RegisterDialerType(dialerScheme, func(*url.URL, proxy.Dialer) (proxy.Dialer, error) { return d, nil })
	client.InstallProtocol("ssh", sshTransport{gitssh.NewClient(nil)})
	client.InstallProtocol("git", gitTransport{gitproto.DefaultClient, d})
	// 不讀取執行 playcue 的使用者的 ~/.ssh/config。
	gitssh.DefaultSSHConfig = nil
	// Azure DevOps 要求 multi_ack。go-git 只在本機已有 commit 時不支援它；這裡每次都是空的 repo。
	transport.UnsupportedCapabilities = []capability.Capability{capability.ThinPack}
}

// metadata 是不在 link-local 範圍內的雲端 metadata 服務（AWS 的 IPv6、Alibaba Cloud）。
var metadata = []netip.Addr{netip.MustParseAddr("fd00:ec2::254"), netip.MustParseAddr("100.100.100.200")}

// checkAddress 拒絕控制平面本機與 link-local 的位址（包含雲端的 metadata 服務）。網址由使用者提供，submodule 的網址來自
// repo 的內容。在建立連線時檢查實際的 IP，所以也包含轉址與 DNS 的結果。內網的位址可以使用，自架的 git 伺服器通常在內網。
func checkAddress(address string) error {
	a, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	ip := a.Addr().Unmap().WithZone("")
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsMulticast() || slices.Contains(metadata, ip) {
		return errors.New("connections to this address are not allowed")
	}
	return nil
}

// checkProxiedHost 檢查交給 proxy 的主機。127.1、2130706433、0x7f000001 等寫法不是標準的 IP，但 proxy 可能接受，
// 所以最後一段是數字、又不是標準 IP 的一律拒絕。主機名稱由 proxy 解析，結果要由 proxy 限制。
//
// net/http 送出前會把全形數字等字元轉成 ASCII，與這裡檢查的不同，所以只接受 ASCII；國際化網域要寫成 punycode。
func checkProxiedHost(host string) error {
	if strings.ContainsFunc(host, func(r rune) bool { return r > unicode.MaxASCII }) {
		return errors.New("internationalized host names must be written in punycode when a proxy is used")
	}
	host = strings.ToLower(strings.TrimRight(host, "."))
	if _, err := netip.ParseAddr(host); err == nil {
		return checkAddress(net.JoinHostPort(host, "0"))
	}
	last := host[strings.LastIndex(host, ".")+1:]
	if last == "" || last == "localhost" || reNumeric.MatchString(last) {
		return errors.New("connections to this address are not allowed")
	}
	return nil
}

var reNumeric = regexp.MustCompile(`^([0-9]+|0x[0-9a-f]*)$`)

// httpTransport 不讀取錯誤回應的內容：go-git 會全部放進錯誤訊息。
type httpTransport struct{ *http.Transport }

func newHTTPTransport(d *net.Dialer) httpTransport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	// proxy 由管理者設定，可以在本機；經過 proxy 時由它解析主機並連線，這裡只能檢查網址。
	var proxies sync.Map
	t.Proxy = func(r *http.Request) (*url.URL, error) {
		u, err := http.ProxyFromEnvironment(r)
		if u == nil || err != nil {
			return nil, err
		}
		if d.Control != nil {
			if err := checkProxiedHost(r.URL.Hostname()); err != nil {
				return nil, err
			}
		}
		port := cmp.Or(u.Port(), map[string]string{"https": "443", "socks5": "1080", "socks5h": "1080"}[u.Scheme], "80")
		proxies.Store(net.JoinHostPort(u.Hostname(), port), true)
		return u, nil
	}
	direct := &net.Dialer{Timeout: connectTimeout}
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if _, ok := proxies.Load(addr); ok {
			return direct.DialContext(ctx, network, addr)
		}
		return d.DialContext(ctx, network, addr)
	}
	return httpTransport{t}
}

func (t httpTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.Transport.RoundTrip(r)
	if err == nil && resp.StatusCode >= 300 {
		_ = resp.Body.Close()
		resp.Body, resp.ContentLength = http.NoBody, 0
	}
	return resp, err
}

// dialerScheme 讓 go-git 的 ssh 使用 installTransports 的 dialer，它只能以 proxy 的形式指定。
const dialerScheme = "playcue-dialer"

type sshTransport struct{ transport.Transport }

func (t sshTransport) NewUploadPackSession(ep *transport.Endpoint, auth transport.AuthMethod) (transport.UploadPackSession, error) {
	e := *ep
	e.Proxy = transport.ProxyOptions{URL: dialerScheme + "://dialer"}
	return t.Transport.NewUploadPackSession(&e, auth)
}

// gitTransport 先連線確認位址，再以 IP 交給 go-git，它不能指定 dialer。
type gitTransport struct {
	transport.Transport
	dialer *net.Dialer
}

func (t gitTransport) NewUploadPackSession(ep *transport.Endpoint, auth transport.AuthMethod) (transport.UploadPackSession, error) {
	port := cmp.Or(ep.Port, gitproto.DefaultPort)
	c, err := t.dialer.Dial("tcp", net.JoinHostPort(ep.Host, strconv.Itoa(port)))
	if err != nil {
		return nil, err
	}
	host, _, err := net.SplitHostPort(c.RemoteAddr().String())
	if err := errors.Join(err, c.Close()); err != nil {
		return nil, err
	}
	e := *ep
	e.Host = host
	return t.Transport.NewUploadPackSession(&e, auth)
}

// authMethod 把 a 轉成 go-git 的格式。knownHosts 是 known_hosts 檔案的路徑，空字串時接受任何主機金鑰。
func authMethod(r remote, a Auth, knownHosts string) (transport.AuthMethod, error) {
	switch r.scheme {
	case "http", "https":
		user, password := r.user, r.password
		if a.Username != "" || a.Password != "" {
			user, password = cmp.Or(a.Username, user), cmp.Or(a.Password, password)
		}
		if user == "" && password == "" {
			return nil, nil
		}
		return &githttp.BasicAuth{Username: user, Password: password}, nil
	case "ssh":
		if a.SSHKey == "" {
			return nil, errors.New("a source control credential with an SSH private key is required for SSH URLs")
		}
		var signer ssh.Signer
		var err error
		if a.SSHKeyPassphrase != "" {
			signer, err = ssh.ParsePrivateKeyWithPassphrase([]byte(a.SSHKey), []byte(a.SSHKeyPassphrase))
		} else {
			signer, err = ssh.ParsePrivateKey([]byte(a.SSHKey))
		}
		if err != nil {
			return nil, fmt.Errorf("load the SSH private key: %w", err)
		}
		m := &sshAuth{PublicKeys: &gitssh.PublicKeys{User: cmp.Or(a.Username, r.user, "git"), Signer: signer}}
		m.HostKeyCallback = ssh.InsecureIgnoreHostKey() //nolint:gosec // G106：沒有設定 known_hosts 時同 AWX（ADR 0046）
		if knownHosts != "" {
			db, err := gitssh.NewKnownHostsDb(knownHosts)
			if err != nil {
				return nil, fmt.Errorf("read known hosts: %w", err)
			}
			m.HostKeyCallback = db.HostKeyCallback()
			m.algorithms = db.HostKeyAlgorithms(r.hostPort)
		}
		return m, nil
	}
	return nil, nil
}

// sshAuth 加上主機金鑰的演算法：known_hosts 中只有一種金鑰時，要請主機提供那一種。
type sshAuth struct {
	*gitssh.PublicKeys
	algorithms []string
}

func (a *sshAuth) ClientConfig() (*ssh.ClientConfig, error) {
	c, err := a.PublicKeys.ClientConfig()
	if err == nil {
		c.HostKeyAlgorithms, c.Timeout = a.algorithms, connectTimeout
	}
	return c, err
}

// writeKnownHosts 把內容寫到 dir 中的檔案並回傳路徑；內容是空的時回傳空字串。
func writeKnownHosts(dir, content string) (string, error) {
	if content == "" {
		return "", nil
	}
	f, err := os.CreateTemp(dir, "known_hosts-*")
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(content)
	return f.Name(), errors.Join(err, f.Close())
}
