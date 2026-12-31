-- inventory、host、group（internal/core/inventory、ADR 0045）。列表查詢以 internal/query 組成，不在這裡。

-- name: CreateInventory :one
INSERT INTO inventories (name, description, organization_id, variables, prevent_instance_group_fallback, created_by_id, modified_by_id)
VALUES (@name, @description, @organization_id, @variables, @prevent_instance_group_fallback, @actor_id, @actor_id)
RETURNING *;

-- name: LockInventory :one
-- 修改或刪除 inventory 之前鎖住它；用 FOR UPDATE 的原因同 LockOrganization。
SELECT * FROM inventories WHERE id = @id FOR UPDATE;

-- name: HoldInventory :one
-- 寫入 host 與 group 之前鎖住 inventory，讓同一個 inventory 的寫入依序執行；不擋以外鍵指向 inventory 的寫入。
SELECT * FROM inventories WHERE id = @id FOR NO KEY UPDATE;

-- name: UpdateInventory :one
UPDATE inventories
SET name = @name, description = @description, organization_id = @organization_id, variables = @variables,
    prevent_instance_group_fallback = @prevent_instance_group_fallback, modified = now(), modified_by_id = @actor_id
WHERE id = @id
RETURNING *;

-- name: DeleteInventory :execrows
DELETE FROM inventories WHERE id = @id;

-- name: LockOrganizationInventories :many
-- 刪除組織之前依 id 的順序鎖住它的 inventory；組織要先鎖住。
SELECT * FROM inventories WHERE organization_id = @organization_id ORDER BY id FOR UPDATE;

-- name: CountInventoryContents :one
SELECT (SELECT count(*) FROM hosts h WHERE h.inventory_id = @id) AS hosts,
    (SELECT count(*) FROM groups g WHERE g.inventory_id = @id) AS groups;

-- name: GetInventoryVariables :one
SELECT variables FROM inventories WHERE id = @id;

-- name: CreateHost :one
INSERT INTO hosts (name, description, inventory_id, enabled, instance_id, variables, created_by_id, modified_by_id)
VALUES (@name, @description, @inventory_id, @enabled, @instance_id, @variables, @actor_id, @actor_id)
RETURNING *;

-- name: GetInventoryHost :one
SELECT * FROM hosts WHERE id = @id AND inventory_id = @inventory_id;

-- name: UpdateHost :one
UPDATE hosts
SET name = @name, description = @description, enabled = @enabled, instance_id = @instance_id,
    variables = @variables, modified = now(), modified_by_id = @actor_id
WHERE id = @id
RETURNING *;

-- name: DeleteHosts :many
DELETE FROM hosts WHERE id = ANY (@ids::bigint[]) RETURNING *;

-- name: ListInventoryHosts :many
SELECT * FROM hosts WHERE inventory_id = @inventory_id ORDER BY name;

-- name: HostNameExists :one
SELECT EXISTS (SELECT 1 FROM hosts WHERE inventory_id = @inventory_id AND name = @name);

-- name: OrganizationMaxHosts :one
SELECT max_hosts FROM organizations WHERE id = @id;

-- name: LockOrganizationHosts :exec
-- 有 max_hosts 的組織新增 host 時依序執行，直到交易結束。不鎖組織的資料列：鎖的順序是組織、inventory，這時
-- 已經鎖住 inventory。
SELECT pg_advisory_xact_lock(hashtextextended('playcue:organization_hosts:' || (@id::bigint)::text, 0));

-- name: OrganizationHostUsage :one
-- 組織不重複的 host 名稱數，以及 name 是否已經在其中（同 AWX 的 org_active_count）。
SELECT count(DISTINCT h.name) AS active, COALESCE(bool_or(h.name = @name), false)::boolean AS known
FROM hosts h JOIN inventories i ON i.id = h.inventory_id
WHERE i.organization_id = @organization_id;

-- name: ListHostGroups :many
-- 每個 host 直接所屬的 group 總數與 id 最小的 5 個，給 summary_fields 使用。
SELECT x.host_id, x.id, x.name, x.total FROM (
    SELECT gh.host_id, g.id, g.name, count(*) OVER (PARTITION BY gh.host_id) AS total,
        row_number() OVER (PARTITION BY gh.host_id ORDER BY g.id) AS n
    FROM group_hosts gh JOIN groups g ON g.id = gh.group_id
    WHERE gh.host_id = ANY (@host_ids::bigint[])
) x WHERE x.n <= 5 ORDER BY x.host_id, x.id;

-- name: CreateGroup :one
INSERT INTO groups (name, description, inventory_id, variables, created_by_id, modified_by_id)
VALUES (@name, @description, @inventory_id, @variables, @actor_id, @actor_id)
RETURNING *;

-- name: GetInventoryGroup :one
SELECT * FROM groups WHERE id = @id AND inventory_id = @inventory_id;

-- name: UpdateGroup :one
UPDATE groups
SET name = @name, description = @description, variables = @variables, modified = now(), modified_by_id = @actor_id
WHERE id = @id
RETURNING *;

-- name: DeleteGroups :many
DELETE FROM groups WHERE id = ANY (@ids::bigint[]) RETURNING *;

-- name: ListInventoryGroups :many
SELECT * FROM groups WHERE inventory_id = @inventory_id ORDER BY name;

-- name: GroupNameExists :one
SELECT EXISTS (SELECT 1 FROM groups WHERE inventory_id = @inventory_id AND name = @name);

-- name: ListInventoryGroupHosts :many
SELECT gh.group_id, gh.host_id FROM group_hosts gh JOIN groups g ON g.id = gh.group_id
WHERE g.inventory_id = @inventory_id ORDER BY gh.group_id, gh.host_id;

-- name: ListInventoryGroupChildren :many
SELECT gc.parent_id, gc.child_id FROM group_children gc JOIN groups g ON g.id = gc.parent_id
WHERE g.inventory_id = @inventory_id ORDER BY gc.parent_id, gc.child_id;

-- name: AddGroupHost :execrows
INSERT INTO group_hosts (group_id, host_id) VALUES (@group_id, @host_id) ON CONFLICT DO NOTHING;

-- name: RemoveGroupHost :execrows
DELETE FROM group_hosts WHERE group_id = @group_id AND host_id = @host_id;

-- name: AddGroupChild :execrows
INSERT INTO group_children (parent_id, child_id) VALUES (@parent_id, @child_id) ON CONFLICT DO NOTHING;

-- name: RemoveGroupChild :execrows
DELETE FROM group_children WHERE parent_id = @parent_id AND child_id = @child_id;

-- name: IsGroupDescendant :one
-- descendant 是否為 ancestor 本身或它的（間接）子 group。
WITH RECURSIVE d AS (
    SELECT @ancestor::bigint AS id
    UNION
    SELECT gc.child_id FROM group_children gc JOIN d ON d.id = gc.parent_id
)
SELECT EXISTS (SELECT 1 FROM d WHERE d.id = @descendant::bigint);

-- name: InventoryHostUsage :one
-- inventory 的組織的 max_hosts 與不重複的 host 名稱數。
SELECT o.max_hosts, (SELECT count(DISTINCT h.name) FROM hosts h JOIN inventories x ON x.id = h.inventory_id
    WHERE x.organization_id = o.id) AS active
FROM inventories i JOIN organizations o ON o.id = i.organization_id WHERE i.id = @inventory_id;
