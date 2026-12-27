package job

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

const (
	// partitionLock 是建立分割時的 advisory lock，避免多個 worker 同時建立。
	partitionLock = 0x706c6179_6576 // "playev"
	// partitionLockTimeout 是刪除分割時等待鎖的時間：等待期間，之後的查詢與寫入也要等，所以很短；逾時就下一輪再試。
	partitionLockTimeout = "2s"
	partitionDate        = "20060102"
	cleanupBatch         = 1000
)

// partition 回傳 day（UTC）的分割名稱。
func partition(table string, day time.Time) string { return table + "_p" + day.Format(partitionDate) }

func dayOf(t time.Time) time.Time { return t.UTC().Truncate(24 * time.Hour) }

// PrepareEvents 建立工作 j 存放事件的分割，已經有時不做任何事。
func PrepareEvents(ctx context.Context, conn store.Conn, j Job) error {
	table, day := j.Type.EventTable(), dayOf(j.Created)
	name := partition(table, day)
	exists := func(q interface {
		QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	},
	) (ok bool, err error) {
		// 不以 to_regclass(name) 判斷：等待鎖之後，它可能仍使用等待之前的 catalog cache。
		err = q.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
			WHERE i.inhparent = to_regclass($1) AND c.relname = $2)`, table, name).Scan(&ok)
		return ok, err
	}
	if ok, err := exists(conn); err != nil || ok {
		return err
	}
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", int64(partitionLock)); err != nil {
			return err
		}
		if ok, err := exists(tx); err != nil || ok {
			return err
		}
		// 建立之後才附加：直接以 PARTITION OF 建立時，會鎖住整個資料表，擋住其他工作的讀寫。索引在附加時建立。
		const bound = "2006-01-02 00:00:00+00"
		_, err := tx.Exec(ctx, fmt.Sprintf(`CREATE TABLE %[1]s (LIKE %[2]s INCLUDING DEFAULTS INCLUDING CONSTRAINTS);
			ALTER TABLE %[2]s ATTACH PARTITION %[1]s FOR VALUES FROM ('%[3]s') TO ('%[4]s')`,
			name, table, day.Format(bound), day.AddDate(0, 0, 1).Format(bound)))
		return err
	})
}

// Cleaner 刪除超過保留天數的工作，以及已經沒有工作的事件分割。
type Cleaner struct {
	Conn   store.Conn
	Logger *slog.Logger
	// Retention 回傳保留天數（設定 JOB_RETENTION_DAYS），0 表示永久保留。回傳錯誤時不刪除工作。
	Retention func(ctx context.Context) (int64, error)
}

// Run 每隔 interval 清理一次，直到 ctx 取消（由負責者執行，ADR 0042）。失敗只記錄，下一輪再試。
func (c *Cleaner) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		jobs, partitions, err := c.Clean(ctx)
		if err != nil && ctx.Err() == nil {
			c.Logger.ErrorContext(ctx, "delete old jobs", "error", err)
		}
		if jobs > 0 || partitions > 0 {
			c.Logger.InfoContext(ctx, "deleted old jobs", "count", jobs, "event_partitions", partitions)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Clean 清理一次，回傳刪除的工作與分割的數量。
func (c *Cleaner) Clean(ctx context.Context) (jobs int64, partitions int, err error) {
	jobs, jobsErr := c.deleteJobs(ctx)
	for _, t := range []Type{TypeJob, TypeProjectUpdate, TypeAdHocCommand} {
		n, dropErr := c.dropPartitions(ctx, t)
		partitions += n
		err = errors.Join(err, dropErr)
	}
	return jobs, partitions, errors.Join(jobsErr, err)
}

func (c *Cleaner) deleteJobs(ctx context.Context) (total int64, err error) {
	days, err := c.Retention(ctx)
	if err != nil {
		return 0, fmt.Errorf("get retention: %w", err)
	}
	for days > 0 {
		n, err := db.New(c.Conn).DeleteOldJobs(ctx, db.DeleteOldJobsParams{Days: int32(days), Batch: cleanupBatch}) //nolint:gosec // 設定的上限在 int32 的範圍內
		total += n
		if err != nil || n < cleanupBatch {
			return total, err
		}
	}
	return total, nil
}

// dropPartitions 刪除已經沒有工作的分割。昨天與今天的保留：建立工作的交易可能還沒 commit。
func (c *Cleaner) dropPartitions(ctx context.Context, typ Type) (n int, err error) {
	table := typ.EventTable()
	rows, err := c.Conn.Query(ctx, `SELECT c.relname FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
		WHERE i.inhparent = to_regclass($1) ORDER BY 1`, table)
	if err != nil {
		return 0, err
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	for _, name := range names {
		day, parseErr := time.Parse(partitionDate, strings.TrimPrefix(name, table+"_p"))
		if parseErr != nil {
			continue // 不是 PrepareEvents 建立的
		}
		dropped, dropErr := c.dropPartition(ctx, typ, name, day)
		if errors.Is(dropErr, errPartitionInUse) {
			break // 等待鎖時會擋住其他的讀寫，不再嘗試其他的分割
		}
		if dropped {
			n++
		}
		err = errors.Join(err, dropErr)
	}
	return n, err
}

// errPartitionInUse 表示分割使用中，下一輪再試。
var errPartitionInUse = errors.New("partition is in use")

func (c *Cleaner) dropPartition(ctx context.Context, typ Type, name string, day time.Time) (dropped bool, err error) {
	err = pgx.BeginFunc(ctx, c.Conn, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT $2 < now() - interval '2 days' AND NOT EXISTS (
			SELECT FROM unified_jobs WHERE type = $1 AND created >= $2 AND created < $2 + interval '24 hours')`,
			string(typ), day).Scan(&dropped)
		if err != nil || !dropped {
			return err
		}
		_, err = tx.Exec(ctx, "SET LOCAL lock_timeout = '"+partitionLockTimeout+"'; DROP TABLE "+name)
		return err
	})
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "55P03" {
		return false, errPartitionInUse
	}
	return dropped && err == nil, err
}
