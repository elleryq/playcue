-- project 快照（internal/snapshot、ADR 0046）。

-- name: UseSnapshot :one
-- 回傳快照的 id，並更新最後使用的時間（最多每小時一次，避免每個 job 都改寫）。先鎖住資料列：正在刪除時等它結束，不會回傳
-- 已經刪除的快照。
WITH found AS (
    SELECT s.id FROM project_snapshots s WHERE s.project_id = $1 AND s.revision = $2 AND s.requirements = $3 AND s.active FOR KEY SHARE
), used AS (
    UPDATE project_snapshots u SET last_used = now() FROM found
    WHERE u.id = found.id AND u.last_used < now() - interval '1 hour'
)
SELECT id FROM found;

-- name: FindRevisionSnapshot :one
-- 同一個 revision 任何一個快照的 requirements；原始碼相同，用來避免重新下載。
SELECT requirements FROM project_snapshots WHERE project_id = $1 AND revision = $2 AND active ORDER BY last_used DESC, id DESC LIMIT 1;

-- name: DeleteReplacedSnapshot :exec
-- 刪除 @id 啟用之後要取代的快照。
DELETE FROM project_snapshots o USING project_snapshots n
WHERE n.id = @id AND o.id <> n.id AND o.active
    AND o.project_id = n.project_id AND o.revision = n.revision AND o.requirements = n.requirements;

-- name: ActivateSnapshot :execrows
UPDATE project_snapshots SET active = true, last_used = now() WHERE id = @id;

-- name: GetSnapshot :one
SELECT data, size, digest FROM project_snapshots WHERE id = $1;

-- name: CreateSnapshot :one
-- active 為 true 而相同的快照已經存在時不寫入（沒有資料列）。
INSERT INTO project_snapshots (project_id, revision, requirements, data, size, digest, active)
VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (project_id, revision, requirements) WHERE active DO NOTHING
RETURNING id;

-- name: PruneSnapshots :execrows
-- 每個 project 保留目前使用的、還沒結束的 job 要使用的、最近使用的 @keep 個，以及最近一天內使用過的。超過一天還沒啟用的是 update 中斷時留下的。每次最多刪除 @batch 個：每個 large object 佔用一個 lock。
DELETE FROM project_snapshots WHERE id IN (
    SELECT s.id FROM (
        SELECT p.id, p.last_used, p.active, row_number() OVER (PARTITION BY p.project_id, p.active ORDER BY p.last_used DESC, p.id DESC) AS n
        FROM project_snapshots p
    ) s
    WHERE (s.n > @keep::bigint OR NOT s.active) AND s.last_used < now() - interval '1 day'
        AND NOT EXISTS (SELECT FROM projects j JOIN project_snapshots c
            ON c.project_id = j.id AND c.revision = j.scm_revision AND c.requirements = j.requirements AND c.active WHERE c.id = s.id)
        AND NOT EXISTS (SELECT FROM jobs r JOIN unified_jobs a ON a.id = r.id JOIN project_updates u ON u.id = r.project_update_id
            JOIN project_snapshots c ON c.project_id = u.project_id AND c.revision = u.scm_revision AND c.requirements = u.requirements
            WHERE c.id = s.id AND a.status IN ('new', 'pending', 'waiting', 'running'))
    ORDER BY s.id LIMIT @batch::bigint
) AND last_used < now() - interval '1 day';
