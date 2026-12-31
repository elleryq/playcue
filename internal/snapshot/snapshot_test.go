package snapshot

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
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

// newPool 建立有兩個 project（id 為 1 與 2）的資料庫。
func newPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := migrated.NewPool(t)
	if _, err := pool.Exec(t.Context(), `WITH o AS (INSERT INTO organizations (name) VALUES ('snapshots') RETURNING id)
		INSERT INTO projects (id, name, organization_id, scm_url) SELECT g, g::text, o.id, 'https://example.com/r.git' FROM o, generate_series(1, 2) g`); err != nil {
		t.Fatal(err)
	}
	return pool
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
	pool := newPool(t)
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
	pool := newPool(t)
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
	pool := newPool(t)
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
	if left, _ := filepath.Glob(filepath.Join(c.dir.Path(), "[0-9]*")); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

func TestPrune(t *testing.T) {
	pool := newPool(t)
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
	if _, err := s.Use(t.Context(), Key{1, "a", ""}); err != nil { // 最舊的，但又使用了
		t.Fatal(err)
	}
	prune(2) // 保留 a 與 c（req）
	for k, want := range map[Key]error{{1, "a", ""}: nil, {1, "c", "req"}: nil, {2, "a", ""}: nil, {1, "b", ""}: core.ErrNotFound, {1, "c", ""}: core.ErrNotFound} {
		if _, err := s.Use(t.Context(), k); !errors.Is(err, want) {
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

func (*memory) Use(_ context.Context, k Key) (int64, error) { return int64(k.Revision[0]), nil }
func (*memory) Put(context.Context, Key, fs.FS) error       { return nil }
func (*memory) Stage(context.Context, Key, fs.FS) (int64, error) {
	return 0, errors.ErrUnsupported
}
func (*memory) Activate(context.Context, pgx.Tx, int64) error { return errors.ErrUnsupported }
func (*memory) Find(context.Context, int64, string) (Key, error) {
	return Key{}, core.ErrNotFound
}
func (*memory) Prune(context.Context, int64) (int64, error) { return 0, nil }
func (m *memory) Get(ctx context.Context, id int64, read func(io.Reader) error) error {
	m.gets.Add(1)
	if m.block != nil {
		select {
		case <-m.block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	var b bytes.Buffer
	if err := pack(&b, fstest.MapFS{"f": {Data: []byte(strings.Repeat(string(rune(id)), 100))}}); err != nil {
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
	c := newCache(t, m, 7*blockSize) // 每個快照 2 個區塊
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
	if _, ok := c.entries['c']; ok {
		t.Error("c was not evicted")
	}
	if err := errors.Join(a.Close(), a.Close()); err != nil {
		t.Errorf("close twice: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(c.dir.Path(), "[0-9]*")); len(left) != 3 {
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

// 等待刪除結束，不回傳已經刪除的快照；重新產生的快照不使用舊的快取。
func TestReplaced(t *testing.T) {
	pool := newPool(t)
	s := NewPostgres(pool)
	k := Key{ProjectID: 1, Revision: "r"}
	put := func(text string) {
		t.Helper()
		if err := s.Put(t.Context(), k, fstest.MapFS{"f": {Data: []byte(text)}}); err != nil {
			t.Fatal(err)
		}
	}
	c := newCache(t, s, 0)
	check := func(want string) {
		t.Helper()
		d, err := c.Open(t.Context(), k)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = d.Close() }()
		if b, err := fs.ReadFile(d.FS(), "f"); err != nil || string(b) != want {
			t.Errorf("content = %q, %v, want %q", b, err, want)
		}
	}
	put("old")
	check("old")
	old, err := s.Use(t.Context(), k)
	if err != nil {
		t.Fatal(err)
	}

	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), "DELETE FROM project_snapshots"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Go(func() { put("new") })
	for count(t, pool, "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'") == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	check("new")
	if err := s.Get(t.Context(), old, func(io.Reader) error { return nil }); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("deleted snapshot: %v", err)
	}
}

// 還沒啟用的快照不會被使用，啟用時取代原本的；沒有啟用的在一天之後刪除。
func TestStage(t *testing.T) {
	pool := newPool(t)
	s := NewPostgres(pool)
	k := Key{ProjectID: 1, Revision: "r", Requirements: "q"}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	stage := func(k Key) int64 {
		t.Helper()
		id, err := s.Stage(t.Context(), k, fstest.MapFS{"f": {Data: []byte("x")}})
		must(err)
		return id
	}
	activate := func(id int64) error {
		return pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error { return s.Activate(t.Context(), tx, id) })
	}
	first := stage(k)
	if _, err := s.Use(t.Context(), k); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("use before activation: %v", err)
	}
	if _, err := s.Find(t.Context(), 1, "r"); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("find before activation: %v", err)
	}
	must(activate(first))
	second, left := stage(k), stage(k)
	other := stage(Key{ProjectID: 1, Revision: "other"})
	must(activate(other))
	if id, err := s.Use(t.Context(), k); err != nil || id != first {
		t.Errorf("use = %d, %v, want %d", id, err, first)
	}
	must(activate(second))
	must(activate(second)) // 重試
	if id, err := s.Use(t.Context(), k); err != nil || id != second {
		t.Errorf("use = %d, %v, want %d", id, err, second)
	}
	if err := activate(first); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("activate a deleted snapshot: %v", err)
	}
	prune := func(want int64) {
		t.Helper()
		if n, err := s.Prune(t.Context(), 10); err != nil || n != want {
			t.Errorf("prune = %d, %v, want %d", n, err, want)
		}
	}
	prune(0)
	_, err := pool.Exec(t.Context(), "UPDATE project_snapshots SET last_used = now() - interval '2 days' WHERE id = $1", left)
	must(err)
	prune(1)
	if n := count(t, pool, largeObjects); n != 2 {
		t.Errorf("%d large objects are left, want 2", n)
	}
}

func TestPruneBatches(t *testing.T) {
	pool := newPool(t)
	const n = 2*pruneBatch + 5
	if _, err := pool.Exec(t.Context(), `INSERT INTO project_snapshots (project_id, revision, requirements, data, size, digest, last_used)
		SELECT 1, g::text, '', lo_from_bytea(0, 'x'), 1, 'x', now() - interval '2 days' FROM generate_series(1, $1::int) g`, n); err != nil {
		t.Fatal(err)
	}
	if got, err := NewPostgres(pool).Prune(t.Context(), 1); err != nil || got != n-1 {
		t.Errorf("prune = %d, %v", got, err)
	}
	if left := count(t, pool, largeObjects); left != 1 {
		t.Errorf("%d large objects are left", left)
	}
}
