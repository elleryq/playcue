package snapshot

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/runner"
	"github.com/elleryq/playcue/internal/store/storetest/migrated"
)

var mtime = time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)

func content(extra string) fstest.MapFS {
	return fstest.MapFS{
		"project/site.yml": {Data: []byte("x" + extra), Mode: 0o644, ModTime: mtime},
		"project/run.sh":   {Data: []byte("#!/bin/sh"), Mode: 0o755, ModTime: mtime},
		"project/big":      {Data: bytes.Repeat([]byte("0123456789abcdef"), 200_000), Mode: 0o644, ModTime: mtime},
		"project/中文 檔名":    {Data: nil, Mode: 0o644, ModTime: mtime},
		"project/evil":     {Data: []byte("/etc/passwd"), Mode: 0o777 | fs.ModeSymlink},
		"project/empty":    {Mode: 0o755 | fs.ModeDir},
	}
}

func count(t *testing.T, pool *pgxpool.Pool, sql string) (n int64) {
	t.Helper()
	if err := pool.QueryRow(t.Context(), sql).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

const largeObjects = "SELECT count(*) FROM pg_largeobject_metadata"

func newCache(t *testing.T, s Store, size int64) *Cache {
	t.Helper()
	c, err := NewCache(s, t.TempDir(), size)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestRoundTrip(t *testing.T) {
	pool := migrated.NewPool(t)
	s := NewPostgres(pool)
	k := Key{ProjectID: 1, Revision: "r1"}
	c := newCache(t, s, 0)
	if _, err := c.Open(t.Context(), k); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("missing snapshot: %v", err)
	}
	for _, extra := range []string{"", "changed"} { // 第二次保留原本的
		if err := s.Put(t.Context(), k, content(extra)); err != nil {
			t.Fatal(err)
		}
	}
	d, err := c.Open(t.Context(), k)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	for name, f := range content("") {
		info, err := fs.Lstat(d.FS(), name)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if f.Mode.IsRegular() {
			b, err := fs.ReadFile(d.FS(), name)
			if err != nil || !bytes.Equal(b, f.Data) || info.Mode() != f.Mode || !info.ModTime().Equal(mtime) {
				t.Errorf("%s = %d bytes, %v, %v", name, len(b), info, err)
			}
		}
	}
	// symlink 不能讀到快照之外，送到執行節點時仍是 symlink。
	if _, err := fs.ReadFile(d.FS(), "project/evil"); err == nil {
		t.Error("the symlink was followed outside of the snapshot")
	}
	if err := runner.Transmit(io.Discard, runner.Job{PrivateDataDir: d.FS()}); err != nil {
		t.Errorf("transmit: %v", err)
	}
	if n := count(t, pool, largeObjects); n != 1 {
		t.Errorf("%d large objects", n)
	}
}

func TestConcurrentPut(t *testing.T) {
	pool := migrated.NewPool(t)
	s := NewPostgres(pool)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := s.Put(t.Context(), Key{ProjectID: 1, Revision: "r"}, content("")); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := count(t, pool, largeObjects); n != 1 {
		t.Errorf("%d large objects", n)
	}
}

func TestCorrupted(t *testing.T) {
	pool := migrated.NewPool(t)
	s := NewPostgres(pool)
	k := Key{ProjectID: 1, Revision: "r"}
	if err := s.Put(t.Context(), k, content("")); err != nil {
		t.Fatal(err)
	}
	c := newCache(t, s, 0)
	for _, sql := range []string{
		"UPDATE project_snapshots SET digest = '\\x00'",
		"SELECT lo_put(data, 100, '\\xffffffffffffffff') FROM project_snapshots",
	} {
		if _, err := pool.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Open(t.Context(), k); err == nil {
			t.Errorf("a corrupted snapshot was accepted after %s", sql)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(c.dir, "[0-9]*")); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

func TestPrune(t *testing.T) {
	pool := migrated.NewPool(t)
	s := NewPostgres(pool)
	small := fstest.MapFS{"a": {Data: []byte("a")}}
	for _, k := range []Key{{1, "a", ""}, {1, "b", ""}, {1, "c", ""}, {1, "c", "req"}, {2, "a", ""}} {
		if err := s.Put(t.Context(), k, small); err != nil {
			t.Fatal(err)
		}
	}
	prune := func(want int64) {
		t.Helper()
		if n, err := s.Prune(t.Context(), 2); err != nil || n != want {
			t.Errorf("prune = %d, %v, want %d", n, err, want)
		}
	}
	prune(0) // 剛使用過
	if _, err := pool.Exec(t.Context(), "UPDATE project_snapshots SET last_used = now() - interval '2 days' + id * interval '1 minute'"); err != nil {
		t.Fatal(err)
	}
	if err := s.Use(t.Context(), Key{1, "a", ""}); err != nil { // 最舊的，但又使用了
		t.Fatal(err)
	}
	prune(2) // 保留 a 與 c（req）
	for k, want := range map[Key]error{{1, "a", ""}: nil, {1, "c", "req"}: nil, {2, "a", ""}: nil, {1, "b", ""}: core.ErrNotFound, {1, "c", ""}: core.ErrNotFound} {
		if err := s.Use(t.Context(), k); !errors.Is(err, want) {
			t.Errorf("%v = %v, want %v", k, err, want)
		}
	}
	if n := count(t, pool, largeObjects); n != 3 {
		t.Errorf("%d large objects are left", n)
	}
}

// memory 是記憶體中的 Store。
type memory struct {
	gets  atomic.Int32
	block chan struct{}
}

func (*memory) Use(context.Context, Key) error              { return nil }
func (*memory) Put(context.Context, Key, fs.FS) error       { return nil }
func (*memory) Prune(context.Context, int64) (int64, error) { return 0, nil }
func (m *memory) Get(ctx context.Context, k Key, read func(io.Reader) error) error {
	m.gets.Add(1)
	if m.block != nil {
		select {
		case <-m.block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	var b bytes.Buffer
	if err := pack(&b, fstest.MapFS{"f": {Data: []byte(strings.Repeat(k.Revision, 100))}}); err != nil {
		return err
	}
	return read(&b)
}

func open(t *testing.T, c *Cache, rev string) *Dir {
	t.Helper()
	d, err := c.Open(t.Context(), Key{Revision: rev})
	if err != nil {
		t.Fatal(err)
	}
	if b, err := fs.ReadFile(d.FS(), "f"); err != nil || string(b) != strings.Repeat(rev, 100) {
		t.Fatalf("content of %s = %q, %v", rev, b, err)
	}
	return d
}

func TestCacheEviction(t *testing.T) {
	m := &memory{}
	c := newCache(t, m, 350) // 每個快照 100
	a := open(t, c, "a")
	for _, rev := range []string{"b", "c", "b"} {
		_ = open(t, c, rev).Close()
	}
	if n := m.gets.Load(); n != 3 {
		t.Errorf("%d downloads, want 3", n)
	}
	_ = open(t, c, "d").Close() // a 使用中，刪除 c 與 b 中較久沒有使用的 c
	if _, err := fs.ReadFile(a.FS(), "f"); err != nil {
		t.Errorf("a snapshot in use was deleted: %v", err)
	}
	if _, ok := c.entries[Key{Revision: "c"}]; ok {
		t.Error("c was not evicted")
	}
	if err := errors.Join(a.Close(), a.Close()); err != nil {
		t.Errorf("close twice: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(c.dir, "[0-9]*")); len(left) != 3 {
		t.Errorf("directories = %v", left)
	}
}

func TestCacheConcurrentOpen(t *testing.T) {
	m := &memory{block: make(chan struct{})}
	c := newCache(t, m, 0)
	ctx, cancel := context.WithCancel(t.Context())
	first := make(chan error, 1)
	go func() {
		_, err := c.Open(ctx, Key{Revision: "a"})
		first <- err
	}()
	for m.gets.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			d, err := c.Open(t.Context(), Key{Revision: "a"})
			if err != nil {
				t.Error(err)
				return
			}
			_ = d.Close()
		})
	}
	// 負責下載的請求取消時，其他請求接手。
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Errorf("first = %v", err)
	}
	close(m.block)
	wg.Wait()
	if n := m.gets.Load(); n != 2 {
		t.Errorf("%d downloads, want 2", n)
	}
}

func TestStaleCache(t *testing.T) {
	dir := t.TempDir()
	stale, empty := filepath.Join(dir, cachePrefix+"stale"), filepath.Join(dir, cachePrefix+"new")
	for _, d := range []string{stale, empty} {
		if err := os.MkdirAll(filepath.Join(d, "1"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(stale, lockName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := NewCache(&memory{}, dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewCache(&memory{}, dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{stale: false, empty: true, a.dir: true, b.dir: true} {
		if _, err := os.Stat(path); (err == nil) != want {
			t.Errorf("%s exists = %v, want %v", path, err == nil, want)
		}
	}
	if err := errors.Join(a.Close(), b.Close()); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(a.dir); err == nil {
		t.Error("the cache was not deleted")
	}
}
