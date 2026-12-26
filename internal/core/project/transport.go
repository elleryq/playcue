package project

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	gitproto "github.com/go-git/go-git/v5/plumbing/transport/git"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"golang.org/x/crypto/ssh"
)

// connectTimeout 是 ssh 與 git 協定建立連線（包含 ssh 的交握與登入）的時間上限。
const connectTimeout = 30 * time.Second

// go-git 的傳輸設定是全域的，只有這個套件可以 import go-git（.golangci.yml 的 depguard）。
func init() {
	// file 會執行本機的 git-upload-pack，讀取控制平面的檔案。
	delete(client.Protocols, "file")
	client.InstallProtocol("ssh", timeoutTransport{gitssh.NewClient(nil)})
	client.InstallProtocol("git", timeoutTransport{gitproto.DefaultClient})
	// 不讀取執行 playcue 的使用者的 ~/.ssh/config。
	gitssh.DefaultSSHConfig = nil
	// Azure DevOps 要求 multi_ack。go-git 只在本機已有 commit 時不支援它；這裡每次都是空的 repo。
	transport.UnsupportedCapabilities = []capability.Capability{capability.ThinPack}
}

// timeoutTransport 限制建立連線的時間：go-git 的 ssh 與 git 傳輸在這個階段不看 context，主機接受連線後不回應時
// 會一直等待。逾時後連線在背景等到對方回應或中斷才關閉。
type timeoutTransport struct{ transport.Transport }

func (t timeoutTransport) NewUploadPackSession(ep *transport.Endpoint, auth transport.AuthMethod) (transport.UploadPackSession, error) {
	type result struct {
		s   transport.UploadPackSession
		err error
	}
	done := make(chan result, 1)
	go func() {
		s, err := t.Transport.NewUploadPackSession(ep, auth)
		done <- result{s, err}
	}()
	select {
	case r := <-done:
		return r.s, r.err
	case <-time.After(connectTimeout):
		go func() {
			if r := <-done; r.err == nil {
				_ = r.s.Close()
			}
		}()
		return nil, fmt.Errorf("connect to %s: timed out after %s", ep.Host, connectTimeout)
	}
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
