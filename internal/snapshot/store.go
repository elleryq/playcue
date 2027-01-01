package snapshot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
	"github.com/elleryq/playcue/internal/tempdir"
)

// 快照的頂層目錄：原始碼，以及安裝 requirements.yml 的結果（名稱同 AWX，沒有安裝時沒有這個目錄）。
const (
	SourceDir      = "project"
	CollectionsDir = "requirements_collections"
	RolesDir       = "requirements_roles"
)

// Key 是快照的識別。相同的 Key 內容相同，只產生一次。
type Key struct {
	ProjectID int64
	// Revision 是完整的 commit SHA。
	Revision string
	// Requirements 是 requirements 內容的雜湊，沒有時是空字串。
	Requirements string
}

// Store 是各副本共用的快照儲存。快照不存在時回傳 core.ErrNotFound。
type Store interface {
	// Use 回傳快照的 id，並記下它正在使用，讓 Prune 保留它。刪除後重新產生的快照 id 不同，內容也可能不同（例如沒有
	// 固定版本的 collection）。
	Use(ctx context.Context, k Key) (id int64, err error)
	// Put 儲存 fsys 的內容，呼叫期間 fsys 不可以改變。相同的快照已經存在時保留原本的。
	Put(ctx context.Context, k Key, fsys fs.FS) error
	// Stage 儲存 fsys 的內容並回傳快照的 id，以 Activate 啟用之前不會被使用。一直沒有啟用的由 Prune 刪除。
	Stage(ctx context.Context, k Key, fsys fs.FS) (id int64, err error)
	// Activate 在交易 tx 中啟用 Stage 儲存的快照，取代 Key 相同的快照。使用中的內容不受影響。
	Activate(ctx context.Context, tx pgx.Tx, id int64) error
	// Find 回傳 project 在 revision 的任何一個快照，它們的原始碼相同。
	Find(ctx context.Context, projectID int64, revision string) (Key, error)
	// Get 把快照的封存檔交給 read，read 要讀到結尾。內容與儲存時不同時回傳錯誤，此時不可使用 read 的結果。
	Get(ctx context.Context, id int64, read func(io.Reader) error) error
	// Prune 刪除舊的快照，每個 project 保留最近使用的 keep 個，回傳刪除的數量。project 目前使用的與最近一天內使用過的
	// 一律保留。
	Prune(ctx context.Context, keep int64) (int64, error)
}

// Postgres 把快照存成 PostgreSQL 的 large object。
type Postgres struct {
	conn store.Conn
	// TempDir 是 Put 暫存封存檔的目錄，空字串時是 os.TempDir。
	TempDir string
}

// NewPostgres 建立 Postgres。
func NewPostgres(conn store.Conn) *Postgres { return &Postgres{conn: conn} }

var _ Store = (*Postgres)(nil)

// chunk 是每次讀寫 large object 的大小；每次都是一個來回。
const chunk = 1 << 20

// Use 實作 Store。
func (s *Postgres) Use(ctx context.Context, k Key) (int64, error) {
	id, err := db.New(s.conn).UseSnapshot(ctx, db.UseSnapshotParams(k))
	if errors.Is(err, pgx.ErrNoRows) {
		err = core.ErrNotFound
	}
	return id, err
}

// Put 實作 Store。先在本機寫好封存檔再上傳，避免打包期間佔用交易。
func (s *Postgres) Put(ctx context.Context, k Key, fsys fs.FS) error {
	if _, err := s.Use(ctx, k); !errors.Is(err, core.ErrNotFound) {
		return err
	}
	_, err := s.put(ctx, k, fsys, true)
	if errors.Is(err, errExists) {
		return nil
	}
	return err
}

// Stage 實作 Store。
func (s *Postgres) Stage(ctx context.Context, k Key, fsys fs.FS) (int64, error) {
	return s.put(ctx, k, fsys, false)
}

// Activate 實作 Store。新的快照有新的 id，Cache 因此不會使用舊的內容。
func (s *Postgres) Activate(ctx context.Context, tx pgx.Tx, id int64) error {
	q := db.New(tx)
	if err := q.DeleteReplacedSnapshot(ctx, id); err != nil {
		return fmt.Errorf("delete the replaced snapshot: %w", err)
	}
	n, err := q.ActivateSnapshot(ctx, id)
	if err != nil {
		return fmt.Errorf("activate snapshot: %w", err)
	}
	if n == 0 {
		return core.ErrNotFound
	}
	return nil
}

// Find 實作 Store。
func (s *Postgres) Find(ctx context.Context, projectID int64, revision string) (Key, error) {
	requirements, err := db.New(s.conn).FindRevisionSnapshot(ctx, db.FindRevisionSnapshotParams{ProjectID: projectID, Revision: revision})
	if errors.Is(err, pgx.ErrNoRows) {
		err = core.ErrNotFound
	}
	return Key{ProjectID: projectID, Revision: revision, Requirements: requirements}, err
}

// put 儲存快照並回傳 id。active 為 true 而相同的快照已經存在時回傳 errExists。
func (s *Postgres) put(ctx context.Context, k Key, fsys fs.FS, active bool) (id int64, err error) {
	tmp, err := tempdir.New(s.TempDir)
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, tmp.Close()) }()
	f, err := os.Create(filepath.Join(tmp.Path(), "snapshot.tar.gz"))
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	sum := sha256.New()
	if err := pack(io.MultiWriter(f, sum), fsys); err != nil {
		return 0, fmt.Errorf("pack snapshot: %w", err)
	}
	size, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}
	err = pgx.BeginFunc(ctx, s.conn, func(tx pgx.Tx) error {
		objects := tx.LargeObjects()
		oid, err := objects.Create(ctx, 0)
		if err != nil {
			return err
		}
		o, err := objects.Open(ctx, oid, pgx.LargeObjectModeWrite)
		if err != nil {
			return err
		}
		if err := copyChunks(o, f); err != nil {
			return err
		}
		id, err = db.New(tx).CreateSnapshot(ctx, db.CreateSnapshotParams{
			ProjectID: k.ProjectID, Revision: k.Revision, Requirements: k.Requirements,
			Data: pgtype.Uint32{Uint32: oid, Valid: true}, Size: size, Digest: sum.Sum(nil), Active: active,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			err = errExists // 其他副本剛存入相同的快照，放棄這次的 large object
		}
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("store snapshot: %w", err)
	}
	return id, nil
}

var errExists = errors.New("snapshot already exists")

// Get 實作 Store。讀取期間佔用一個交易。
func (s *Postgres) Get(ctx context.Context, id int64, read func(io.Reader) error) error {
	return pgx.BeginFunc(ctx, s.conn, func(tx pgx.Tx) error {
		row, err := db.New(tx).GetSnapshot(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return core.ErrNotFound
		}
		if err != nil {
			return err
		}
		objects := tx.LargeObjects()
		o, err := objects.Open(ctx, row.Data.Uint32, pgx.LargeObjectModeRead)
		if e, ok := errors.AsType[*pgconn.PgError](err); ok && e.Code == "42704" { // undefined_object
			return core.ErrNotFound // 查詢之後剛被刪除
		}
		if err != nil {
			return fmt.Errorf("open snapshot: %w", err)
		}
		r := &verifier{r: o, sum: sha256.New()}
		if err := read(r); err != nil {
			return fmt.Errorf("read snapshot: %w", err)
		}
		if err := copyChunks(io.Discard, r); err != nil {
			return fmt.Errorf("read snapshot: %w", err)
		}
		if r.size != row.Size || !bytes.Equal(r.sum.Sum(nil), row.Digest) {
			return errors.New("snapshot is corrupted: the content does not match its digest")
		}
		return nil
	})
}

// pruneBatch 是每個交易刪除的數量。
const pruneBatch = 100

// Prune 實作 Store。
func (s *Postgres) Prune(ctx context.Context, keep int64) (int64, error) {
	var total int64
	for {
		n, err := db.New(s.conn).PruneSnapshots(ctx, db.PruneSnapshotsParams{Keep: keep, Batch: pruneBatch})
		total += n
		if err != nil || n < pruneBatch {
			return total, err
		}
	}
}

// verifier 累計讀過的內容的大小與雜湊。
type verifier struct {
	r    io.Reader
	sum  hash.Hash
	size int64
	buf  []byte // 還沒有交出去的內容
	mem  [chunk]byte
}

func (v *verifier) Read(p []byte) (int, error) {
	if len(v.buf) == 0 {
		n, err := v.r.Read(v.mem[:])
		if n == 0 {
			return 0, err
		}
		v.buf = v.mem[:n]
		v.size += int64(n)
		v.sum.Write(v.buf)
	}
	n := copy(p, v.buf)
	v.buf = v.buf[n:]
	return n, nil
}

// copyChunks 同 io.Copy，但一律以 chunk 為單位：os.File 等的 WriteTo 會改用較小的緩衝區。
func copyChunks(w io.Writer, r io.Reader) error {
	_, err := io.CopyBuffer(struct{ io.Writer }{w}, struct{ io.Reader }{r}, make([]byte, chunk))
	return err
}

// Cleaner 刪除舊的快照。
type Cleaner struct {
	Store Store
	// Keep 回傳每個 project 保留的數量（設定 PROJECT_SNAPSHOT_RETENTION）。回傳錯誤時不刪除。
	Keep   func(ctx context.Context) (int64, error)
	Logger *slog.Logger
}

// Run 每隔 interval 清理一次，直到 ctx 取消（由負責者執行，ADR 0042）。失敗只記錄，下一輪再試。
func (c *Cleaner) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		keep, err := c.Keep(ctx)
		var n int64
		if err == nil {
			n, err = c.Store.Prune(ctx, keep)
		}
		if err != nil && ctx.Err() == nil {
			c.Logger.ErrorContext(ctx, "delete old project snapshots", "error", err)
		}
		if n > 0 {
			c.Logger.InfoContext(ctx, "deleted old project snapshots", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
