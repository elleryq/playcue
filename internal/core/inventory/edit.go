package inventory

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

const maxInstanceID = 1024

// Host 是 inventory 中的一台主機。
type Host struct {
	ID          int64  `db:"id"`
	Name        string `db:"name"`
	Description string `db:"description"`
	InventoryID int64  `db:"inventory_id"`
	// Enabled 為 false 時不出現在給 ansible 的 inventory 中。
	Enabled bool `db:"enabled"`
	// InstanceID 是外部來源的識別，只保存不使用。
	InstanceID   string    `db:"instance_id"`
	Variables    string    `db:"variables"`
	Created      time.Time `db:"created"`
	Modified     time.Time `db:"modified"`
	CreatedByID  *int64    `db:"created_by_id"`
	ModifiedByID *int64    `db:"modified_by_id"`
}

// Group 是 inventory 中的一個 group。
type Group struct {
	ID           int64     `db:"id"`
	Name         string    `db:"name"`
	Description  string    `db:"description"`
	InventoryID  int64     `db:"inventory_id"`
	Variables    string    `db:"variables"`
	Created      time.Time `db:"created"`
	Modified     time.Time `db:"modified"`
	CreatedByID  *int64    `db:"created_by_id"`
	ModifiedByID *int64    `db:"modified_by_id"`
}

const (
	groupColumns = "{t}.id, {t}.name, {t}.description, {t}.inventory_id, {t}.variables, " +
		"{t}.created, {t}.modified, {t}.created_by_id, {t}.modified_by_id"
	hostColumns = groupColumns + ", {t}.enabled, {t}.instance_id"
)

var hostAudit = audit.Define(audit.TypeHost, []audit.Field[Host]{
	{Name: "name", Get: func(h Host) any { return h.Name }},
	{Name: "description", Get: func(h Host) any { return h.Description }},
	{Name: "inventory", Get: func(h Host) any { return h.InventoryID }},
	{Name: "enabled", Get: func(h Host) any { return h.Enabled }},
	{Name: "instance_id", Get: func(h Host) any { return h.InstanceID }},
	{Name: "variables", Get: func(h Host) any { return h.Variables }},
})

var groupAudit = audit.Define(audit.TypeGroup, []audit.Field[Group]{
	{Name: "name", Get: func(g Group) any { return g.Name }},
	{Name: "description", Get: func(g Group) any { return g.Description }},
	{Name: "inventory", Get: func(g Group) any { return g.InventoryID }},
	{Name: "variables", Get: func(g Group) any { return g.Variables }},
})

// HostChanges 是要修改的 host 欄位，nil 表示不修改。
type HostChanges struct {
	Name, Description, InstanceID, Variables *string
	Enabled                                  *bool
}

// Apply 回傳套用變更後的 h。
func (ch HostChanges) Apply(h Host) Host {
	set(&h.Name, ch.Name)
	set(&h.Description, ch.Description)
	set(&h.InstanceID, ch.InstanceID)
	set(&h.Variables, ch.Variables)
	set(&h.Enabled, ch.Enabled)
	return h
}

// GroupChanges 是要修改的 group 欄位，nil 表示不修改。
type GroupChanges struct{ Name, Description, Variables *string }

// Apply 回傳套用變更後的 g。
func (ch GroupChanges) Apply(g Group) Group {
	set(&g.Name, ch.Name)
	set(&g.Description, ch.Description)
	set(&g.Variables, ch.Variables)
	return g
}

// ListHosts 回傳符合查詢（以 HostSchema 組成）的一頁 host。
func (s *Service) ListHosts(ctx context.Context, q *query.Query, limit, offset int) ([]Host, error) {
	return store.List[Host](ctx, s.conn, q, hostColumns, limit, offset)
}

// CountHosts 回傳符合查詢的 host 數。
func (s *Service) CountHosts(ctx context.Context, q *query.Query) (int64, error) {
	return store.Count(ctx, s.conn, q)
}

// ListGroups 回傳符合查詢（以 GroupSchema 組成）的一頁 group。
func (s *Service) ListGroups(ctx context.Context, q *query.Query, limit, offset int) ([]Group, error) {
	return store.List[Group](ctx, s.conn, q, groupColumns, limit, offset)
}

// CountGroups 回傳符合查詢的 group 數。
func (s *Service) CountGroups(ctx context.Context, q *query.Query) (int64, error) {
	return store.Count(ctx, s.conn, q)
}

// GroupSummary 是 host 直接所屬的 group 的總數，與 id 最小的 5 個。
type GroupSummary struct {
	Total  int64
	Groups []GroupName
}

// GroupName 是 group 的 id 與名稱。
type GroupName struct {
	ID   int64
	Name string
}

// GroupSummaries 回傳各 host 的 GroupSummary；沒有 group 的 host 不在結果中。
func (s *Service) GroupSummaries(ctx context.Context, hostIDs []int64) (map[int64]GroupSummary, error) {
	rows, err := db.New(s.conn).ListHostGroups(ctx, hostIDs)
	if err != nil {
		return nil, err
	}
	out := map[int64]GroupSummary{}
	for _, r := range rows {
		g := out[r.HostID]
		g.Total = r.Total
		g.Groups = append(g.Groups, GroupName{r.ID, r.Name})
		out[r.HostID] = g
	}
	return out, nil
}

// HostLimitError 表示組織的 host 數已達 max_hosts。
type HostLimitError struct{ Max int32 }

func (e *HostLimitError) Error() string {
	return fmt.Sprintf("You have already reached the maximum number of %d hosts allowed for your organization. "+
		"Contact your System Administrator for assistance.", e.Max)
}

// Edit 在一個交易中修改一個 inventory 的 host 與 group；建立時已經鎖住 inventory。
type Edit struct {
	// Inventory 是鎖住後的內容。
	Inventory Inventory
	tx        pgx.Tx
	q         *db.Queries
	actor     *int64
}

// Edit 在交易 tx 中鎖住 inventory。不存在時回傳 core.ErrNotFound。
func (s *Service) Edit(ctx context.Context, tx pgx.Tx, actor *int64, id int64) (*Edit, error) {
	q := db.New(tx)
	row, err := q.HoldInventory(ctx, id)
	if err != nil {
		return nil, notFound(err)
	}
	return &Edit{Inventory: Inventory(row), tx: tx, q: q, actor: actor}, nil
}

func (e *Edit) record(ctx context.Context, entries ...audit.Entry) error {
	for i := range entries {
		entries[i].Organizations, entries[i].Inventory = []int64{e.Inventory.OrganizationID}, e.Inventory.ID
	}
	return audit.RecordAll(ctx, e.tx, e.actor, entries)
}

func hostObject(h Host) audit.Object {
	return audit.Object{Type: audit.TypeHost, ID: h.ID, Name: h.Name}
}
func groupObject(g Group) audit.Object {
	return audit.Object{Type: audit.TypeGroup, ID: g.ID, Name: g.Name}
}

// CreateHost 建立 host；h 的 ID、InventoryID 與時間欄位會被忽略。名稱是 host:port 時，port 改為變數
// ansible_ssh_port（同 AWX）。組織的 host 數已達上限時回傳 *HostLimitError。
func (e *Edit) CreateHost(ctx context.Context, h Host) (Host, error) {
	if err := e.checkHost(ctx, &h, ""); err != nil {
		return Host{}, err
	}
	if err := e.checkLimit(ctx, h.Name); err != nil {
		return Host{}, err
	}
	row, err := e.q.CreateHost(ctx, db.CreateHostParams{
		Name: h.Name, Description: h.Description, InventoryID: e.Inventory.ID, Enabled: h.Enabled,
		InstanceID: h.InstanceID, Variables: h.Variables, ActorID: e.actor,
	})
	if err != nil {
		return Host{}, actorError(err)
	}
	h = Host(row)
	return h, e.record(ctx, audit.Entry{Operation: audit.Create, Object: hostObject(h), Changes: hostAudit.Values(h)})
}

// UpdateHost 對 host 套用 ch。host 不在這個 inventory 時回傳 core.ErrNotFound。
func (e *Edit) UpdateHost(ctx context.Context, id int64, ch HostChanges) (Host, error) {
	cur, err := e.host(ctx, id)
	if err != nil {
		return Host{}, err
	}
	next := ch.Apply(cur)
	if err := e.checkHost(ctx, &next, cur.Name); err != nil {
		return Host{}, err
	}
	row, err := e.q.UpdateHost(ctx, db.UpdateHostParams{
		ID: id, Name: next.Name, Description: next.Description, Enabled: next.Enabled,
		InstanceID: next.InstanceID, Variables: next.Variables, ActorID: e.actor,
	})
	if err != nil {
		return Host{}, actorError(err)
	}
	h := Host(row)
	changes := hostAudit.Diff(cur, h)
	if len(changes) == 0 {
		return h, nil
	}
	return h, e.record(ctx, audit.Entry{Operation: audit.Update, Object: hostObject(h), Changes: changes})
}

// DeleteHost 刪除 host。host 不在這個 inventory 時回傳 core.ErrNotFound。
func (e *Edit) DeleteHost(ctx context.Context, id int64) error {
	if _, err := e.host(ctx, id); err != nil {
		return err
	}
	return e.deleteHosts(ctx, []int64{id})
}

func (e *Edit) deleteHosts(ctx context.Context, ids []int64) error {
	rows, err := e.q.DeleteHosts(ctx, ids)
	if err != nil {
		return err
	}
	slices.SortFunc(rows, func(a, b db.Host) int { return strings.Compare(a.Name, b.Name) })
	entries := make([]audit.Entry, len(rows))
	for i, row := range rows {
		h := Host(row)
		entries[i] = audit.Entry{Operation: audit.Delete, Object: hostObject(h), Changes: hostAudit.Values(h)}
	}
	return e.record(ctx, entries...)
}

func (e *Edit) host(ctx context.Context, id int64) (Host, error) {
	row, err := e.q.GetInventoryHost(ctx, db.GetInventoryHostParams{ID: id, InventoryID: e.Inventory.ID})
	return Host(row), notFound(err)
}

func (e *Edit) group(ctx context.Context, id int64) (Group, error) {
	row, err := e.q.GetInventoryGroup(ctx, db.GetInventoryGroupParams{ID: id, InventoryID: e.Inventory.ID})
	return Group(row), notFound(err)
}

// checkHost 檢查並正規化 h。current 是資料庫中的名稱（建立時是空字串），與它不同時檢查是否重複。
func (e *Edit) checkHost(ctx context.Context, h *Host, current string) error {
	port, err := splitPort(h)
	if err != nil {
		return err
	}
	ve := validate(h.Name, h.Description, h.Variables)
	checkText(ve, "instance_id", h.InstanceID, maxInstanceID)
	// 名稱會出現在 ansible 的參數與範本中，同 AWX 不可含有 Jinja。
	if strings.Contains(h.Name, "{{") || strings.Contains(h.Name, "{%") {
		ve.AddField("name", "Inline Jinja variables are not allowed.: "+h.Name)
	}
	if err := ve.Err(); err != nil {
		return err
	}
	if port != 0 {
		vars, err := ParseVariables(h.Variables)
		if err != nil {
			return err
		}
		vars["ansible_ssh_port"] = port
		var b strings.Builder
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(vars); err != nil {
			return err
		}
		h.Variables = strings.TrimSpace(b.String())
		// 展開 alias 後可能超過上限：存入之後無法解析，整個 inventory 都不能使用。
		if _, err := ParseVariables(h.Variables); err != nil {
			return core.FieldError("variables", err.Error())
		}
	}
	if h.Name == current {
		return nil
	}
	return e.checkName(ctx, h.Name, "Host")
}

// splitPort 把 h.Name 中的 port 取出；沒有時為 0。有兩個以上的冒號時是 IPv6 位址，不處理。
func splitPort(h *Host) (int, error) {
	name, s, ok := strings.Cut(h.Name, ":")
	if !ok || strings.Contains(s, ":") {
		return 0, nil
	}
	port, err := strconv.Atoi(s)
	if err != nil || port < 1 || port > 65535 {
		return 0, core.FieldError("name", "Invalid port specification: "+s)
	}
	h.Name = name
	return port, nil
}

// checkName 確認 inventory 中沒有同名的 host 或 group：兩者在 ansible 中共用名稱。kind 是要寫入的種類。
func (e *Edit) checkName(ctx context.Context, name, kind string) error {
	host, err := e.q.HostNameExists(ctx, db.HostNameExistsParams{InventoryID: e.Inventory.ID, Name: name})
	if err != nil {
		return err
	}
	group, err := e.q.GroupNameExists(ctx, db.GroupNameExistsParams{InventoryID: e.Inventory.ID, Name: name})
	if err != nil {
		return err
	}
	switch {
	case host && kind == "Host", group && kind == "Group":
		return core.NonFieldError(kind + " with this Name and Inventory already exists.")
	case host:
		return core.NonFieldError("A Host with that name already exists.")
	case group:
		return core.NonFieldError("A Group with that name already exists.")
	}
	return nil
}

// checkLimit 檢查組織的 max_hosts，規則同 AWX：同名的 host 在組織中只算一次；已經超過上限時，同名的也不能新增。
func (e *Edit) checkLimit(ctx context.Context, name string) error {
	org := e.Inventory.OrganizationID
	limit, err := e.q.OrganizationMaxHosts(ctx, org)
	if err != nil || limit == 0 {
		return err
	}
	if err := e.q.LockOrganizationHosts(ctx, org); err != nil {
		return err
	}
	u, err := e.q.OrganizationHostUsage(ctx, db.OrganizationHostUsageParams{Name: name, OrganizationID: org})
	if err != nil {
		return err
	}
	if u.Active > int64(limit) || u.Active == int64(limit) && !u.Known {
		return &HostLimitError{Max: limit}
	}
	return nil
}

// CreateGroup 建立 group；g 的 ID、InventoryID 與時間欄位會被忽略。
func (e *Edit) CreateGroup(ctx context.Context, g Group) (Group, error) {
	if err := e.checkGroup(ctx, g, true); err != nil {
		return Group{}, err
	}
	row, err := e.q.CreateGroup(ctx, db.CreateGroupParams{
		Name: g.Name, Description: g.Description, InventoryID: e.Inventory.ID, Variables: g.Variables, ActorID: e.actor,
	})
	if err != nil {
		return Group{}, actorError(err)
	}
	g = Group(row)
	return g, e.record(ctx, audit.Entry{Operation: audit.Create, Object: groupObject(g), Changes: groupAudit.Values(g)})
}

// UpdateGroup 對 group 套用 ch。group 不在這個 inventory 時回傳 core.ErrNotFound。
func (e *Edit) UpdateGroup(ctx context.Context, id int64, ch GroupChanges) (Group, error) {
	cur, err := e.group(ctx, id)
	if err != nil {
		return Group{}, err
	}
	next := ch.Apply(cur)
	if err := e.checkGroup(ctx, next, next.Name != cur.Name); err != nil {
		return Group{}, err
	}
	row, err := e.q.UpdateGroup(ctx, db.UpdateGroupParams{
		ID: id, Name: next.Name, Description: next.Description, Variables: next.Variables, ActorID: e.actor,
	})
	if err != nil {
		return Group{}, actorError(err)
	}
	g := Group(row)
	changes := groupAudit.Diff(cur, g)
	if len(changes) == 0 {
		return g, nil
	}
	return g, e.record(ctx, audit.Entry{Operation: audit.Update, Object: groupObject(g), Changes: changes})
}

func (e *Edit) checkGroup(ctx context.Context, g Group, newName bool) error {
	ve := validate(g.Name, g.Description, g.Variables)
	if g.Name == "all" || g.Name == "_meta" { // 產生的 inventory 中的 key
		ve.AddField("name", "Invalid group name.")
	}
	if err := ve.Err(); err != nil || !newName {
		return err
	}
	return e.checkName(ctx, g.Name, "Group")
}

// DeleteGroup 刪除 group，同 AWX 一併刪除只屬於它的 host 與子 group（遞迴），各有一筆稽核紀錄；還屬於其他 group
// 的保留。
func (e *Edit) DeleteGroup(ctx context.Context, id int64) error {
	if _, err := e.group(ctx, id); err != nil {
		return err
	}
	hostRows, err := e.q.ListInventoryGroupHosts(ctx, e.Inventory.ID)
	if err != nil {
		return err
	}
	childRows, err := e.q.ListInventoryGroupChildren(ctx, e.Inventory.ID)
	if err != nil {
		return err
	}
	hosts, children := map[int64][]int64{}, map[int64][]int64{}
	hostRefs, groupRefs := map[int64]int{}, map[int64]int{} // 還屬於幾個沒有刪除的 group
	for _, r := range hostRows {
		hosts[r.GroupID] = append(hosts[r.GroupID], r.HostID)
		hostRefs[r.HostID]++
	}
	for _, r := range childRows {
		children[r.ParentID] = append(children[r.ParentID], r.ChildID)
		groupRefs[r.ChildID]++
	}
	groups := []int64{id}
	var orphans []int64
	for i := 0; i < len(groups); i++ {
		for _, h := range hosts[groups[i]] {
			if hostRefs[h]--; hostRefs[h] == 0 {
				orphans = append(orphans, h)
			}
		}
		for _, c := range children[groups[i]] {
			if groupRefs[c]--; groupRefs[c] == 0 {
				groups = append(groups, c)
			}
		}
	}
	if err := e.deleteHosts(ctx, orphans); err != nil {
		return err
	}
	rows, err := e.q.DeleteGroups(ctx, groups)
	if err != nil {
		return err
	}
	// 依刪除的順序由下而上，要求刪除的 group 在最後。
	order := make(map[int64]int, len(groups))
	for i, g := range groups {
		order[g] = i
	}
	slices.SortFunc(rows, func(a, b db.Group) int { return order[b.ID] - order[a.ID] })
	entries := make([]audit.Entry, len(rows))
	for i, row := range rows {
		g := Group(row)
		entries[i] = audit.Entry{Operation: audit.Delete, Object: groupObject(g), Changes: groupAudit.Values(g)}
	}
	return e.record(ctx, entries...)
}

// SetHost 把 host 加入（on 為 true）或移出 group；已經是要求的狀態時不做任何事。任何一個不在這個 inventory 時回傳
// core.ErrNotFound。
func (e *Edit) SetHost(ctx context.Context, groupID, hostID int64, on bool) error {
	g, err := e.group(ctx, groupID)
	if err != nil {
		return err
	}
	h, err := e.host(ctx, hostID)
	if err != nil {
		return err
	}
	var n int64
	if on {
		n, err = e.q.AddGroupHost(ctx, db.AddGroupHostParams{GroupID: groupID, HostID: hostID})
	} else {
		n, err = e.q.RemoveGroupHost(ctx, db.RemoveGroupHostParams{GroupID: groupID, HostID: hostID})
	}
	return e.associated(ctx, g, hostObject(h), on, n, err)
}

// SetChild 把 child 設為（on 為 true）或移出 parent 的子 group，其他同 SetHost。會形成循環時是驗證錯誤。
func (e *Edit) SetChild(ctx context.Context, parentID, childID int64, on bool) error {
	parent, err := e.group(ctx, parentID)
	if err != nil {
		return err
	}
	child, err := e.group(ctx, childID)
	if err != nil {
		return err
	}
	var n int64
	if on {
		cycle, err := e.q.IsGroupDescendant(ctx, db.IsGroupDescendantParams{Ancestor: childID, Descendant: parentID})
		if err != nil {
			return err
		}
		if cycle {
			return core.FieldError("error", "Cyclical Group association.")
		}
		n, err = e.q.AddGroupChild(ctx, db.AddGroupChildParams{ParentID: parentID, ChildID: childID})
		if err != nil {
			return err
		}
	} else if n, err = e.q.RemoveGroupChild(ctx, db.RemoveGroupChildParams{ParentID: parentID, ChildID: childID}); err != nil {
		return err
	}
	return e.associated(ctx, parent, groupObject(child), on, n, nil)
}

// associated 記錄 g 的成員 member 的變更；n 是修改的資料列數。
func (e *Edit) associated(ctx context.Context, g Group, member audit.Object, on bool, n int64, err error) error {
	if err != nil || n == 0 {
		return err
	}
	op := audit.Disassociate
	if on {
		op = audit.Associate
	}
	return e.record(ctx, audit.Entry{Operation: op, Object: groupObject(g), Related: &member})
}

// CheckHostLimit 檢查 inventory 的組織的 host 數沒有超過 max_hosts，在啟動 job 時使用；超過時回傳 *HostLimitError。
func CheckHostLimit(ctx context.Context, conn store.Conn, inventoryID int64) error {
	r, err := db.New(conn).InventoryHostUsage(ctx, inventoryID)
	if err != nil {
		return notFound(err)
	}
	if r.MaxHosts > 0 && r.Active > int64(r.MaxHosts) {
		return &HostLimitError{Max: r.MaxHosts}
	}
	return nil
}
