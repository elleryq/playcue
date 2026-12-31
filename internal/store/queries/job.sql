-- unified job 的狀態轉換與排程（internal/core/job、internal/scheduler、ADR 0047）。

-- name: CreateUnifiedJob :one
INSERT INTO unified_jobs (type, name, description, launch_type, organization_id, created_by_id, modified_by_id)
VALUES (@type, @name, @description, @launch_type, @organization_id, sqlc.narg('actor_id'), sqlc.narg('actor_id'))
RETURNING *;

-- name: GetUnifiedJob :one
SELECT * FROM unified_jobs WHERE id = @id;

-- name: LockUnifiedJob :one
SELECT * FROM unified_jobs WHERE id = @id FOR UPDATE;

-- name: QueueUnifiedJob :execrows
UPDATE unified_jobs SET status = 'pending', modified = now() WHERE id = @id AND status = 'new';

-- name: CancelUnstartedJob :one
-- 還沒有開始執行的工作直接取消。
UPDATE unified_jobs SET status = 'canceled', cancel_flag = true, canceled_on = now(), finished = now(), modified = now(),
    worker_id = NULL, job_explanation = ''
WHERE id = @id AND status IN ('new', 'pending', 'waiting')
RETURNING *;

-- name: RequestJobCancel :one
UPDATE unified_jobs SET cancel_flag = true, canceled_on = now(), modified = now()
WHERE id = @id AND status = 'running' AND NOT cancel_flag
RETURNING *;

-- name: LockScheduling :exec
-- 兩個負責者短暫重疊時，避免同時指派而超過並行上限。
SELECT pg_advisory_xact_lock(@key);

-- name: ListAssignedJobs :many
SELECT execution_node, worker_id::bigint AS worker_id FROM unified_jobs WHERE status IN ('waiting', 'running');

-- name: ListSchedulableWorkers :many
-- FOR KEY SHARE 讓登記在指派完成之前不會被刪除。
SELECT id, name, execution_nodes FROM workers
WHERE execution_nodes <> '{}' AND last_heartbeat > now() - make_interval(secs => @max_age_seconds::double precision)
ORDER BY id FOR KEY SHARE;

-- name: LockPendingJobs :many
-- 不包含要等待其他工作的，條件與 ListBlockedJobs 相同。
SELECT * FROM unified_jobs j WHERE j.status = 'pending'
    AND NOT EXISTS (SELECT FROM unified_job_dependencies d JOIN unified_jobs b ON b.id = d.depends_on_id
        WHERE d.job_id = j.id AND b.status NOT IN ('successful', 'failed', 'error', 'canceled'))
    AND NOT EXISTS (SELECT FROM project_updates u JOIN project_updates e ON e.project_id = u.project_id AND e.id < u.id
        JOIN unified_jobs b ON b.id = e.id
        WHERE u.id = j.id AND b.status IN ('new', 'pending', 'waiting', 'running'))
    AND NOT EXISTS (SELECT FROM jobs r JOIN jobs e ON e.job_template_id = r.job_template_id AND e.id <> r.id
        JOIN unified_jobs b ON b.id = e.id
        WHERE r.id = j.id AND NOT r.allow_simultaneous
            AND (b.status IN ('waiting', 'running') OR b.status IN ('new', 'pending') AND b.id < j.id))
ORDER BY j.id LIMIT @max_jobs FOR UPDATE SKIP LOCKED;

-- name: ListBlockedJobs :many
-- 要等待其他工作的工作：相依的工作還沒結束，同一個 project 有較早的 update（ADR 0052），或同一個
-- job template 有其他 job 而沒有設定 allow_simultaneous（ADR 0053）。
SELECT DISTINCT ON (x.job_id) x.job_id::bigint AS id, x.blocker_id::bigint AS blocker_id, x.blocker_type::text AS blocker_type FROM (
    SELECT j.id AS job_id, b.id AS blocker_id, b.type AS blocker_type
    FROM unified_jobs j JOIN unified_job_dependencies d ON d.job_id = j.id JOIN unified_jobs b ON b.id = d.depends_on_id
    WHERE j.status = 'pending' AND b.status NOT IN ('successful', 'failed', 'error', 'canceled')
    UNION ALL
    SELECT j.id, b.id, b.type
    FROM unified_jobs j JOIN project_updates u ON u.id = j.id
        JOIN project_updates e ON e.project_id = u.project_id AND e.id < u.id JOIN unified_jobs b ON b.id = e.id
    WHERE j.status = 'pending' AND b.status IN ('new', 'pending', 'waiting', 'running')
    UNION ALL
    SELECT j.id, b.id, b.type
    FROM unified_jobs j JOIN jobs r ON r.id = j.id
        JOIN jobs e ON e.job_template_id = r.job_template_id AND e.id <> r.id JOIN unified_jobs b ON b.id = e.id
    WHERE j.status = 'pending' AND NOT r.allow_simultaneous
        AND (b.status IN ('waiting', 'running') OR b.status IN ('new', 'pending') AND b.id < j.id)
) x ORDER BY x.job_id, x.blocker_id;

-- name: FailDependentJobs :many
-- 相依的工作沒有成功時不能執行；說明同 AWX。
UPDATE unified_jobs j SET status = 'failed', finished = now(), modified = now(), job_explanation =
    'Previous Task Failed: {"job_type": "' || b.dep_type || '", "job_name": "' || b.dep_name || '", "job_id": "' || b.dep_id || '"}'
FROM (
    SELECT DISTINCT ON (d.job_id) d.job_id, u.id AS dep_id, u.type AS dep_type, u.name AS dep_name
    FROM unified_job_dependencies d JOIN unified_jobs u ON u.id = d.depends_on_id
    WHERE u.status IN ('failed', 'error', 'canceled') ORDER BY d.job_id, u.id
) b
WHERE b.job_id = j.id AND j.status = 'pending'
RETURNING j.id;

-- name: AddJobDependency :exec
INSERT INTO unified_job_dependencies (job_id, depends_on_id) VALUES (@job_id, @depends_on_id) ON CONFLICT DO NOTHING;

-- name: SetJobExecutionEnvironment :execrows
UPDATE unified_jobs j SET execution_environment_id = (SELECT e.id FROM execution_environments e WHERE e.id = @execution_environment_id::bigint)
WHERE j.id = @id AND j.status = 'running' AND j.worker_id = @worker_id::bigint;

-- name: DeleteUnifiedJob :execrows
DELETE FROM unified_jobs WHERE id = @id;

-- name: AssignJob :exec
UPDATE unified_jobs SET status = 'waiting', worker_id = @worker_id::bigint, controller_node = @controller_node,
    execution_node = @execution_node, job_explanation = '', modified = now()
WHERE id = @id;

-- name: ExplainPendingJobs :exec
-- 等待超過 30 秒才說明原因，避免每個工作都多寫入一次（同 AWX）。listed 為 true 時是 job_ids 中的工作，false 時是
-- 其他的工作。
UPDATE unified_jobs SET job_explanation = @explanation, modified = now()
WHERE status = 'pending' AND created < now() - interval '30 seconds' AND job_explanation <> @explanation
    AND (id = ANY(@job_ids::bigint[])) = @listed::boolean;

-- name: SetWorkerExecutionNodes :exec
UPDATE workers SET execution_nodes = @execution_nodes WHERE id = @id;

-- name: ListWorkerJobs :many
SELECT id, status, cancel_flag, work_unit_id FROM unified_jobs
WHERE worker_id = @worker_id::bigint AND status IN ('waiting', 'running') ORDER BY id;

-- name: ClaimJob :one
UPDATE unified_jobs SET status = 'running', started = now(), modified = now(), work_unit_id = @work_unit_id
WHERE id = @id AND status = 'waiting' AND worker_id = @worker_id::bigint
RETURNING *;

-- name: CreateWorkUnit :exec
INSERT INTO work_units (id, job_id, execution_node, worker_id) VALUES (@id, @job_id, @execution_node, @worker_id::bigint);

-- name: SetJobRuntime :execrows
UPDATE unified_jobs SET job_args = @job_args, job_cwd = @job_cwd, job_env = @job_env, modified = now()
WHERE id = @id AND status = 'running' AND worker_id = @worker_id::bigint;

-- name: FinishJob :execrows
UPDATE unified_jobs SET status = @status, finished = now(), modified = now(), worker_id = NULL,
    job_explanation = @job_explanation, result_traceback = @result_traceback
WHERE id = @id AND status = 'running' AND worker_id = @worker_id::bigint;

-- name: ReturnWorkerJobs :execrows
-- 已指派、還沒開始的工作退回排程。
UPDATE unified_jobs SET status = 'pending', worker_id = NULL, controller_node = '', execution_node = '', modified = now()
WHERE status = 'waiting' AND worker_id = @worker_id::bigint;

-- name: ReturnLostJobs :many
-- 登記已經不在（或就是 lost_id）的 worker 還沒開始的工作退回排程。
UPDATE unified_jobs j SET status = 'pending', worker_id = NULL, controller_node = '', execution_node = '', modified = now()
WHERE j.status = 'waiting' AND NOT EXISTS (SELECT FROM workers w WHERE w.id = j.worker_id AND w.id <> @lost_id::bigint)
RETURNING j.id;

-- name: FailLostJobs :many
UPDATE unified_jobs j SET status = 'failed', finished = now(), modified = now(), worker_id = NULL, job_explanation = @explanation
WHERE j.status = 'running' AND NOT EXISTS (SELECT FROM workers w WHERE w.id = j.worker_id AND w.id <> @lost_id::bigint)
RETURNING j.id;

-- name: DeleteWorkUnit :exec
DELETE FROM work_units WHERE id = @id;

-- name: AbandonWorkUnit :exec
UPDATE work_units SET worker_id = NULL WHERE id = @id;

-- name: ListAbandonedWorkUnits :many
SELECT id, job_id, execution_node FROM work_units u
WHERE NOT EXISTS (SELECT FROM workers w WHERE w.id = u.worker_id)
ORDER BY execution_node, created;

-- name: HoldRunningJob :one
-- 寫入事件的交易以它確認工作仍由這個 worker 控制，並讓狀態在交易結束之前不會改變。
SELECT id FROM unified_jobs WHERE id = @id AND status = 'running' AND worker_id = @worker_id::bigint FOR SHARE;

-- name: SetHostStatusCounts :exec
UPDATE unified_jobs SET host_status_counts = @host_status_counts WHERE id = @id;

-- name: CreateJobHostSummary :exec
-- host 可能在執行期間被刪除。
INSERT INTO job_host_summaries (job_id, host_id, host_name, changed, dark, failures, ignored, ok, processed, rescued, skipped)
VALUES (@job_id, (SELECT h.id FROM hosts h WHERE h.id = sqlc.narg('host_id')::bigint FOR KEY SHARE), @host_name,
    @changed, @dark, @failures, @ignored, @ok, @processed, @rescued, @skipped)
ON CONFLICT (job_id, host_name) DO NOTHING;

-- name: ListUnifiedJobsByID :many
SELECT * FROM unified_jobs WHERE id = ANY(@ids::bigint[]);

-- name: ListHostNames :many
SELECT id, name, description FROM hosts WHERE id = ANY(@ids::bigint[]);

-- name: DeleteOldJobs :execrows
-- 只刪除已經結束的工作；事件由刪除分割清除。每個 project 最近一次的 update 保留，否則會變成沒有同步過；還沒結束的
-- 工作等待的也保留：排程要看它的結果，job 執行時要使用它的內容。
DELETE FROM unified_jobs WHERE id IN (
    SELECT j.id FROM unified_jobs j
    WHERE j.created < now() - make_interval(days => @days::int) AND j.status IN ('successful', 'failed', 'error', 'canceled')
        AND NOT EXISTS (SELECT FROM project_updates u WHERE u.id = j.id AND NOT u.sync
            AND NOT EXISTS (SELECT FROM project_updates n WHERE n.project_id = u.project_id AND n.id > u.id AND NOT n.sync))
        AND NOT EXISTS (SELECT FROM unified_job_dependencies d JOIN unified_jobs w ON w.id = d.job_id
            WHERE d.depends_on_id = j.id AND w.status IN ('pending', 'waiting', 'running'))
    ORDER BY j.created LIMIT @batch FOR UPDATE SKIP LOCKED);

-- name: ListJobTemplatesOfJobs :many
-- 工作的 job template，給事件與 host 結果的摘要使用。
SELECT r.id AS job_id, t.id, t.name FROM jobs r JOIN job_templates t ON t.id = r.job_template_id WHERE r.id = ANY(@ids::bigint[]);

-- name: ListHostRecentJobs :many
-- 每個 host 最近有結果的 5 個 job，新的在前。只有看得到的 job：all_jobs 為 true，或 job template 在 template_ids 中；job template 已經
-- 刪除時看組織。
SELECT s.host_id::bigint AS host_id, s.id AS summary_id, s.failed AS host_failed, j.id, j.name, j.description, j.status, j.failed,
    j.finished, j.canceled_on, t.id AS template_id, t.name AS template_name
FROM unnest(@ids::bigint[]) AS h(id)
    JOIN LATERAL (
        SELECT x.* FROM job_host_summaries x
        WHERE x.host_id = h.id AND (@all_jobs::boolean OR EXISTS (
            SELECT 1 FROM jobs v JOIN unified_jobs vj ON vj.id = v.id
            WHERE v.id = x.job_id AND (v.job_template_id = ANY(@template_ids::bigint[])
                OR (v.job_template_id IS NULL AND vj.organization_id = ANY(@organization_ids::bigint[])))))
        ORDER BY x.id DESC LIMIT 5
    ) s ON true
    JOIN unified_jobs j ON j.id = s.job_id
    LEFT JOIN jobs r ON r.id = j.id
    LEFT JOIN job_templates t ON t.id = r.job_template_id
ORDER BY s.host_id, s.id DESC;
