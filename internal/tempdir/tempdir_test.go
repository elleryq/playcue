package tempdir

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestStale(t *testing.T) {
	base := t.TempDir()
	stale, fresh := filepath.Join(base, prefix+"stale"), filepath.Join(base, prefix+"fresh")
	for _, d := range []string{stale, fresh} {
		if err := os.MkdirAll(filepath.Join(d, "x"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(stale, lockName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := New(base)
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(base)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{stale: false, fresh: true, a.Path(): true, b.Path(): true} {
		if _, err := os.Stat(path); (err == nil) != want {
			t.Errorf("%s exists = %v, want %v", path, err == nil, want)
		}
	}
	if err := a.Close(); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(a.Path()); err == nil {
		t.Error("the directory was not deleted")
	}
	_ = b.Close()
}

// 同時建立時，清理不可以刪除其他人剛建立的目錄。
func TestConcurrentNew(t *testing.T) {
	base := t.TempDir()
	for range 100 {
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				d, err := New(base)
				if err != nil {
					t.Error(err)
					return
				}
				if err := os.WriteFile(filepath.Join(d.Path(), "f"), nil, 0o600); err != nil {
					t.Error(err)
				}
				_ = d.Close()
			})
		}
		wg.Wait()
	}
	if left, _ := os.ReadDir(base); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}
