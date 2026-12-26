package project

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

// Source 是要取得的原始碼。
type Source struct {
	URL string
	// Branch 是 branch、tag 或 commit（AWX 的 scm_branch），空字串是遠端的預設 branch。同名時 branch 優先於 tag。
	Branch string
	// Refspec 是另外要取得的 ref（AWX 的 scm_refspec），例如 refs/pull/*:refs/remotes/origin/pull/*，之後 Branch
	// 可以是 pull/1/head。
	Refspec string
	Auth    Auth
}

// 沒有設定時的上限。
const (
	defaultMaxSize     = 1 << 30
	defaultMaxFiles    = 500_000
	defaultMaxDownload = 2 << 30
	defaultMaxMemory   = 1 << 30
)

// Fetcher 取得 git 的原始碼，可以同時在多個 goroutine 中使用。零值可以直接使用。每次操作是一個子行程，見 HelperCommand。
//
// 沒有內建的總時間上限，遠端可以一直不回應，所以呼叫端要給有期限的 context。
type Fetcher struct {
	// TempDir 是暫存 git 物件的目錄，空字串時是 os.TempDir。
	TempDir string
	// KnownHosts 是 known_hosts 格式的主機金鑰；空字串時接受任何主機金鑰，同 AWX。
	KnownHosts string
	// MaxSize 與 MaxFiles 是檔案的總大小（位元組）與數量的上限，包含 submodule；0 時是 1 GiB 與 50 萬。
	MaxSize  int64
	MaxFiles int
	// MaxDownload 是下載到暫存目錄的上限（位元組），包含 submodule；0 時是 2 GiB。
	MaxDownload int64
	// MaxMemory 是子行程的記憶體上限（位元組），0 時是 1 GiB。go-git 把每個檔案完整讀進記憶體，所以也限制了單一檔案的大小。
	MaxMemory int64
	// AllowLocal 允許連線到本機與 link-local 的位址，只用於測試與開發。
	AllowLocal bool
}

// worker 在子行程中執行 Fetcher 的操作。
type worker struct {
	*Fetcher
	download atomic.Int64 // 剩下可以下載的大小
}

// ErrRefNotFound 表示遠端沒有指定的 branch、tag 或 commit。
var ErrRefNotFound = errors.New("branch, tag or commit not found")

// target 是遠端中要取得的內容：有 ref 時是一個 ref，hash 是它指向的 commit。
type target struct {
	ref  plumbing.ReferenceName
	hash plumbing.Hash
}

// targetRef 是取得的內容在暫存 repo 中的名稱。
const targetRef = plumbing.ReferenceName("refs/playcue/target")

var (
	reCommit      = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
	reShortCommit = regexp.MustCompile(`^[0-9a-fA-F]{7,39}$`)
)

// session 是一次操作：遠端、憑證與暫存目錄。
type session struct {
	*worker
	remote remote
	auth   transport.AuthMethod
	dir    string
}

// open 建立憑證與暫存目錄；結束後要呼叫 close。
func (f *worker) open(r remote, a Auth) (*session, error) {
	dir, err := os.MkdirTemp(f.TempDir, "playcue-git-*")
	if err != nil {
		return nil, err
	}
	s := &session{worker: f, remote: r, dir: dir}
	knownHosts, err := writeKnownHosts(dir, f.KnownHosts)
	if err == nil {
		s.auth, err = authMethod(r, a, knownHosts)
	}
	if err != nil {
		return nil, errors.Join(err, s.close())
	}
	return s, nil
}

func (s *session) close() error { return os.RemoveAll(s.dir) }

// Resolve 查詢遠端，回傳 src 目前的 commit SHA，不下載內容，用來判斷是否已經有這個 revision 的快照。Branch 是完整的
// SHA 時直接回傳，不查詢也不確認它存在；無法只以查詢判斷（縮寫的 SHA）時回傳空字串。
func (f *Fetcher) Resolve(ctx context.Context, src Source) (revision string, err error) {
	return f.run(ctx, "", src)
}

func (f *worker) resolve(ctx context.Context, src Source) (revision string, err error) {
	if reCommit.MatchString(src.Branch) {
		return strings.ToLower(src.Branch), CheckURL(src.URL)
	}
	r, err := parseRemote(src.URL)
	if err != nil {
		return "", err
	}
	s, err := f.open(r, src.Auth)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, s.close()) }()
	refs, err := s.list(ctx)
	if err != nil {
		return "", err
	}
	switch t, err := find(refs, src.Branch, src.Refspec); {
	case err != nil:
		return "", err
	case t != nil:
		return t.hash.String(), nil
	case reShortCommit.MatchString(src.Branch):
		return "", nil
	}
	return "", fmt.Errorf("%w: %q", ErrRefNotFound, src.Branch)
}

// Checkout 把 src 的內容（包含 submodule，不含 .git）寫到已存在的空目錄 dir，回傳 commit SHA。失敗時 dir 中可能留有
// 部分的內容。檔案的修改時間是 commit 的時間。
//
// 內容可能有指向 dir 之外的 symlink，讀取時要以 os.Root 開啟。
func (f *Fetcher) Checkout(ctx context.Context, src Source, dir string) (revision string, err error) {
	dir, err = filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	return f.run(ctx, dir, src)
}

func (f *worker) checkout(ctx context.Context, src Source, dir string) (revision string, err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	r, err := parseRemote(src.URL)
	if err != nil {
		return "", err
	}
	s, err := f.open(r, src.Auth)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, s.close()) }()
	c, err := s.fetch(ctx, src.Branch, src.Refspec)
	if err != nil {
		return "", err
	}
	w := &writer{
		fetcher: f, root: root, mtime: c.Committer.When, size: f.MaxSize, files: f.MaxFiles,
	}
	if err := w.commit(ctx, s.remote, src.Auth, c, ".", 0); err != nil {
		return "", err
	}
	return c.Hash.String(), nil
}

// fetch 取得 branch 指定的 commit。盡量只下載一個 commit；不能直接指定時才下載全部的 branch 與 tag。
func (s *session) fetch(ctx context.Context, branch, refspec string) (*object.Commit, error) {
	refs, err := s.list(ctx)
	if err != nil {
		return nil, err
	}
	// 完整的 SHA 一律是 commit，同 git：遠端可以有名稱是 SHA 的 branch，不能讓它取代指定的版本。
	if reCommit.MatchString(branch) {
		return s.fetchCommit(ctx, refs, plumbing.NewHash(branch), refspec)
	}
	t, err := find(refs, branch, refspec)
	if err != nil {
		return nil, err
	}
	if t != nil {
		return s.shallow(ctx, t.ref.String())
	}
	if !reShortCommit.MatchString(branch) {
		return nil, fmt.Errorf("%w: %q", ErrRefNotFound, branch)
	}
	return s.search(ctx, strings.ToLower(branch), refspec)
}

func (s *session) fetchCommit(ctx context.Context, refs []*plumbing.Reference, hash plumbing.Hash, refspec string) (*object.Commit, error) {
	// 剛好是某個 ref 目前的 commit 時取得那個 ref；查詢之後 ref 可能已經改變，要核對。
	i := slices.IndexFunc(refs, func(r *plumbing.Reference) bool { return r.Hash() == hash && r.Name() != plumbing.HEAD })
	if i >= 0 {
		name := strings.TrimSuffix(refs[i].Name().String(), peeled)
		if c, err := s.shallow(ctx, name); err == nil && c.Hash == hash {
			return c, nil
		}
	}
	if c, err := s.shallow(ctx, hash.String()); err == nil && c.Hash == hash {
		return c, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.search(ctx, hash.String(), refspec)
}

// shallow 只取得 src（ref 或 commit SHA）的一個 commit。
func (s *session) shallow(ctx context.Context, src string) (*object.Commit, error) {
	st, err := s.pull(ctx, 1, config.RefSpec("+"+src+":"+targetRef.String()))
	if err != nil {
		return nil, err
	}
	ref, err := st.Reference(targetRef)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", src, err)
	}
	return peel(st, ref.Hash())
}

// search 下載全部的 branch、tag 與 refspec 指定的 ref，找出 SHA 以 prefix 開頭的 commit。
func (s *session) search(ctx context.Context, prefix, refspec string) (*object.Commit, error) {
	specs := []config.RefSpec{"+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*"}
	if refspec != "" {
		specs = append(specs, config.RefSpec(refspec))
	}
	st, err := s.pull(ctx, 0, specs...)
	if err != nil {
		return nil, err
	}
	if len(prefix) == 40 {
		if c, err := object.GetCommit(st, plumbing.NewHash(prefix)); err == nil {
			return c, nil
		}
		return nil, fmt.Errorf("%w: %q", ErrRefNotFound, prefix)
	}
	iter, err := st.IterEncodedObjects(plumbing.CommitObject)
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	var found []plumbing.Hash
	err = iter.ForEach(func(o plumbing.EncodedObject) error {
		if strings.HasPrefix(o.Hash().String(), prefix) && !slices.Contains(found, o.Hash()) {
			found = append(found, o.Hash())
		}
		return ctx.Err()
	})
	switch {
	case err != nil:
		return nil, err
	case len(found) == 0:
		return nil, fmt.Errorf("%w: %q", ErrRefNotFound, prefix)
	case len(found) > 1:
		return nil, fmt.Errorf("commit %q is ambiguous", prefix)
	}
	return object.GetCommit(st, found[0])
}

// pull 在新的暫存 repo 中取得 specs，depth 0 是全部的歷史。
func (s *session) pull(ctx context.Context, depth int, specs ...config.RefSpec) (*filesystem.Storage, error) {
	dir, err := os.MkdirTemp(s.dir, "repo-*")
	if err != nil {
		return nil, err
	}
	// 寫出檔案時，大的檔案直接從磁碟讀取。取得時 go-git 仍會把每個物件讀進記憶體，由 MaxMemory 限制。
	st := filesystem.NewStorageWithOptions(budgetFS{osfs.New(dir, osfs.WithBoundOS()), &s.download}, cache.NewObjectLRU(32*cache.MiByte),
		filesystem.Options{LargeObjectThreshold: 4 << 20})
	if _, err := git.Init(st, nil); err != nil {
		return nil, fmt.Errorf("create temporary repository in %s: %w", filepath.Base(dir), err)
	}
	err = s.origin(st).FetchContext(ctx, &git.FetchOptions{RefSpecs: specs, Depth: depth, Auth: s.auth, Tags: git.NoTags, Force: true})
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return nil, s.wrap("fetch", err)
	}
	return st, nil
}

func (s *session) origin(st *filesystem.Storage) *git.Remote {
	c := &config.RemoteConfig{Name: git.DefaultRemoteName, URLs: []string{s.remote.url}}
	if st == nil {
		return git.NewRemote(nil, c)
	}
	return git.NewRemote(st, c)
}

var errDownload = errors.New("the repository is too large: the download exceeds the limit")

// budgetFS 限制寫入的總大小。
type budgetFS struct {
	billy.Filesystem
	left *atomic.Int64
}

func (f budgetFS) wrap(file billy.File, err error) (billy.File, error) {
	if err != nil {
		return nil, err
	}
	return budgetFile{file, f.left}, nil
}

func (f budgetFS) Create(name string) (billy.File, error) { return f.wrap(f.Filesystem.Create(name)) }

func (f budgetFS) OpenFile(name string, flag int, perm os.FileMode) (billy.File, error) {
	return f.wrap(f.Filesystem.OpenFile(name, flag, perm))
}

func (f budgetFS) TempFile(dir, prefix string) (billy.File, error) {
	return f.wrap(f.Filesystem.TempFile(dir, prefix))
}

type budgetFile struct {
	billy.File
	left *atomic.Int64
}

func (f budgetFile) Write(p []byte) (int, error) {
	if f.left.Add(-int64(len(p))) < 0 {
		return 0, errDownload
	}
	return f.File.Write(p)
}

// peeled 是 annotated tag 指向的 commit 在 ref 列表中的後綴。
const peeled = "^{}"

func (s *session) list(ctx context.Context) ([]*plumbing.Reference, error) {
	refs, err := s.origin(nil).ListContext(ctx, &git.ListOptions{Auth: s.auth, PeelingOption: git.AppendPeeled})
	if err != nil {
		return nil, s.wrap("list references of", err)
	}
	return refs, nil
}

func (s *session) wrap(op string, err error) error {
	if s.download.Load() < 0 {
		return errDownload
	}
	// 這些錯誤附有遠端回應的內容，只留下原因。
	for _, known := range []error{transport.ErrAuthenticationRequired, transport.ErrAuthorizationFailed, transport.ErrRepositoryNotFound} {
		if errors.Is(err, known) {
			err = known
		}
	}
	return fmt.Errorf("%s %s: %w", op, s.remote.url, err)
}

// find 在遠端的 refs 中找出 branch，沒有時為 nil。refspec 只決定名稱的對應，不必真的下載它全部的 ref。
func find(refs []*plumbing.Reference, branch, refspec string) (*target, error) {
	byName := make(map[plumbing.ReferenceName]*plumbing.Reference, len(refs))
	for _, r := range refs {
		byName[r.Name()] = r
	}
	get := func(name plumbing.ReferenceName) *target {
		r := byName[name]
		if r != nil && r.Type() == plumbing.SymbolicReference {
			name = r.Target()
			r = byName[name]
		}
		if r == nil {
			return nil
		}
		if p := byName[name+peeled]; p != nil {
			r = p
		}
		return &target{ref: name, hash: r.Hash()}
	}
	var spec config.RefSpec
	if refspec != "" {
		spec = config.RefSpec(refspec)
		if err := spec.Validate(); err != nil {
			return nil, fmt.Errorf("invalid refspec: %w", err)
		}
		if spec.IsDelete() || spec.IsExactSHA1() {
			return nil, errors.New("invalid refspec: it must map remote references")
		}
	}
	if branch == "" || branch == "HEAD" {
		if t := get(plumbing.HEAD); t != nil {
			return t, nil
		}
		return nil, fmt.Errorf("%w: the remote has no default branch", ErrRefNotFound)
	}
	if strings.HasSuffix(branch, peeled) {
		return nil, fmt.Errorf("%w: %q", ErrRefNotFound, branch)
	}
	names := []plumbing.ReferenceName{
		plumbing.ReferenceName("refs/heads/" + branch), plumbing.ReferenceName("refs/tags/" + branch),
		plumbing.ReferenceName(branch), plumbing.ReferenceName("refs/" + branch),
	}
	for _, n := range names {
		if t := get(n); t != nil {
			return t, nil
		}
	}
	if spec == "" {
		return nil, nil
	}
	names = append(names, plumbing.ReferenceName("refs/remotes/origin/"+branch), plumbing.ReferenceName("refs/remotes/"+branch))
	for _, r := range refs {
		if !strings.HasSuffix(r.Name().String(), peeled) && spec.Match(r.Name()) && slices.Contains(names, spec.Dst(r.Name())) {
			return get(r.Name()), nil
		}
	}
	return nil, nil
}

// peel 回傳 hash 的 commit；是 annotated tag 時找到它指向的 commit。
func peel(st *filesystem.Storage, hash plumbing.Hash) (*object.Commit, error) {
	for range 10 {
		o, err := object.GetObject(st, hash)
		if err != nil {
			return nil, err
		}
		switch o := o.(type) {
		case *object.Commit:
			return o, nil
		case *object.Tag:
			hash = o.Target
		default:
			return nil, errors.New("the reference does not point to a commit")
		}
	}
	return nil, errors.New("too many nested tags")
}

// clampTime 把 commit 的時間限制在 zip 可以表示的範圍內（runner 以 zip 送出檔案）。
func clampTime(t time.Time) time.Time {
	first, last := time.Date(1980, 1, 2, 0, 0, 0, 0, time.UTC), time.Date(2107, 1, 1, 0, 0, 0, 0, time.UTC)
	switch {
	case t.Before(first):
		return first
	case t.After(last):
		return last
	}
	return t.UTC()
}
