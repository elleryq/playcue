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

	TypeExecutionEnvironment = "execution_environment"
	TypeProject              = "project"
	TypeJobTemplate          = "job_template"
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

	// 沒有 view：看得到組織就看得到它的 execution environment（ADR 0050）。
	AddExecutionEnvironment    = "add_execution_environment"
	ChangeExecutionEnvironment = "change_execution_environment"
	DeleteExecutionEnvironment = "delete_execution_environment"

	AddProject    = "add_project"
	ViewProject   = "view_project"
	ChangeProject = "change_project"
	DeleteProject = "delete_project"
	UseProject    = "use_project"
	// UpdateProject 是啟動 project update。
	UpdateProject = "update_project"

	// 沒有 add：建立 job template 需要的是 project 的 use（ADR 0053）。
	ViewJobTemplate   = "view_job_template"
	ChangeJobTemplate = "change_job_template"
	DeleteJobTemplate = "delete_job_template"
	// ExecuteJobTemplate 是啟動 job。
	ExecuteJobTemplate = "execute_job_template"
)

// resourceType 是一種 RBAC 物件。父資源上的角色涵蓋子資源（ADR 0025）。
type resourceType struct {
	name string
	// model 是 API 的 slug 與 permission 中的名稱（DAB 的 model 名稱，沒有底線），空字串時同 name。
	model string
	// service 是 API 的 slug（<service>.<model>）的前半，同 DAB：組織與團隊是 shared，
	// controller 的資源是 awx。
	service string
	// table 是資料表名稱，用於確認物件存在與取得父物件。
	table string
	// parent 是父資源類型，沒有時為空字串；parentColumn 是指向父物件的欄位。
	parent       string
	parentColumn string
	// actions 是 add 以外的動作。add_<name> 由父資源上的角色（或全域）授予。沒有 view 的類型看得到父物件就看得到，
	// 沒有父物件的所有人都看得到（AWX 的 execution environment，見 viewableSQL）。
	actions []string
	// noAdd 表示沒有 add_<name>，能不能建立由其他物件的 permission 決定。
	noAdd bool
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
	// organization_id 是 NULL 時是全域的（ADR 0050）。
	TypeExecutionEnvironment: {
		name: TypeExecutionEnvironment, model: "executionenvironment", service: "awx", table: "execution_environments",
		parent: TypeOrganization, parentColumn: "organization_id", actions: []string{"change", "delete"},
	},
	// project update 的權限來自 project（ADR 0052）。
	TypeProject: {
		name: TypeProject, service: "awx", table: "projects", parent: TypeOrganization, parentColumn: "organization_id",
		actions: []string{"view", "change", "delete", "use", "update"},
	},
	// job 的權限來自 job template，template 刪除後由組織決定（ADR 0053）。
	TypeJobTemplate: {
		name: TypeJobTemplate, model: "jobtemplate", service: "awx", table: "job_templates",
		parent: TypeOrganization, parentColumn: "organization_id",
		actions: []string{"view", "change", "delete", "execute"}, noAdd: true,
	},
}

// modelName 是 API 中的名稱。
func (t *resourceType) modelName() string { return cmp.Or(t.model, t.name) }

// hasView 回傳資源類型有沒有 view permission。
func (t *resourceType) hasView() bool { return slices.Contains(t.actions, "view") }

// viewPermission 是決定看不看得到物件的 permission：資源的 view，沒有時是父資源的。
func (t *resourceType) viewPermission() string {
	if t.hasView() {
		return "view_" + t.name
	}
	return "view_" + t.parent
}

// typeOrder 是列出資源類型的順序。
var typeOrder = []string{
	TypeOrganization, TypeTeam, TypeCredential, TypeInventory, TypeExecutionEnvironment, TypeProject, TypeJobTemplate,
}

// ContentTypes 回傳所有的資源類型。
func ContentTypes() []string { return slices.Clone(typeOrder) }

// ValidContentType 回傳 name 是否為資源類型。
func ValidContentType(name string) bool { return types[name] != nil }

// Permissions 回傳資源類型的所有 permission，含 add_<type>（有的話）。
func Permissions(contentType string) []string {
	t := types[contentType]
	if t == nil {
		return nil
	}
	var perms []string
	if !t.noAdd {
		perms = append(perms, "add_"+t.name)
	}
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
	if (action == "add" && !t.noAdd) || slices.Contains(t.actions, action) {
		return t
	}
	return nil
}

// ContentTypeSlug 回傳資源類型在 API 上的表示（DAB 的 api_slug），例如 shared.team。
// 不認得的類型（較新版本的 migration 加入）原樣回傳。
func ContentTypeSlug(contentType string) string {
	if t := types[contentType]; t != nil {
		return t.service + "." + t.modelName()
	}
	return contentType
}

// ParseContentTypeSlug 是 ContentTypeSlug 的反向；不是已知的類型時 ok 為 false。
func ParseContentTypeSlug(slug string) (contentType string, ok bool) {
	for _, name := range typeOrder {
		if ContentTypeSlug(name) == slug {
			return name, true
		}
	}
	return "", false
}

// PermissionSlug 回傳 permission 在 API 上的表示，例如 shared.view_team。不認得的 permission 原樣回傳。
func PermissionSlug(perm string) string {
	if t := permissionType(perm); t != nil {
		action, _, _ := strings.Cut(perm, "_")
		return t.service + "." + action + "_" + t.modelName()
	}
	return perm
}

// ParsePermissionSlug 是 PermissionSlug 的反向；不是已知的 permission 時 ok 為 false。
func ParsePermissionSlug(slug string) (perm string, ok bool) {
	for _, name := range typeOrder {
		for _, p := range Permissions(name) {
			if PermissionSlug(p) == slug {
				return p, true
			}
		}
	}
	return "", false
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
			if types[name].hasView() {
				allowed[name] = []string{"view_" + name}
			}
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
		if types[name].hasView() {
			auditor = append(auditor, "view_"+name)
		}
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
		{
			ExecutionEnvironmentAdmin, "Has all permissions to a single execution environment",
			TypeExecutionEnvironment, sorted(AllowedPermissions(TypeExecutionEnvironment)[TypeExecutionEnvironment]),
		},
		{
			OrganizationExecutionEnvironmentAdmin, "Has all permissions to execution environments within an organization",
			TypeOrganization, sorted(append(Permissions(TypeExecutionEnvironment), ViewOrganization)),
		},
		{ProjectAdmin, "Has all permissions to a single project", TypeProject, sorted(AllowedPermissions(TypeProject)[TypeProject])},
		{ProjectUse, "Has use permissions to a single project", TypeProject, sorted([]string{ViewProject, UseProject})},
		{ProjectUpdate, "Has update permissions to a single project", TypeProject, sorted([]string{ViewProject, UpdateProject})},
		{
			OrganizationProjectAdmin, "Has all permissions to projects within an organization",
			TypeOrganization, sorted(append(Permissions(TypeProject), ViewOrganization)),
		},
		{
			JobTemplateAdmin, "Has all permissions to a single job template",
			TypeJobTemplate, sorted(AllowedPermissions(TypeJobTemplate)[TypeJobTemplate]),
		},
		{
			JobTemplateExecute, "Has execute permissions to a single job template",
			TypeJobTemplate, sorted([]string{ViewJobTemplate, ExecuteJobTemplate}),
		},
		{
			OrganizationJobTemplateAdmin, "Has all permissions to job templates within an organization",
			TypeOrganization, sorted(append(Permissions(TypeJobTemplate), ViewOrganization)),
		},
	}
}

func sorted(s []string) []string {
	s = slices.Clone(s)
	slices.Sort(s)
	return s
}
