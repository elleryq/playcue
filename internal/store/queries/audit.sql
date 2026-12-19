-- 稽核紀錄（internal/audit、ADR 0033）。列表查詢以 internal/query 組成，不在這裡。

-- name: RecordActivity :execrows
-- 操作者當時的帳號與姓名在這裡讀出。actor_id 不是 NULL 但使用者不存在時不寫入（0 列）。
INSERT INTO activity_stream (
    operation, node, actor_id, actor_username, actor_first_name, actor_last_name,
    object_type, object_id, object_name, related_type, related_id, related_name,
    role_id, role_name, organization_ids, subject_user_id, changes
)
SELECT @operation, @node, u.id, u.username, u.first_name, u.last_name,
    @object_type, sqlc.narg(object_id), @object_name, sqlc.narg(related_type), sqlc.narg(related_id), sqlc.narg(related_name),
    sqlc.narg(role_id), sqlc.narg(role_name), @organization_ids::bigint[], sqlc.narg(subject_user_id), @changes
FROM (SELECT sqlc.narg(actor_id)::bigint AS id) a LEFT JOIN users u ON u.id = a.id
WHERE a.id IS NULL OR u.id IS NOT NULL;

-- name: TryLockActivityCleanup :one
-- 同一時間只有一個副本清理；鎖在交易結束時放開。
SELECT pg_try_advisory_xact_lock(@key::bigint);

-- name: DeleteOldActivity :execrows
-- 刪除一批超過保留天數的紀錄，由舊到新。
DELETE FROM activity_stream WHERE id IN (
    SELECT a.id FROM activity_stream a WHERE a.timestamp < now() - make_interval(days => @days::integer)
    ORDER BY a.timestamp LIMIT @batch
);
