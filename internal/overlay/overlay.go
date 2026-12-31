// Package overlay 組合要送出或存成快照的目錄，不必複製檔案。
package overlay

import (
	"bytes"
	"cmp"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
	"time"
)

// FS 把多個檔案系統放在各自的頂層目錄之下（名稱 → 內容），可以有多層。
type FS map[string]fs.FS

var _ interface {
	fs.ReadDirFS
	fs.StatFS
	fs.ReadLinkFS
} = FS(nil)

// find 回傳 name 所在的檔案系統與其中的路徑，name 不可以是 "."。
func (o FS) find(op, name string) (fsys fs.FS, rest string, err error) {
	if !fs.ValidPath(name) {
		return nil, "", &fs.PathError{Op: op, Path: name, Err: fs.ErrInvalid}
	}
	top, rest, ok := strings.Cut(name, "/")
	if !ok {
		rest = "."
	}
	fsys, ok = o[top]
	if !ok {
		return nil, "", &fs.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
	}
	return fsys, rest, nil
}

// Open 實作 fs.FS。
func (o FS) Open(name string) (fs.File, error) {
	if name == "." {
		return &openDir{info: ".", entries: o.entries()}, nil
	}
	fsys, rest, err := o.find("open", name)
	if err != nil {
		return nil, err
	}
	if rest == "." { // 名稱與屬性要與 entries 相同
		entries, err := fs.ReadDir(fsys, ".")
		return &openDir{info: dirInfo(name), entries: entries}, err
	}
	return fsys.Open(rest)
}

// Stat 實作 fs.StatFS。
func (o FS) Stat(name string) (fs.FileInfo, error) { return o.info("stat", name, fs.Stat) }

// Lstat 實作 fs.ReadLinkFS。
func (o FS) Lstat(name string) (fs.FileInfo, error) { return o.info("lstat", name, fs.Lstat) }

func (o FS) info(op, name string, stat func(fs.FS, string) (fs.FileInfo, error)) (fs.FileInfo, error) {
	if name == "." {
		return dirInfo("."), nil
	}
	fsys, rest, err := o.find(op, name)
	if err != nil {
		return nil, err
	}
	if rest == "." {
		return dirInfo(name), nil
	}
	return stat(fsys, rest)
}

// ReadDir 實作 fs.ReadDirFS。
func (o FS) ReadDir(name string) ([]fs.DirEntry, error) {
	if name == "." {
		return o.entries(), nil
	}
	fsys, rest, err := o.find("readdir", name)
	if err != nil {
		return nil, err
	}
	return fs.ReadDir(fsys, rest)
}

// ReadLink 實作 fs.ReadLinkFS。
func (o FS) ReadLink(name string) (string, error) {
	fsys, rest, err := o.find("readlink", name)
	if err != nil {
		return "", err
	}
	return fs.ReadLink(fsys, rest)
}

func (o FS) entries() []fs.DirEntry {
	out := make([]fs.DirEntry, 0, len(o))
	for name := range o {
		out = append(out, fs.FileInfoToDirEntry(dirInfo(name)))
	}
	slices.SortFunc(out, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return out
}

// dirInfo 是頂層目錄，值是它的路徑。
type dirInfo string

func (d dirInfo) Name() string     { return path.Base(string(d)) }
func (dirInfo) Size() int64        { return 0 }
func (dirInfo) Mode() fs.FileMode  { return fs.ModeDir | 0o755 }
func (dirInfo) ModTime() time.Time { return time.Time{} }
func (dirInfo) IsDir() bool        { return true }
func (dirInfo) Sys() any           { return nil }

// openDir 是開啟的目錄。
type openDir struct {
	info    dirInfo
	entries []fs.DirEntry
}

func (d *openDir) Stat() (fs.FileInfo, error) { return d.info, nil }
func (*openDir) Close() error                 { return nil }
func (d *openDir) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: string(d.info), Err: fs.ErrInvalid}
}

func (d *openDir) ReadDir(n int) ([]fs.DirEntry, error) {
	if n <= 0 || n > len(d.entries) {
		if n > 0 && len(d.entries) == 0 {
			return nil, io.EOF
		}
		n = len(d.entries)
	}
	out := d.entries[:n]
	d.entries = d.entries[n:]
	return out, nil
}

// Files 是記憶體中只有檔案的目錄（名稱 → 檔案），空的是空目錄。
type Files map[string]File

// File 是 Files 中的檔案。
type File struct {
	Data []byte
	Mode fs.FileMode // 0 表示 0600
}

// Open 實作 fs.FS。
func (d Files) Open(name string) (fs.File, error) {
	if name == "." {
		root := &openDir{info: "."}
		for n, f := range d {
			root.entries = append(root.entries, fs.FileInfoToDirEntry(f.info(n)))
		}
		slices.SortFunc(root.entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
		return root, nil
	}
	f, ok := d[name]
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return &memFile{Reader: bytes.NewReader(f.Data), info: f.info(name)}, nil
}

func (f File) info(name string) fileInfo {
	return fileInfo{name: name, size: len(f.Data), mode: cmp.Or(f.Mode, 0o600)}
}

type memFile struct {
	*bytes.Reader
	info fileInfo
}

func (f *memFile) Stat() (fs.FileInfo, error) { return f.info, nil }
func (*memFile) Close() error                 { return nil }

type fileInfo struct {
	name string
	size int
	mode fs.FileMode
}

func (i fileInfo) Name() string      { return i.name }
func (i fileInfo) Size() int64       { return int64(i.size) }
func (i fileInfo) Mode() fs.FileMode { return i.mode }
func (fileInfo) ModTime() time.Time  { return time.Time{} }
func (fileInfo) IsDir() bool         { return false }
func (fileInfo) Sys() any            { return nil }
