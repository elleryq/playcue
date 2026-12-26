package snapshot

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/elleryq/playcue/internal/tempdir"
)

// defaultCacheSize 是 Cache 沒有設定大小時的上限。
const defaultCacheSize = 2 << 30

// Cache 把快照解開到本機磁碟並重複使用，可以同時在多個 goroutine 中使用。
type Cache struct {
	store Store
	dir   *tempdir.Dir
	max   int64

	mu      sync.Mutex
	entries map[int64]*entry // 以快照的 id 識別
	clock   int64            // 遞增，決定最久沒有使用的項目
	seq     int64            // 目錄名稱
}

type entry struct {
	ready chan struct{} // 解開完成（或失敗）時關閉
	err   error
	path  string
	size  int64
	refs  int
	used  int64
}

// NewCache 在 dir（空字串時是 os.TempDir）下建立快取的目錄。maxSize 是解開後的
// 總大小上限（位元組），0 時是 2 GiB；使用中的快照不會刪除，所以可能暫時超過。用完要呼叫 Close。
func NewCache(store Store, dir string, maxSize int64) (*Cache, error) {
	d, err := tempdir.New(dir)
	if err != nil {
		return nil, err
	}
	return &Cache{store: store, dir: d, max: cmp.Or(maxSize, defaultCacheSize), entries: map[int64]*entry{}}, nil
}

// Close 刪除快取的目錄。所有的 Dir 都要先 Close。
func (c *Cache) Close() error { return c.dir.Close() }

// Dir 是解開的快照，唯讀；使用期間不會被快取刪除，用完要呼叫 Close。
type Dir struct {
	root  *os.Root
	close func()
}

// FS 回傳快照的內容，實作 fs.ReadLinkFS。不會經由 symlink 讀到快照之外的檔案。
func (d *Dir) FS() fs.FS { return d.root.FS() }

// Close 結束使用。
func (d *Dir) Close() error {
	err := d.root.Close()
	d.close()
	return err
}

// Open 回傳快照的內容，不在本機時從 Store 取得。快照已被刪除時回傳 core.ErrNotFound，即使本機還有。
func (c *Cache) Open(ctx context.Context, k Key) (*Dir, error) {
	id, err := c.store.Use(ctx, k)
	if err != nil {
		return nil, err
	}
	for {
		e, load := c.acquire(id)
		if load {
			c.load(ctx, id, e)
		}
		select {
		case <-e.ready:
		case <-ctx.Done():
			c.release(e)
			return nil, ctx.Err()
		}
		if e.err == nil {
			root, err := os.OpenRoot(e.path)
			if err != nil {
				c.release(e)
				return nil, err
			}
			return &Dir{root: root, close: sync.OnceFunc(func() { c.release(e) })}, nil
		}
		c.release(e)
		// 負責取得的請求被取消時，等待的請求自己再試一次。
		canceled := errors.Is(e.err, context.Canceled) || errors.Is(e.err, context.DeadlineExceeded)
		if load || !canceled {
			return nil, e.err
		}
	}
}

// acquire 回傳 id 的項目並增加使用數；load 為 true 時由呼叫端呼叫 load。
func (c *Cache) acquire(id int64) (e *entry, load bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e = c.entries[id]
	if e == nil {
		c.seq++
		e = &entry{ready: make(chan struct{}), path: filepath.Join(c.dir.Path(), fmt.Sprint(c.seq))}
		c.entries[id] = e
		load = true
	}
	e.refs++
	c.clock++
	e.used = c.clock
	return e, load
}

func (c *Cache) release(e *entry) {
	c.mu.Lock()
	e.refs--
	paths := c.evict()
	c.mu.Unlock()
	for _, p := range paths { // 可能需要一段時間，不持有 mu
		_ = os.RemoveAll(p) // 失敗時 Close 會再刪除
	}
}

// load 取得快照並解開到 e.path。失敗時移除項目，之後的請求會重新取得。
func (c *Cache) load(ctx context.Context, id int64, e *entry) {
	size, err := c.fetch(ctx, id, e.path)
	c.mu.Lock()
	defer c.mu.Unlock()
	e.size, e.err = size, err
	if err != nil {
		delete(c.entries, id)
	}
	close(e.ready)
}

func (c *Cache) fetch(ctx context.Context, id int64, path string) (size int64, err error) {
	if err := os.Mkdir(path, 0o700); err != nil {
		return 0, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(path))
		}
	}()
	root, err := os.OpenRoot(path)
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	err = c.store.Get(ctx, id, func(r io.Reader) (err error) {
		size, err = unpack(root, r)
		return err
	})
	return size, err
}

// evict 移除最久沒有使用的快照，直到總大小不超過上限，回傳要刪除的目錄。呼叫端要持有 mu。
func (c *Cache) evict() (paths []string) {
	var total int64
	for _, e := range c.entries {
		total += e.size
	}
	for total > c.max {
		var oldest int64
		var found *entry
		for id, e := range c.entries {
			if e.refs == 0 && (found == nil || e.used < found.used) {
				oldest, found = id, e
			}
		}
		if found == nil {
			return paths
		}
		delete(c.entries, oldest)
		total -= found.size
		paths = append(paths, found.path)
	}
	return paths
}
