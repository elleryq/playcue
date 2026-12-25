-- worker 行程的登記與心跳（internal/worker、ADR 0042）。時間一律以資料庫的時鐘計算。

-- name: RegisterWorker :one
-- duplicates 是同名而且還沒有失聯的其他 worker 數量（不含這次新增的）。
INSERT INTO workers (name) VALUES (@name)
RETURNING id, (
    SELECT count(*) FROM workers w
    WHERE w.name = @name AND w.last_heartbeat >= now() - make_interval(secs => @timeout_seconds::double precision)
)::bigint AS duplicates;

-- name: TouchWorker :execrows
-- 0 列表示已被判定失聯並刪除。
UPDATE workers SET last_heartbeat = now() WHERE id = @id;

-- name: DeleteWorker :exec
DELETE FROM workers WHERE id = @id;

-- name: CheckWorkers :one
-- 確認資料庫可以寫入，並回傳它的時間，作為這一輪判定失聯的基準。
INSERT INTO worker_checks (checked) VALUES (now())
ON CONFLICT (singleton) DO UPDATE SET checked = EXCLUDED.checked
RETURNING checked;

-- name: ListLostWorkers :many
SELECT id FROM workers WHERE last_heartbeat < @before ORDER BY id;

-- name: LockLostWorker :one
-- 鎖住並重新確認仍然失聯；已恢復心跳、已刪除或正由其他交易處理時沒有資料列。
SELECT id, name, started, last_heartbeat FROM workers
WHERE id = @id AND last_heartbeat < @before
FOR UPDATE SKIP LOCKED;
