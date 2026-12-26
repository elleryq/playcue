package project

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
)

const (
	// maxTreeDepth 是目錄的層數上限。
	maxTreeDepth = 200
	// maxSubmoduleDepth 是 submodule 的層數上限。
	maxSubmoduleDepth = 10
	// maxLink 是 symlink 目標的長度上限（Linux 的 PATH_MAX）。
	maxLink = 4096
	// maxGitmodules 是 .gitmodules 的大小上限。
	maxGitmodules = 1 << 20
)

// writer 把 git 的 tree 寫到目錄。直接從 git 物件寫出，不使用 go-git 的 worktree：不需要 index 與 .git，並限制大小。
// tree 的內容不可信任，以 os.Root 確保不會寫到目錄之外。
type writer struct {
	fetcher *Fetcher
	root    *os.Root
	mtime   time.Time
	// size 與 files 是剩下可以寫入的大小與數量。
	size  int64
	files int
}

// link 是 tree 中的 submodule。
type link struct{ path, commit string }

// commit 把 c 的內容寫到 dir，再取得它的 submodule。r 與 a 是 c 來自的遠端與憑證。
func (w *writer) commit(ctx context.Context, r remote, a Auth, c *object.Commit, dir string, depth int) error {
	tree, err := c.Tree()
	if err != nil {
		return err
	}
	var links []link
	if err := w.tree(ctx, tree, dir, 0, &links); err != nil {
		return err
	}
	if len(links) == 0 {
		return nil
	}
	modules, err := readModules(tree)
	if err != nil || modules == nil { // 沒有 .gitmodules 時是空的目錄，同 git
		return err
	}
	if depth >= maxSubmoduleDepth {
		return errors.New("submodules are nested too deeply")
	}
	for _, l := range links {
		if err := w.submodule(ctx, r, a, modules, l, dir, depth); err != nil {
			return fmt.Errorf("submodule %s: %w", l.path, err)
		}
	}
	return nil
}

func (w *writer) submodule(ctx context.Context, r remote, a Auth, modules map[string]string, l link, dir string, depth int) (err error) {
	rel := l.path
	if dir != "." {
		rel = strings.TrimPrefix(l.path, dir+"/")
	}
	raw, ok := modules[rel]
	if !ok {
		return errors.New("no URL found in .gitmodules")
	}
	sub, err := r.submodule(raw)
	if err != nil {
		return err
	}
	a = r.authFor(sub, a)
	s, err := w.fetcher.open(sub, a)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, s.close()) }()
	c, err := s.fetch(ctx, l.commit, "")
	if err != nil {
		return err
	}
	return w.commit(ctx, sub, a, c, l.path, depth+1)
}

func readModules(tree *object.Tree) (map[string]string, error) {
	f, err := tree.File(".gitmodules")
	if errors.Is(err, object.ErrFileNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if f.Size > maxGitmodules {
		return nil, errors.New(".gitmodules is too large")
	}
	content, err := f.Contents()
	if err != nil {
		return nil, err
	}
	m := config.NewModules()
	if err := m.Unmarshal([]byte(content)); err != nil {
		return nil, fmt.Errorf("parse .gitmodules: %w", err)
	}
	out := map[string]string{}
	for _, s := range m.Submodules {
		out[path.Clean(s.Path)] = s.URL
	}
	return out, nil
}

func (w *writer) tree(ctx context.Context, t *object.Tree, dir string, depth int, links *[]link) error {
	if depth > maxTreeDepth {
		return errors.New("directories are nested too deeply")
	}
	for i := range t.Entries {
		e := &t.Entries[i]
		if err := ctx.Err(); err != nil {
			return err
		}
		name := path.Join(dir, e.Name)
		if err := checkName(e.Name); err != nil {
			return fmt.Errorf("%q: %w", name, err)
		}
		if w.files--; w.files < 0 {
			return errors.New("the repository has too many files")
		}
		if err := w.entry(ctx, t, e, name, depth, links); err != nil {
			return err
		}
	}
	return nil
}

func (w *writer) entry(ctx context.Context, t *object.Tree, e *object.TreeEntry, name string, depth int, links *[]link) error {
	switch e.Mode {
	case filemode.Dir:
		if err := w.root.Mkdir(name, 0o755); err != nil {
			return err
		}
		sub, err := t.Tree(e.Name)
		if err != nil {
			return fmt.Errorf("read tree %s: %w", name, err)
		}
		return w.tree(ctx, sub, name, depth+1, links)
	case filemode.Submodule:
		*links = append(*links, link{name, e.Hash.String()})
		return w.root.Mkdir(name, 0o755)
	case filemode.Regular, filemode.Deprecated, filemode.Executable, filemode.Symlink:
		f, err := t.TreeEntryFile(e)
		if err != nil {
			return fmt.Errorf("read file %s: %w", name, err)
		}
		if w.size -= f.Size; w.size < 0 {
			return errors.New("the repository is too large")
		}
		if e.Mode == filemode.Symlink {
			return w.symlink(f, name)
		}
		return w.file(f, name, e.Mode)
	}
	return fmt.Errorf("%s: unsupported file mode %s", name, e.Mode)
}

func (w *writer) symlink(f *object.File, name string) error {
	if f.Size > maxLink {
		return fmt.Errorf("%s: symlink target is too long", name)
	}
	to, err := f.Contents()
	if err != nil {
		return err
	}
	return w.root.Symlink(to, name)
}

func (w *writer) file(f *object.File, name string, mode filemode.FileMode) (err error) {
	perm := os.FileMode(0o644)
	if mode == filemode.Executable {
		perm = 0o755
	}
	in, err := f.Reader()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, in.Close()) }()
	out, err := w.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err := errors.Join(err, out.Close()); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	t := clampTime(w.mtime)
	return w.root.Chtimes(name, t, t)
}

// checkName 檢查 tree 中的一個名稱。git 不會產生這些名稱，但惡意的 repo 可以。
func checkName(name string) error {
	switch {
	case name == "" || name == "." || name == ".." || strings.EqualFold(name, ".git") || strings.ContainsAny(name, "/\x00"):
		return errors.New("invalid file name")
	case !utf8.ValidString(name): // io/fs 不接受，之後無法送到執行節點
		return errors.New("file names must be valid UTF-8")
	}
	return nil
}
