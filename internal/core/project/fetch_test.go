package project

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"net/http/httputil"
	neturl "net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// repo 是以 git 指令建立的測試 repo，放在 root 下的 <name>.git。
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == HelperCommand {
		os.Exit(Helper(os.Stdin, os.Stdout))
	}
	// race detector 結束前預設等待 1 秒，每個子行程都要等。
	_ = os.Setenv("GORACE", "atexit_sleep_ms=0")
	os.Exit(m.Run())
}

type repo struct {
	*testing.T
	root, name, work string
}

func newRoot(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	return t.TempDir()
}

func newRepo(t *testing.T, root, name string) *repo {
	t.Helper()
	r := &repo{T: t, root: root, name: name, work: filepath.Join(root, name+".git")}
	r.command(root, "init", "-q", "-b", "main", r.work)
	return r
}

func (r *repo) command(dir string, args ...string) string {
	r.Helper()
	cmd := exec.CommandContext(r.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com",
		"GIT_COMMITTER_DATE=2024-05-06T07:08:09Z", "GIT_AUTHOR_DATE=2024-05-06T07:08:09Z", "GIT_ALLOW_PROTOCOL=file:http")
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *repo) git(args ...string) string { r.Helper(); return r.command(r.work, args...) }

func (r *repo) write(name, content string) {
	r.Helper()
	path := filepath.Join(r.work, name)
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(content), 0o644)); err != nil {
		r.Fatal(err)
	}
}

func (r *repo) commit(name, content string) string {
	r.Helper()
	r.write(name, content)
	r.git("add", "-A")
	r.git("commit", "-q", "-m", name)
	return r.git("rev-parse", "HEAD")
}

// serve 以 git http-backend 提供 root 下的 repo；password 不是空字串時需要登入（帳號 u）。
func serve(t *testing.T, root, password string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "git", "--exec-path").Output()
	if err != nil {
		t.Fatal(err)
	}
	backend := filepath.Join(strings.TrimSpace(string(out)), "git-http-backend")
	if _, err := os.Stat(backend); err != nil {
		t.Skip("git http-backend is not installed")
	}
	h := &cgi.Handler{Path: backend, Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=safe.directory", "GIT_CONFIG_VALUE_0=*"}, Stderr: new(bytes.Buffer)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, _ := r.BasicAuth(); password != "" && (u != "u" || p != password) {
			w.Header().Set("WWW-Authenticate", "Basic")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func checkout(t *testing.T, f *Fetcher, src Source) (string, string, error) {
	t.Helper()
	dir := t.TempDir()
	rev, err := f.Checkout(t.Context(), src, dir)
	return rev, dir, err
}

func read(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCheckoutRefs(t *testing.T) {
	root := newRoot(t)
	r := newRepo(t, root, "p")
	first := r.commit("site.yml", "1")
	r.git("tag", "light")
	r.git("tag", "-a", "-m", "x", "v1")
	second := r.commit("site.yml", "2")
	r.git("branch", "feature/x")
	r.git("branch", "v1") // 與 tag 同名，branch 優先
	third := r.commit("site.yml", "3")
	r.git("checkout", "-q", "-b", "tmp", first)
	pull := r.commit("site.yml", "pull")
	r.git("update-ref", "refs/pull/7/head", pull)
	r.git("checkout", "-q", "main")
	r.git("branch", "-q", "-D", "tmp")
	r.git("tag", "-a", "-m", "x", "v2", second)
	r.git("update-ref", "refs/heads/"+first, third) // 名稱是 SHA 的 branch 不能取代那個 commit

	f := &Fetcher{AllowLocal: true, TempDir: t.TempDir()}
	url := serve(t, root, "") + "/p.git"
	const refspec = "refs/pull/*:refs/remotes/origin/pull/*"
	for _, c := range []struct{ branch, refspec, want, content string }{
		{"", "", third, "3"},
		{"HEAD", "", third, "3"},
		{"main", "", third, "3"},
		{"refs/heads/main", "", third, "3"},
		{"feature/x", "", second, "2"},
		{"light", "", first, "1"},
		{"v1", "", second, "2"},
		{"v2", "", second, "2"}, // annotated tag
		{"refs/tags/v1", "", first, "1"},
		{third, "", third, "3"},
		{first, "", first, "1"},
		{strings.ToUpper(first), "", first, "1"},
		{first[:9], "", first, "1"},
		{"pull/7/head", refspec, pull, "pull"},
		{"main", "+" + refspec, third, "3"},
		{"pr/7", "refs/pull/*/head:refs/remotes/origin/pr/*", pull, "pull"},
		{pull[:10], refspec, pull, "pull"},
	} {
		src := Source{URL: url, Branch: c.branch, Refspec: c.refspec}
		rev, dir, err := checkout(t, f, src)
		if err != nil || rev != c.want {
			t.Errorf("checkout %q = %s, %v, want %s", c.branch, rev, err, c.want)
			continue
		}
		if got := read(t, dir, "site.yml"); got != c.content {
			t.Errorf("checkout %q content = %q", c.branch, got)
		}
		want := c.want
		if len(c.branch) < 20 && strings.HasPrefix(c.want, c.branch) && c.branch != "" {
			want = "" // 縮寫的 SHA 無法只以查詢判斷
		}
		if got, err := f.Resolve(t.Context(), src); err != nil || got != want {
			t.Errorf("resolve %q = %s, %v, want %q", c.branch, got, err, want)
		}
	}
	for _, branch := range []string{"nope", "pull/8/head", strings.Repeat("a", 40), "abcdef1", "main~1", "refs/tags/v1^{}"} {
		if _, _, err := checkout(t, f, Source{URL: url, Branch: branch}); !errors.Is(err, ErrRefNotFound) {
			t.Errorf("checkout %q: err = %v", branch, err)
		}
	}
	for _, spec := range []string{"bad", ":refs/heads/x", first + ":refs/heads/x"} {
		if _, _, err := checkout(t, f, Source{URL: url, Refspec: spec}); err == nil {
			t.Errorf("refspec %q was accepted", spec)
		}
	}
	if left, _ := os.ReadDir(f.TempDir); len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}
}

func TestCheckoutFiles(t *testing.T) {
	root := newRoot(t)
	r := newRepo(t, root, "p")
	big := strings.Repeat("0123456789abcdef", 400_000) // 超過 LargeObjectThreshold
	r.write("big", big)
	r.write("roles/a/tasks/main.yml", "x")
	r.write("中文 檔名.yml", "y")
	r.write("run.sh", "#!/bin/sh")
	for link, to := range map[string]string{"inside": "run.sh", "outside": "/etc/passwd", "up": "../../secret"} {
		if err := os.Symlink(to, filepath.Join(r.work, link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(r.work, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.commit("site.yml", "1")
	url := serve(t, root, "") + "/p.git"
	_, dir, err := checkout(t, &Fetcher{AllowLocal: true}, Source{URL: url})
	if err != nil {
		t.Fatal(err)
	}
	if read(t, dir, "big") != big || read(t, dir, "中文 檔名.yml") != "y" || read(t, dir, "roles/a/tasks/main.yml") != "x" {
		t.Error("wrong content")
	}
	if to, err := os.Readlink(filepath.Join(dir, "outside")); err != nil || to != "/etc/passwd" {
		t.Errorf("symlink = %q, %v", to, err)
	}
	info, err := os.Stat(filepath.Join(dir, "run.sh"))
	if err != nil || info.Mode()&0o100 == 0 || !info.ModTime().Equal(time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)) {
		t.Errorf("run.sh = %v, %v", info, err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf(".git exists: %v", err)
	}
	if _, _, err := checkout(t, &Fetcher{AllowLocal: true, MaxSize: 1000}, Source{URL: url}); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("size limit: %v", err)
	}
	if _, _, err := checkout(t, &Fetcher{AllowLocal: true, MaxFiles: 3}, Source{URL: url}); err == nil || !strings.Contains(err.Error(), "too many files") {
		t.Errorf("file limit: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := (&Fetcher{AllowLocal: true}).Checkout(ctx, Source{URL: url}, t.TempDir()); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: %v", err)
	}
}

// 惡意的 tree：git 指令不會產生這些內容，以 mktree 直接寫入。
func TestCheckoutMaliciousTree(t *testing.T) {
	root := newRoot(t)
	r := newRepo(t, root, "p")
	r.commit("site.yml", "1")
	blob := r.git("rev-parse", "HEAD:site.yml")
	mktree := func(branch, content string) {
		cmd := exec.CommandContext(t.Context(), "git", "hash-object", "-t", "tree", "-w", "--stdin", "--literally")
		cmd.Dir, cmd.Stdin = r.work, strings.NewReader(content)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		r.git("update-ref", "refs/heads/"+branch, r.git("commit-tree", "-m", "x", strings.TrimSpace(string(out))))
	}
	sum, err := hex.DecodeString(blob)
	if err != nil {
		t.Fatal(err)
	}
	raw := string(sum)
	for branch, name := range map[string]string{"dotdot": "..", "slash": "../evil", "git": ".git", "gitcase": ".GIT", "utf8": "a\xff"} {
		mktree(branch, "100644 "+name+"\x00"+raw)
	}
	mktree("twice", "100644 a\x00"+raw+"100644 a\x00"+raw)
	url := serve(t, root, "") + "/p.git"
	for _, branch := range []string{"dotdot", "slash", "git", "gitcase", "utf8", "twice"} {
		if _, dir, err := checkout(t, &Fetcher{AllowLocal: true}, Source{URL: url, Branch: branch}); err == nil {
			left, _ := os.ReadDir(dir)
			t.Errorf("%s was accepted: %v", branch, left)
		}
	}
}

func TestSubmodules(t *testing.T) {
	root := newRoot(t)
	inner := newRepo(t, root, "inner")
	inner.commit("deep", "d")
	lib := newRepo(t, root, "lib")
	lib.commit("lib.yml", "old")
	r := newRepo(t, root, "p")
	r.commit("site.yml", "1")
	add := func(r *repo, sub *repo, url, path string) {
		r.git("clone", "-q", sub.work, path)
		r.git("config", "-f", ".gitmodules", "submodule."+path+".path", path)
		r.git("config", "-f", ".gitmodules", "submodule."+path+".url", url)
		r.git("add", ".gitmodules", path)
		r.git("commit", "-q", "-m", path)
	}
	url := serve(t, root, "s3cret")
	add(lib, inner, "../inner.git", "vendor/inner")
	add(r, lib, url+"/lib.git", "libs/lib")
	lib.commit("lib.yml", "new") // p 指定的是之前的 commit，不是 branch 的最新內容

	auth := Auth{Username: "u", Password: "s3cret"}
	_, dir, err := checkout(t, &Fetcher{AllowLocal: true}, Source{URL: url + "/p.git", Auth: auth})
	if err != nil {
		t.Fatal(err)
	}
	if read(t, dir, "libs/lib/lib.yml") != "old" || read(t, dir, "libs/lib/vendor/inner/deep") != "d" {
		t.Error("wrong submodule content")
	}

	// 其他主機收不到帳號密碼。
	var leaked bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = leaked || r.Header.Get("Authorization") != ""
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer other.Close()
	r.git("config", "-f", ".gitmodules", "submodule.libs/lib.url", other.URL+"/lib.git")
	r.git("commit", "-q", "-am", "other")
	if _, _, err := checkout(t, &Fetcher{AllowLocal: true}, Source{URL: url + "/p.git", Auth: auth}); err == nil || leaked {
		t.Errorf("err = %v, leaked = %v", err, leaked)
	}
	// 不能以 submodule 讀取本機的檔案。
	r.git("config", "-f", ".gitmodules", "submodule.libs/lib.url", lib.work)
	r.git("commit", "-q", "-am", "local")
	if _, _, err := checkout(t, &Fetcher{AllowLocal: true}, Source{URL: url + "/p.git", Auth: auth}); err == nil || !strings.Contains(err.Error(), "local paths") {
		t.Errorf("local submodule: %v", err)
	}
}

func TestHTTPAuth(t *testing.T) {
	root := newRoot(t)
	r := newRepo(t, root, "p")
	rev := r.commit("site.yml", "1")
	url := serve(t, root, "p@ss:w")
	for name, src := range map[string]Source{
		"credential": {URL: url + "/p.git", Auth: Auth{Username: "u", Password: "p@ss:w"}},
		"url":        {URL: strings.Replace(url, "://", "://u:p%40ss%3Aw@", 1) + "/p.git"},
		"override":   {URL: strings.Replace(url, "://", "://u:wrong@", 1) + "/p.git", Auth: Auth{Password: "p@ss:w"}},
	} {
		if got, _, err := checkout(t, &Fetcher{AllowLocal: true}, src); err != nil || got != rev {
			t.Errorf("%s: %s, %v", name, got, err)
		}
	}
	for _, src := range []Source{
		{URL: url + "/p.git"},
		{URL: strings.Replace(url, "://", "://u:hunter2@", 1) + "/p.git"},
		{URL: url + "/p.git", Auth: Auth{Username: "u", Password: "hunter2"}},
		{URL: strings.Replace(url, "://", "://u:hunter2@", 1) + "/missing.git", Auth: Auth{Username: "u", Password: "p@ss:w"}},
	} {
		if _, _, err := checkout(t, &Fetcher{AllowLocal: true}, src); err == nil || strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "p@ss") {
			t.Errorf("err = %v", err)
		}
	}
}

func TestSSH(t *testing.T) {
	root := newRoot(t)
	r := newRepo(t, root, "p")
	rev := r.commit("site.yml", "1")
	_, clientKey, _ := ed25519.GenerateKey(rand.Reader)
	_, hostKey, _ := ed25519.GenerateKey(rand.Reader)
	host, err := ssh.NewSignerFromKey(hostKey)
	if err != nil {
		t.Fatal(err)
	}
	client, err := ssh.NewSignerFromKey(clientKey)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKeyWithPassphrase(clientKey, "", []byte("unlock"))
	if err != nil {
		t.Fatal(err)
	}
	addr := serveSSH(t, root, host, client.PublicKey())
	auth := Auth{SSHKey: string(pem.EncodeToMemory(block)), SSHKeyPassphrase: "unlock"}
	src := Source{URL: "ssh://git@" + addr + "/p.git", Auth: auth}
	good := knownhosts.Line([]string{knownhosts.Normalize(addr)}, host.PublicKey())
	bad := knownhosts.Line([]string{knownhosts.Normalize(addr)}, client.PublicKey())
	for name, known := range map[string]string{"any host key": "", "known host": good} {
		if got, dir, err := checkout(t, &Fetcher{AllowLocal: true, KnownHosts: known}, src); err != nil || got != rev || read(t, dir, "site.yml") != "1" {
			t.Errorf("%s: %s, %v", name, got, err)
		}
	}
	if got, err := (&Fetcher{AllowLocal: true}).Resolve(t.Context(), src); err != nil || got != rev {
		t.Errorf("resolve = %s, %v", got, err)
	}
	if _, _, err := checkout(t, &Fetcher{AllowLocal: true, KnownHosts: bad}, src); err == nil {
		t.Error("a changed host key was accepted")
	}
	if _, _, err := checkout(t, &Fetcher{AllowLocal: true, KnownHosts: "example.com " + strings.SplitN(good, " ", 2)[1]}, src); err == nil {
		t.Error("an unknown host was accepted")
	}
	src.Auth.SSHKeyPassphrase = "wrong"
	if _, _, err := checkout(t, &Fetcher{AllowLocal: true}, src); err == nil || strings.Contains(err.Error(), "wrong") {
		t.Errorf("wrong passphrase: %v", err)
	}
	src.Auth = Auth{Username: "git", Password: "x"}
	if _, _, err := checkout(t, &Fetcher{AllowLocal: true}, src); err == nil || !strings.Contains(err.Error(), "private key is required") {
		t.Errorf("no key: %v", err)
	}
}

// serveSSH 是只能執行 git-upload-pack 的 ssh 伺服器，路徑相對於 root。
func serveSSH(t *testing.T, root string, host ssh.Signer, client ssh.PublicKey) string {
	t.Helper()
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(m ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if m.User() != "git" || !bytes.Equal(k.Marshal(), client.Marshal()) {
			return nil, errors.New("denied")
		}
		return nil, nil
	}}
	cfg.AddHostKey(host)
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go handleSSH(c, cfg, root)
		}
	}()
	return ln.Addr().String()
}

func handleSSH(c net.Conn, cfg *ssh.ServerConfig, root string) {
	conn, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		ch, reqs, err := nc.Accept()
		if err != nil {
			return
		}
		go func() {
			for req := range reqs {
				if req.Type != "exec" {
					_ = req.Reply(false, nil)
					continue
				}
				_ = req.Reply(true, nil)
				path := strings.Trim(strings.TrimPrefix(string(req.Payload[4:]), "git-upload-pack "), "'")
				cmd := exec.Command("git", "upload-pack", filepath.Join(root, path)) //nolint:noctx // 連線關閉時結束
				cmd.Stdin, cmd.Stdout = ch, ch
				_ = cmd.Run()
				_, _ = ch.SendRequest("exit-status", false, []byte{0, 0, 0, 0})
				_ = ch.Close()
			}
		}()
	}
}

// 伺服器允許直接要求 SHA 時不下載全部的歷史。
func TestFetchExactCommit(t *testing.T) {
	root := newRoot(t)
	r := newRepo(t, root, "p")
	r.commit("junk", rand.Text()+strings.Repeat(rand.Text(), 20_000))
	r.git("rm", "-q", "junk")
	want := r.commit("site.yml", "1")
	r.commit("site.yml", "2")
	src := Source{URL: serve(t, root, "") + "/p.git", Branch: want}
	f := &Fetcher{AllowLocal: true, MaxDownload: 100_000}
	r.write("incompressible", "")
	if err := os.WriteFile(filepath.Join(r.work, "incompressible"), randomBytes(300_000), 0o600); err != nil {
		t.Fatal(err)
	}
	r.git("add", "-A")
	r.git("commit", "-q", "-m", "big")
	if _, _, err := checkout(t, f, src); err == nil || !strings.Contains(err.Error(), "download exceeds") {
		t.Errorf("download limit: %v", err)
	}
	r.git("config", "uploadpack.allowReachableSHA1InWant", "true")
	if got, dir, err := checkout(t, f, src); err != nil || got != want || read(t, dir, "site.yml") != "1" {
		t.Errorf("%s, %v", got, err)
	}
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func TestAmbiguousCommit(t *testing.T) {
	root := newRoot(t)
	r := newRepo(t, root, "p")
	r.commit("site.yml", "1")
	// 直接寫入大量的 commit，直到有兩個 SHA 的前 7 位相同。
	tree := r.git("rev-parse", "HEAD^{tree}")
	seen := map[string]string{}
	for i := 0; ; i++ {
		body := fmt.Sprintf("tree %s\nauthor a <a@example.com> 1 +0000\ncommitter a <a@example.com> 1 +0000\n\n%d\n", tree, i)
		sum := sha1.Sum(fmt.Appendf(nil, "commit %d\x00%s", len(body), body))
		short := hex.EncodeToString(sum[:])[:7]
		other, ok := seen[short]
		seen[short] = body
		if !ok {
			continue
		}
		for j, b := range []string{body, other} {
			cmd := exec.CommandContext(t.Context(), "git", "hash-object", "-t", "commit", "-w", "--stdin")
			cmd.Dir, cmd.Stdin = r.work, strings.NewReader(b)
			out, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			r.git("update-ref", fmt.Sprintf("refs/heads/b%d", j), strings.TrimSpace(string(out)))
		}
		src := Source{URL: serve(t, root, "") + "/p.git", Branch: short}
		if _, _, err := checkout(t, &Fetcher{AllowLocal: true}, src); err == nil || !strings.Contains(err.Error(), "ambiguous") {
			t.Errorf("err = %v", err)
		}
		return
	}
}

// 很小的 pack 可以解壓縮成很大的物件。
func TestMemoryLimit(t *testing.T) {
	root := newRoot(t)
	r := newRepo(t, root, "p")
	if err := errors.Join(os.WriteFile(filepath.Join(r.work, "zero"), nil, 0o600), os.Truncate(filepath.Join(r.work, "zero"), 256<<20)); err != nil {
		t.Fatal(err)
	}
	r.commit("site.yml", "1")
	src := Source{URL: serve(t, root, "") + "/p.git"}
	f := &Fetcher{AllowLocal: true, MaxMemory: 160 << 20, TempDir: t.TempDir()}
	if _, _, err := checkout(t, f, src); err == nil || !strings.Contains(err.Error(), "MiB of memory") {
		t.Errorf("err = %v", err)
	}
	if left, _ := os.ReadDir(f.TempDir); len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}
}

// 遠端不回應時，取消要立即生效。
func TestCancel(t *testing.T) {
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	block, err := ssh.MarshalPrivateKey(key, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, scheme := range []string{"http", "ssh", "git"} {
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		start := time.Now()
		src := Source{URL: scheme + "://" + ln.Addr().String() + "/p.git", Auth: Auth{SSHKey: string(pem.EncodeToMemory(block))}}
		_, err := (&Fetcher{AllowLocal: true}).Resolve(ctx, src)
		cancel()
		if d := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || d > 5*time.Second {
			t.Errorf("%s: %v after %s", scheme, err, d)
		}
	}
}

func TestErrorBody(t *testing.T) {
	var status atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(status.Load()))
		_, _ = io.WriteString(w, strings.Repeat("INTERNAL-SECRET", 100_000))
	}))
	defer srv.Close()
	for _, code := range []int32{200, 401, 403, 404, 500} {
		status.Store(code)
		_, err := (&Fetcher{AllowLocal: true}).Resolve(t.Context(), Source{URL: srv.URL + "/p.git"})
		if err == nil || strings.Contains(err.Error(), "INTERNAL") || len(err.Error()) > 300 {
			t.Errorf("%d: %.300v", code, err)
		}
	}
}

// 轉址到其他來源時不帶帳號密碼。
func TestRedirect(t *testing.T) {
	root := newRoot(t)
	rev := newRepo(t, root, "p").commit("site.yml", "1")
	url := serve(t, root, "")
	var leaked, authorized atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leaked.Store(true)
		}
		http.Redirect(w, r, url+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}))
	defer target.Close()
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			authorized.Store(true)
		}
		http.Redirect(w, r, target.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}))
	defer first.Close()
	src := Source{URL: first.URL + "/p.git", Auth: Auth{Username: "u", Password: "s3cret"}}
	got, err := (&Fetcher{AllowLocal: true}).Resolve(t.Context(), src)
	if err != nil || got != rev || leaked.Load() || !authorized.Load() {
		t.Errorf("%s, %v, leaked = %v, authorized = %v", got, err, leaked.Load(), authorized.Load())
	}
}

func TestLocalAddresses(t *testing.T) {
	var hit atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit.Store(true) }))
	defer srv.Close()
	addr := srv.Listener.Addr().String()
	_, port, _ := net.SplitHostPort(addr)
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	block, err := ssh.MarshalPrivateKey(key, "")
	if err != nil {
		t.Fatal(err)
	}
	auth := Auth{SSHKey: string(pem.EncodeToMemory(block))}
	for _, url := range []string{"http://" + addr, "http://localhost:" + port, "ssh://" + addr, "git://" + addr, "http://169.254.169.254", "http://0.0.0.0:" + port} {
		_, err := (&Fetcher{}).Resolve(t.Context(), Source{URL: url + "/p.git", Auth: auth})
		if err == nil || !strings.Contains(err.Error(), "not allowed") {
			t.Errorf("%s: %v", url, err)
		}
	}
	if hit.Load() {
		t.Error("the local server was reached")
	}
	for address, ok := range map[string]bool{
		"10.0.0.1:22": true, "192.168.1.1:443": true, "[fd00::1]:22": true, "203.0.113.1:443": true,
		"[::1]:22": false, "[::ffff:127.0.0.1]:22": false, "[fe80::1%eth0]:22": false, "[fd00:ec2::254]:80": false, "127.8.8.8:1": false,
	} {
		if err := checkAddress(address); (err == nil) != ok {
			t.Errorf("%s: %v", address, err)
		}
	}
}

// 經過 proxy 時也不能連線到本機與 metadata 服務；proxy 本身可以在本機。
func TestProxy(t *testing.T) {
	root := newRoot(t)
	rev := newRepo(t, root, "p").commit("site.yml", "1")
	url := serve(t, root, "")
	var hosts sync.Map
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hosts.Store(r.URL.Hostname(), true)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	backend, err := neturl.Parse(url)
	if err != nil {
		t.Fatal(err)
	}
	forward := httptest.NewServer(httputil.NewSingleHostReverseProxy(backend))
	defer forward.Close()
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv("http_proxy", forward.URL)
	t.Setenv("HTTP_PROXY", forward.URL)
	if got, err := (&Fetcher{}).Resolve(t.Context(), Source{URL: "http://git.example.com/p.git"}); err != nil || got != rev {
		t.Errorf("through the proxy: %s, %v", got, err)
	}
	t.Setenv("http_proxy", srv.URL)
	t.Setenv("HTTP_PROXY", srv.URL)
	for _, host := range []string{
		"169.254.169.254", "169.254.169.254.", "2852039166", "0xA9FEA9FE", "127.1", "0177.0.0.1", "[::ffff:169.254.169.254]", "localhost.", "a.localhost",
		"１６９.254.169.254", "169。254。169。254", "ｌｏｃａｌｈｏｓｔ.", "2852039166%EF%BC%90",
	} {
		if _, err := (&Fetcher{}).Resolve(t.Context(), Source{URL: "http://" + host + "/p.git"}); err == nil || !strings.Contains(err.Error(), "not allowed") && !strings.Contains(err.Error(), "punycode") {
			t.Errorf("%s: %v", host, err)
		}
	}
	hosts.Range(func(host, _ any) bool {
		t.Errorf("the proxy received a request to %v", host)
		return true
	})
}
