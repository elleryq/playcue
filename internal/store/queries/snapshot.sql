-- project 快照（internal/snapshot、ADR 0046）。

-- name: UseSnapshot :one
-- 確認快照存在，並更新最後使用的時間（最多每小時一次，避免每個 job 都寫入）。
WITH used AS (
    UPDATE project_snapshots u SET last_used = now()
    WHERE u.project_id = $1 AND u.revision = $2 AND u.requirements = $3 AND u.last_used < now() - interval '1 hour'
)
SELECT EXISTS (SELECT 1 FROM project_snapshots s WHERE s.project_id = $1 AND s.revision = $2 AND s.requirements = $3);

-- name: GetSnapshot :one
SELECT data, size, digest FROM project_snapshots WHERE project_id = $1 AND revision = $2 AND requirements = $3;

-- name: CreateSnapshot :execrows
-- 相同的快照已經存在時不寫入（0 列）。
INSERT INTO project_snapshots (project_id, revision, requirements, data, size, digest)
VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (project_id, revision, requirements) DO NOTHING;

-- name: PruneSnapshots :execrows
-- 每個 project 保留最近使用的 @keep 個，以及最近一天內使用過的。
DELETE FROM project_snapshots WHERE id IN (
    SELECT s.id FROM (
        SELECT p.id, p.last_used, row_number() OVER (PARTITION BY p.project_id ORDER BY p.last_used DESC, p.id DESC) AS n
        FROM project_snapshots p
    ) s
    WHERE s.n > @keep::bigint AND s.last_used < now() - interval '1 day'
) AND last_used < now() - interval '1 day';
