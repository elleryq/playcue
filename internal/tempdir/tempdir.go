// Package tempdir 建立暫存目錄。行程異常結束（例如 OOM）時留下的目錄，由之後任何一次 New 刪除。
package tempdir

import (
	"cmp"
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

const (
	prefix   = "playcue-tmp-"
	lockName = ".lock"
)

// Dir 是使用中的暫存目錄，以檔案鎖標示；行程結束時由核心解除。
type Dir struct {
	path string
	lock *os.File
}

// New 在 base（空字串時是 os.TempDir）下建立目錄，並刪除沒有行程使用的。用完要呼叫 Close。
func New(base string) (*Dir, error) {
	base = cmp.Or(base, os.TempDir())
	removeStale(base)
	for {
		path, err := os.MkdirTemp(base, prefix+"*")
		if err != nil {
			return nil, err
		}
		f, err := os.OpenFile(filepath.Join(path, lockName), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304：路徑由這個套件產生
		if err != nil {
			return nil, errors.Join(err, os.RemoveAll(path))
		}
		ok, err := lock(f)
		if err != nil {
			return nil, errors.Join(err, f.Close(), os.RemoveAll(path))
		}
		if ok {
			return &Dir{path: path, lock: f}, nil
		}
		// 建立 lock 檔案之後、鎖住之前，被其他行程當作沒有使用的目錄刪除了。
		_ = f.Close()
	}
}

// Path 是目錄的路徑。
func (d *Dir) Path() string { return d.path }

// Close 刪除目錄。
func (d *Dir) Close() error { return errors.Join(os.RemoveAll(d.path), d.lock.Close()) }

// lock 鎖住 f。由其他行程使用，或 f 已經被刪除時 ok 為 false。
func lock(f *os.File) (ok bool, err error) {
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	mine, err := f.Stat()
	if err != nil {
		return false, err
	}
	now, err := os.Lstat(f.Name())
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil && os.SameFile(mine, now), err
}

// removeStale 刪除沒有行程使用的目錄。沒有 lock 檔案的可能是其他行程剛建立的，保留。無法刪除的（例如其他使用者的）
// 略過，不影響建立新的目錄。
func removeStale(base string) {
	paths, _ := filepath.Glob(filepath.Join(base, prefix+"*"))
	for _, p := range paths {
		f, err := os.OpenFile(filepath.Join(p, lockName), os.O_RDWR, 0) //nolint:gosec // G304：同上
		if err != nil {
			continue
		}
		if ok, err := lock(f); ok && err == nil {
			_ = os.RemoveAll(p)
		}
		_ = f.Close()
	}
}
