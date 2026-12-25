package auth

import (
	"context"
	"testing"
)

// 過期的 session 與 token 分批刪除（超過一批也全部刪除，還沒過期的保留）；其他副本正在清理
// （持有 advisory lock）時不刪除，由它繼續（#34）。
func TestDeleteExpiredInBatches(t *testing.T) {
	ctx := t.Context()
	pool, users := newDB(t)
	u := newUser(t, users, "alice")
	const expired = cleanupBatch*2 + 5
	for _, c := range []struct {
		name   string
		insert string
		table  string
		// lockOne 鎖住一筆過期的資料列；空字串表示以 expires 欄位選擇。
		lockOne string
		lockID  int64
		remove  func(context.Context) (int64, error)
	}{
		{
			"sessions",
			`INSERT INTO sessions (key_hash, user_id, expires)
			 SELECT sha256(i::text::bytea), $1::bigint, now() - make_interval(secs => i) FROM generate_series(1, $2::int) i
			 UNION ALL SELECT 'valid', $1::bigint, now() + interval '1 hour'`,
			"sessions", "", sessionCleanupLockID, NewSessions(pool, false).DeleteExpired,
		},
		{
			"tokens",
			`INSERT INTO tokens (token_hash, user_id, expires)
			 SELECT sha256(i::text::bytea), $1::bigint, now() - make_interval(secs => i) FROM generate_series(1, $2::int) i
			 UNION ALL SELECT 'valid', $1::bigint, now() + interval '1 hour'`,
			"tokens", "", tokenCleanupLockID, NewTokens(pool, nil).DeleteExpired,
		},
		{
			// 最後一次失敗超過 15 分鐘、沒有鎖定（或鎖定也已超過 15 分鐘）的計數（ADR 0041）。保留的是鎖定 5 分鐘前
			// 才結束的計數（還在重新計算的期間內）。表中沒有使用者，以 WHERE 用掉 $1。
			"auth_failures",
			`INSERT INTO auth_failures (key_hash, failures, last_failure, locked_until)
			 SELECT sha256(i::text::bytea), 1, now() - interval '16 minutes' - make_interval(secs => i),
			        CASE WHEN i % 2 = 0 THEN now() - interval '16 minutes' END
			 FROM generate_series(1, $2::int) i WHERE $1::bigint IS NOT NULL
			 UNION ALL SELECT 'valid', 5, now() - interval '20 minutes', now() - interval '5 minutes'`,
			"auth_failures", "SELECT 1 FROM auth_failures WHERE key_hash <> 'valid' ORDER BY last_failure LIMIT 1 FOR UPDATE",
			authFailureCleanupLockID, NewLimiter(pool, nil).DeleteExpired,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := pool.Exec(ctx, c.insert, u.ID, expired); err != nil {
				t.Fatal(err)
			}
			count := func() (n int) {
				t.Helper()
				if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+c.table).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}

			// 其他副本持有 lock：不刪除。
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", c.lockID); err != nil {
				t.Fatal(err)
			}
			if n, err := c.remove(ctx); err != nil || n != 0 {
				t.Errorf("DeleteExpired while locked = %d, %v", n, err)
			}
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if got := count(); got != expired+1 {
				t.Errorf("rows after locked cleanup = %d, want %d", got, expired+1)
			}

			// 其他交易鎖住的過期資料略過，其餘全部刪除；放開後下一輪刪除。
			tx, err = pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			lockOne := c.lockOne
			if lockOne == "" {
				lockOne = "SELECT 1 FROM " + c.table + " WHERE expires <= now() ORDER BY expires LIMIT 1 FOR UPDATE"
			}
			if _, err := tx.Exec(ctx, lockOne); err != nil {
				_ = tx.Rollback(ctx)
				t.Fatal(err)
			}
			if n, err := c.remove(ctx); err != nil || n != expired-1 {
				t.Errorf("DeleteExpired with a locked row = %d, %v; want %d", n, err, expired-1)
			}
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if got := count(); got != 2 {
				t.Errorf("rows after cleanup = %d, want 2 (the locked and the valid one)", got)
			}
			if n, err := c.remove(ctx); err != nil || n != 1 {
				t.Errorf("DeleteExpired after unlock = %d, %v; want 1", n, err)
			}
			if got := count(); got != 1 {
				t.Errorf("rows after cleanup = %d, want 1 (the valid one)", got)
			}
		})
	}
}
