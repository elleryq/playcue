-- project 快照（internal/snapshot、ADR 0046）。

-- name: UseSnapshot :one
-- 回傳快照的 id，並更新最後使用的時間（最多每小時一次，避免每個 job 都改寫）。先鎖住資料列：正在刪除時等它結束，不會回傳
-- 已經刪除的快照。
WITH found AS (
    SELECT s.id FROM project_snapshots s WHERE s.project_id = $1 AND s.revision = $2 AND s.requirements = $3 FOR KEY SHARE
), used AS (
    UPDATE project_snapshots u SET last_used = now() FROM found
    WHERE u.id = found.id AND u.last_used < now() - interval '1 hour'
)
SELECT id FROM found;

-- name: FindRevisionSnapshot :one
-- 同一個 revision 任何一個快照的 requirements；原始碼相同，用來避免重新下載。
SELECT requirements FROM project_snapshots WHERE project_id = $1 AND revision = $2 ORDER BY last_used DESC, id DESC LIMIT 1;

-- name: DeleteSnapshot :exec
DELETE FROM project_snapshots WHERE project_id = $1 AND revision = $2 AND requirements = $3;

-- name: GetSnapshot :one
SELECT data, size, digest FROM project_snapshots WHERE id = $1;

-- name: CreateSnapshot :execrows
-- 相同的快照已經存在時不寫入（0 列）。
INSERT INTO project_snapshots (project_id, revision, requirements, data, size, digest)
VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (project_id, revision, requirements) DO NOTHING;

-- name: PruneSnapshots :execrows
-- 每個 project 保留目前使用的、最近使用的 @keep 個，以及最近一天內使用過的。每次最多刪除 @batch 個：每個 large object 佔用一個 lock。
DELETE FROM project_snapshots WHERE id IN (
    SELECT s.id FROM (
        SELECT p.id, p.last_used, row_number() OVER (PARTITION BY p.project_id ORDER BY p.last_used DESC, p.id DESC) AS n
        FROM project_snapshots p
    ) s
    WHERE s.n > @keep::bigint AND s.last_used < now() - interval '1 day'
        AND NOT EXISTS (SELECT FROM projects j JOIN project_snapshots c
            ON c.project_id = j.id AND c.revision = j.scm_revision AND c.requirements = j.requirements WHERE c.id = s.id)
    ORDER BY s.id LIMIT @batch::bigint
) AND last_used < now() - interval '1 day';
