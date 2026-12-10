package rbac

import (
	"slices"
	"strings"
)

// 資源類型（content type）的名稱。全域角色與全域指派沒有資源類型。
const (
	TypeOrganization = "organization"
	TypeTeam         = "team"
)

// PlatformAuditor 是內建的全域角色，擁有所有物件的 view permission。
const PlatformAuditor = "Platform Auditor"

// Permission 的 codename 為 "<動作>_<資源類型>"，例如 view_team。
const (
	AddOrganization    = "add_organization"
	ViewOrganization   = "view_organization"
	ChangeOrganization = "change_organization"
	DeleteOrganization = "delete_organization"
	MemberOrganization = "member_organization"
	AddTeam            = "add_team"
	ViewTeam           = "view_team"
	ChangeTeam         = "change_team"
	DeleteTeam         = "delete_team"
	MemberTeam         = "member_team"
)

// resourceType 是一種 RBAC 物件。父資源上的角色涵蓋子資源（ADR 0025）。
type resourceType struct {
	name string
	// table 是資料表名稱，用於確認物件存在與取得父物件。
	table string
	// parent 是父資源類型，沒有時為空字串；parentColumn 是指向父物件的欄位。
	parent       string
	parentColumn string
	// actions 是 add 以外的動作。add_<name> 由父資源上的角色（或全域）授予。
	actions []string
}

// types 是所有的 RBAC 物件類型。新增時也要在資料表加上刪除指派的 trigger，
// 並以 migration 更新內建角色（ADR 0025）。
var types = map[string]*resourceType{
	TypeOrganization: {
		name: TypeOrganization, table: "organizations",
		actions: []string{"view", "change", "delete", "member"},
	},
	TypeTeam: {
		name: TypeTeam, table: "teams", parent: TypeOrganization, parentColumn: "organization_id",
		actions: []string{"view", "change", "delete", "member"},
	},
}

// typeOrder 是列出資源類型的順序。
var typeOrder = []string{TypeOrganization, TypeTeam}

// ContentTypes 回傳所有的資源類型。
func ContentTypes() []string { return slices.Clone(typeOrder) }

// ValidContentType 回傳 name 是否為資源類型。
func ValidContentType(name string) bool { return types[name] != nil }

// Permissions 回傳資源類型的所有 permission，含 add_<type>。
func Permissions(contentType string) []string {
	t := types[contentType]
	if t == nil {
		return nil
	}
	perms := []string{"add_" + t.name}
	for _, a := range t.actions {
		perms = append(perms, a+"_"+t.name)
	}
	return perms
}

// permissionType 回傳 permission 所屬的資源類型；不是已知的 permission 時回傳 nil。
func permissionType(perm string) *resourceType {
	action, name, ok := strings.Cut(perm, "_")
	if !ok {
		return nil
	}
	t := types[name]
	if t == nil {
		return nil
	}
	if action == "add" || slices.Contains(t.actions, action) {
		return t
	}
	return nil
}

func isAdd(perm string) bool { return strings.HasPrefix(perm, "add_") }

// children 回傳父資源為 t 的資源類型。
func children(t *resourceType) []*resourceType {
	var c []*resourceType
	for _, name := range typeOrder {
		if types[name].parent == t.name {
			c = append(c, types[name])
		}
	}
	return c
}

// AllowedPermissions 回傳適用於該資源類型的角色可以包含的 permission，依資源類型分組：
// 資源本身的 permission（add 除外），以及子資源的所有 permission（含 add）。
// contentType 為空字串（全域角色）時是所有的 view permission。與 DAB 的
// permissions_allowed_for_role 相同。
func AllowedPermissions(contentType string) map[string][]string {
	allowed := map[string][]string{}
	if contentType == "" {
		for _, name := range typeOrder {
			allowed[name] = []string{"view_" + name}
		}
		return allowed
	}
	t := types[contentType]
	if t == nil {
		return nil
	}
	for _, p := range Permissions(t.name) {
		if !isAdd(p) {
			allowed[t.name] = append(allowed[t.name], p)
		}
	}
	for _, c := range children(t) {
		allowed[c.name] = Permissions(c.name)
	}
	return allowed
}

// ManagedRole 是內建角色的定義。
type ManagedRole struct {
	Name        string
	Description string
	ContentType string // 空字串為全域角色
	Permissions []string
}

// ManagedRoles 回傳內建角色（ADR 0025），由 migration 建立；TestManagedRoles 核對資料庫的內容。
func ManagedRoles() []ManagedRole {
	var auditor []string
	for _, name := range typeOrder {
		auditor = append(auditor, "view_"+name)
	}
	var orgAdmin []string
	for _, perms := range AllowedPermissions(TypeOrganization) {
		orgAdmin = append(orgAdmin, perms...)
	}
	sortPerms(orgAdmin)
	teamAdmin := AllowedPermissions(TypeTeam)[TypeTeam]
	return []ManagedRole{
		{PlatformAuditor, "Has view permissions to all objects", "", sorted(auditor)},
		{
			"Organization Admin", "Has all permissions to a single organization and all objects inside of it",
			TypeOrganization, orgAdmin,
		},
		{
			"Organization Member", "Has member permission to a single organization",
			TypeOrganization, sorted([]string{ViewOrganization, MemberOrganization, ViewTeam}),
		},
		{
			"Team Admin", "Can manage a single team and inherits all role assignments to the team",
			TypeTeam, sorted(teamAdmin),
		},
		{"Team Member", "Inherits all role assignments to a single team", TypeTeam, sorted([]string{ViewTeam, MemberTeam})},
	}
}

func sorted(s []string) []string {
	s = slices.Clone(s)
	sortPerms(s)
	return s
}

func sortPerms(s []string) { slices.Sort(s) }
