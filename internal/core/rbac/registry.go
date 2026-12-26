package rbac

import (
	"cmp"
	"slices"
	"strings"
)

// 資源類型（content type）的名稱。全域角色與全域指派沒有資源類型。
const (
	TypeOrganization = "organization"
	TypeTeam         = "team"
	TypeCredential   = "credential"
	TypeInventory    = "inventory"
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
	AddCredential      = "add_credential"    //nolint:gosec // permission 的名稱
	ViewCredential     = "view_credential"   //nolint:gosec // permission 的名稱
	ChangeCredential   = "change_credential" //nolint:gosec // permission 的名稱
	DeleteCredential   = "delete_credential" //nolint:gosec // permission 的名稱
	UseCredential      = "use_credential"    //nolint:gosec // permission 的名稱
	AddInventory       = "add_inventory"
	ViewInventory      = "view_inventory"
	ChangeInventory    = "change_inventory"
	DeleteInventory    = "delete_inventory"
	UseInventory       = "use_inventory"
	AdhocInventory     = "adhoc_inventory"
	UpdateInventory    = "update_inventory"
)

// resourceType 是一種 RBAC 物件。父資源上的角色涵蓋子資源（ADR 0025）。
type resourceType struct {
	name string
	// service 是 API 的 slug（<service>.<name>）的前半，同 DAB：組織與團隊是 shared，
	// controller 的資源是 awx。
	service string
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
		name: TypeOrganization, service: "shared", table: "organizations",
		actions: []string{"view", "change", "delete", "member"},
	},
	TypeTeam: {
		name: TypeTeam, service: "shared", table: "teams", parent: TypeOrganization, parentColumn: "organization_id",
		actions: []string{"view", "change", "delete", "member"},
	},
	// organization_id 可以是 NULL（個人的 credential），這時只有物件上的指派（ADR 0044）。
	TypeCredential: {
		name: TypeCredential, service: "awx", table: "credentials", parent: TypeOrganization, parentColumn: "organization_id",
		actions: []string{"view", "change", "delete", "use"},
	},
	// host 與 group 的權限來自 inventory（ADR 0045）。
	TypeInventory: {
		name: TypeInventory, service: "awx", table: "inventories", parent: TypeOrganization, parentColumn: "organization_id",
		actions: []string{"view", "change", "delete", "use", "adhoc", "update"},
	},
}

// typeOrder 是列出資源類型的順序。
var typeOrder = []string{TypeOrganization, TypeTeam, TypeCredential, TypeInventory}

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

// ContentTypeSlug 回傳資源類型在 API 上的表示（DAB 的 api_slug），例如 shared.team。
// 不認得的類型（較新版本的 migration 加入）原樣回傳。
func ContentTypeSlug(contentType string) string {
	if t := types[contentType]; t != nil {
		return t.service + "." + t.name
	}
	return contentType
}

// ParseContentTypeSlug 是 ContentTypeSlug 的反向；不是已知的類型時 ok 為 false。
func ParseContentTypeSlug(slug string) (contentType string, ok bool) {
	_, name, _ := strings.Cut(slug, ".")
	return name, types[name] != nil && ContentTypeSlug(name) == slug
}

// PermissionSlug 回傳 permission 在 API 上的表示，例如 shared.view_team。不認得的 permission 原樣回傳。
func PermissionSlug(perm string) string {
	if t := permissionType(perm); t != nil {
		return t.service + "." + perm
	}
	return perm
}

// ParsePermissionSlug 是 PermissionSlug 的反向；不是已知的 permission 時 ok 為 false。
func ParsePermissionSlug(slug string) (perm string, ok bool) {
	_, perm, _ = strings.Cut(slug, ".")
	return perm, permissionType(perm) != nil && PermissionSlug(perm) == slug
}

// PermissionSlugs 回傳 perms 的 slug，依資源類型、permission 的名稱排序（DABPermission 的 ordering）。
func PermissionSlugs(perms []string) []string {
	perms = slices.Clone(perms)
	typeName := func(p string) string {
		if t := permissionType(p); t != nil {
			return t.name
		}
		return ""
	}
	slices.SortFunc(perms, func(a, b string) int {
		return cmp.Or(cmp.Compare(typeName(a), typeName(b)), cmp.Compare(a, b))
	})
	out := make([]string, len(perms))
	for i, p := range perms {
		out[i] = PermissionSlug(p)
	}
	return out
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
	slices.Sort(orgAdmin)
	teamAdmin := AllowedPermissions(TypeTeam)[TypeTeam]
	return []ManagedRole{
		{PlatformAuditor, "Has view permissions to all objects", "", sorted(auditor)},
		{
			OrganizationAdmin, "Has all permissions to a single organization and all objects inside of it",
			TypeOrganization, orgAdmin,
		},
		{
			OrganizationMember, "Has member permission to a single organization",
			TypeOrganization, sorted([]string{ViewOrganization, MemberOrganization, ViewTeam}),
		},
		{
			TeamAdmin, "Can manage a single team and inherits all role assignments to the team",
			TypeTeam, sorted(teamAdmin),
		},
		{TeamMember, "Inherits all role assignments to a single team", TypeTeam, sorted([]string{ViewTeam, MemberTeam})},
		{
			CredentialAdmin, "Has all permissions to a single credential",
			TypeCredential, sorted(AllowedPermissions(TypeCredential)[TypeCredential]),
		},
		{CredentialUse, "Has use permissions to a single credential", TypeCredential, sorted([]string{ViewCredential, UseCredential})},
		{
			OrganizationCredentialAdmin, "Has all permissions to credentials within an organization",
			TypeOrganization, sorted(append(Permissions(TypeCredential), ViewOrganization)),
		},
		{
			InventoryAdmin, "Has all permissions to a single inventory",
			TypeInventory, sorted(AllowedPermissions(TypeInventory)[TypeInventory]),
		},
		{InventoryUse, "Has use permissions to a single inventory", TypeInventory, sorted([]string{ViewInventory, UseInventory})},
		{InventoryAdhoc, "Has adhoc permissions to a single inventory", TypeInventory, sorted([]string{ViewInventory, AdhocInventory})},
		{InventoryUpdate, "Has update permissions to a single inventory", TypeInventory, sorted([]string{ViewInventory, UpdateInventory})},
		{InventoryRead, "Has view permissions to a single inventory", TypeInventory, []string{ViewInventory}},
		{
			OrganizationInventoryAdmin, "Has all permissions to inventories within an organization",
			TypeOrganization, sorted(append(Permissions(TypeInventory), ViewOrganization)),
		},
	}
}

func sorted(s []string) []string {
	s = slices.Clone(s)
	slices.Sort(s)
	return s
}
