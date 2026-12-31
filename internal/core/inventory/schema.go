package inventory

import (
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/query"
)

// hostRefSchema 與 groupRefSchema 是經過關聯篩選 host、group 時可以使用的欄位。關聯的對象與目前的資源屬於同一個
// inventory，看得到一邊就看得到另一邊；仍依 ADR 0037 只提供摘要的欄位，不再有關聯。
var (
	hostRefSchema  = refSchema("Host", "host", "hosts {t}")
	groupRefSchema = refSchema("Group", "group", "groups {t}")
)

// parentSchema 是 host 與 group 的 inventory。看得到 host 就看得到 inventory，而 inventory 的詳細頁有組織的摘要，
// 所以這裡可以再走到組織（named URL 需要）。其他資源指向 inventory 的關聯不可使用它：看得到那個資源，不表示看得到
// inventory。
var parentSchema = &query.Schema{
	Model: "Inventory", Type: "inventory", Table: "inventories {t}",
	Fields: append(refFields(), identity.OrganizationRef("organization", "organization_id")),
}

func refSchema(model, typ, table string) *query.Schema {
	return &query.Schema{Model: model, Type: typ, Table: table, Fields: refFields()}
}

func refFields() []query.Field {
	return []query.Field{
		{Name: "id", Column: "{t}.id", Type: query.Int},
		{Name: "name", Column: "{t}.name", Type: query.String},
		{Name: "description", Column: "{t}.description", Type: query.String},
	}
}

func parentRef() query.Field {
	return query.Field{
		Name: "inventory", Column: "{t}.inventory_id", Type: query.Ref,
		Relation: &query.Relation{Schema: parentSchema, From: "inventories {r}", Where: "{r}.id = {t}.inventory_id"},
	}
}

// HostRef 是指向 host 的關聯，只能以 id、name、description 篩選與排序（ADR 0037）。
func HostRef(name, column string) query.Field {
	return query.Field{
		Name: name, Column: "{t}." + column, Type: query.Ref,
		Relation: &query.Relation{Schema: hostRefSchema, From: "hosts {r}", Where: "{r}.id = {t}." + column},
	}
}

var inventoryRefSchema = refSchema("Inventory", "inventory", "inventories {t}")

// Ref 是其他資源指向 inventory 的關聯，只能以 id、name、description 篩選與排序（ADR 0037）。
func Ref(name, column string) query.Field {
	return query.Field{
		Name: name, Column: "{t}." + column, Type: query.Ref,
		Relation: &query.Relation{Schema: inventoryRefSchema, From: "inventories {r}", Where: "{r}.id = {t}." + column},
	}
}

func commonFields() []query.Field {
	return []query.Field{
		{Name: "variables", Column: "{t}.variables", Type: query.String},
		{Name: "created", Column: "{t}.created", Type: query.Time},
		{Name: "modified", Column: "{t}.modified", Type: query.Time},
		identity.UserRef("created_by", "created_by_id"),
		identity.UserRef("modified_by", "modified_by_id"),
	}
}

const (
	totalHosts  = "(SELECT count(*) FROM hosts th WHERE th.inventory_id = {t}.id)"
	totalGroups = "(SELECT count(*) FROM groups tg WHERE tg.inventory_id = {t}.id)"
)

// Schema 是 inventory 可以篩選、排序與搜尋的欄位。
var Schema = &query.Schema{
	Model: "Inventory", Type: "inventory", Table: "inventories {t}",
	Fields: append(append(refFields(),
		identity.OrganizationRef("organization", "organization_id"),
		// 目前只有靜態的 inventory。
		query.Field{Name: "kind", Column: "''::text", Type: query.String},
		query.Field{Name: "total_hosts", Column: totalHosts, Type: query.Int},
		query.Field{Name: "total_groups", Column: totalGroups, Type: query.Int},
	), commonFields()...),
	Search: []string{"name", "description"},
	Order:  []string{"name"},
}

// HostSchema 是 host 可以篩選、排序與搜尋的欄位。
var HostSchema = &query.Schema{
	Model: "Host", Type: "host", Table: "hosts {t}",
	Fields: append(append(refFields(),
		parentRef(),
		query.Field{Name: "enabled", Column: "{t}.enabled", Type: query.Bool},
		query.Field{Name: "instance_id", Column: "{t}.instance_id", Type: query.String},
		query.Field{Name: "groups", Relation: &query.Relation{
			Schema: groupRefSchema, From: "group_hosts {r}m JOIN groups {r} ON {r}.id = {r}m.group_id", Where: "{r}m.host_id = {t}.id",
		}},
	), commonFields()...),
	Search: []string{"name", "description"},
	Order:  []string{"name"},
}

// GroupSchema 是 group 可以篩選、排序與搜尋的欄位。
var GroupSchema = &query.Schema{
	Model: "Group", Type: "group", Table: "groups {t}",
	Fields: append(append(refFields(),
		parentRef(),
		query.Field{Name: "hosts", Relation: &query.Relation{
			Schema: hostRefSchema, From: "group_hosts {r}m JOIN hosts {r} ON {r}.id = {r}m.host_id", Where: "{r}m.group_id = {t}.id",
		}},
		query.Field{Name: "children", Relation: &query.Relation{
			Schema: groupRefSchema, From: "group_children {r}m JOIN groups {r} ON {r}.id = {r}m.child_id", Where: "{r}m.parent_id = {t}.id",
		}},
		query.Field{Name: "parents", Relation: &query.Relation{
			Schema: groupRefSchema, From: "group_children {r}m JOIN groups {r} ON {r}.id = {r}m.parent_id", Where: "{r}m.child_id = {t}.id",
		}},
	), commonFields()...),
	Search: []string{"name", "description"},
	Order:  []string{"name"},
}

// subquery 是資料列的 id 在 sql 的結果中的條件；sql 的參數是 id 的佔位符。
func subquery(sql func(id string) string, id int64) query.Cond {
	return query.SQL(func(arg func(any) string, t string) string { return t + ".id IN (" + sql(arg(id)) + ")" })
}

// descendantsSQL 是 group id 本身與它所有（間接）的子 group。
func descendantsSQL(id string) string {
	return "WITH RECURSIVE d AS (SELECT " + id + "::bigint AS id UNION " +
		"SELECT c.child_id FROM group_children c JOIN d ON d.id = c.parent_id) SELECT d.id FROM d"
}

// ancestorsSQL 是 roots（group id 的查詢）本身與它們所有（間接）的父 group。
func ancestorsSQL(roots string) string {
	return "WITH RECURSIVE a AS (SELECT r.id FROM (" + roots + ") r UNION " +
		"SELECT c.parent_id FROM group_children c JOIN a ON a.id = c.child_id) SELECT a.id FROM a"
}

// GroupHosts 是直接屬於 group 的 host，加在 HostSchema 的查詢上。
func GroupHosts(groupID int64) query.Cond {
	return subquery(func(id string) string { return "SELECT gh.host_id FROM group_hosts gh WHERE gh.group_id = " + id }, groupID)
}

// AllGroupHosts 是屬於 group 或它任何一層子 group 的 host，加在 HostSchema 的查詢上。
func AllGroupHosts(groupID int64) query.Cond {
	return subquery(AllGroupHostsSQL, groupID)
}

// AllGroupHostsSQL 是 AllGroupHosts 的 host 的 id 的查詢，id 是 group 的 id 的佔位符。
func AllGroupHostsSQL(id string) string {
	return "SELECT gh.host_id FROM group_hosts gh WHERE gh.group_id IN (" + descendantsSQL(id) + ")"
}

// HostGroups 是 host 直接所屬的 group，加在 GroupSchema 的查詢上。
func HostGroups(hostID int64) query.Cond {
	return subquery(directGroupsSQL, hostID)
}

func directGroupsSQL(id string) string {
	return "SELECT gh.group_id AS id FROM group_hosts gh WHERE gh.host_id = " + id
}

// AllHostGroups 是 host 直接或間接所屬的 group，加在 GroupSchema 的查詢上。
func AllHostGroups(hostID int64) query.Cond {
	return subquery(func(id string) string { return ancestorsSQL(directGroupsSQL(id)) }, hostID)
}

// GroupChildren 是 group 直接的子 group，加在 GroupSchema 的查詢上。
func GroupChildren(groupID int64) query.Cond {
	return subquery(func(id string) string { return "SELECT gc.child_id FROM group_children gc WHERE gc.parent_id = " + id }, groupID)
}

// PotentialChildren 是同一個 inventory 中還可以成為 g 的子 group 的 group：不包含 g 與它的上層、下層。
func PotentialChildren(g Group) query.Cond {
	return query.And(GroupSchema.Eq("inventory", g.InventoryID),
		query.Not(subquery(descendantsSQL, g.ID)),
		query.Not(subquery(func(id string) string { return ancestorsSQL("SELECT " + id + "::bigint AS id") }, g.ID)))
}

// RootGroups 是 inventory 中沒有父 group 的 group，加在 GroupSchema 的查詢上。
func RootGroups(inventoryID int64) query.Cond {
	return query.And(GroupSchema.Eq("inventory", inventoryID), query.SQL(func(_ func(any) string, t string) string {
		return "NOT EXISTS (SELECT 1 FROM group_children gc WHERE gc.child_id = " + t + ".id)"
	}))
}
