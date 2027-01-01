package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/api/activityapi"
	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/inventory"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

// inv 是列表中的 inventory 與它的關聯物件。
type inv struct {
	inventory.Counted
	identityapi.Common
	org *orgSummary
}

// inventoryJSON 是 AWX InventorySerializer 的欄位與順序。
type inventoryJSON struct {
	ID                           int64            `json:"id"`
	Type                         string           `json:"type"`
	URL                          string           `json:"url"`
	Related                      links            `json:"related"`
	SummaryFields                inventorySummary `json:"summary_fields"`
	Created                      time.Time        `json:"created"`
	Modified                     time.Time        `json:"modified"`
	Name                         string           `json:"name"`
	Description                  string           `json:"description"`
	Organization                 int64            `json:"organization"`
	Kind                         string           `json:"kind"`
	HostFilter                   *string          `json:"host_filter"`
	Variables                    string           `json:"variables"`
	HasActiveFailures            bool             `json:"has_active_failures"`
	TotalHosts                   int64            `json:"total_hosts"`
	HostsWithActiveFailures      int64            `json:"hosts_with_active_failures"`
	TotalGroups                  int64            `json:"total_groups"`
	HasInventorySources          bool             `json:"has_inventory_sources"`
	TotalInventorySources        int64            `json:"total_inventory_sources"`
	InventorySourcesWithFailures int64            `json:"inventory_sources_with_failures"`
	PendingDeletion              bool             `json:"pending_deletion"`
	PreventInstanceGroupFallback bool             `json:"prevent_instance_group_fallback"`
}

type inventorySummary struct {
	Organization *orgSummary  `json:"organization,omitempty"`
	CreatedBy    *userSummary `json:"created_by,omitempty"`
	ModifiedBy   *userSummary `json:"modified_by,omitempty"`
}

// parentSummary 是 host 與 group 的 summary_fields 中的 inventory（AWX 的 SUMMARIZABLE_FK_FIELDS['inventory']）。
type parentSummary struct {
	ID                           int64  `json:"id"`
	Name                         string `json:"name"`
	Description                  string `json:"description"`
	HasActiveFailures            bool   `json:"has_active_failures"`
	TotalHosts                   int64  `json:"total_hosts"`
	HostsWithActiveFailures      int64  `json:"hosts_with_active_failures"`
	TotalGroups                  int64  `json:"total_groups"`
	HasInventorySources          bool   `json:"has_inventory_sources"`
	TotalInventorySources        int64  `json:"total_inventory_sources"`
	InventorySourcesWithFailures int64  `json:"inventory_sources_with_failures"`
	OrganizationID               int64  `json:"organization_id"`
	Kind                         string `json:"kind"`
}

func summarizeInventory(i inventory.Counted) *parentSummary {
	return &parentSummary{
		ID: i.ID, Name: i.Name, Description: i.Description, TotalHosts: i.TotalHosts, TotalGroups: i.TotalGroups, OrganizationID: i.OrganizationID,
	}
}

// AWX 的 HostAccess、GroupAccess 等的訊息。
const (
	msgHostInventory  = "Unable to change inventory on a host."
	msgGroupInventory = "Unable to change inventory on a group."
	msgOtherInventory = "Cannot associate two items from different inventories."
)

func nameField(typ string) render.Field {
	return field("name", render.FieldInfo{
		Type: "string", Required: true, Label: "Name", HelpText: "Name of this " + typ + ".",
		MaxLength: new(maxResourceName), Filterable: new(true),
	})
}

func descriptionField(typ string) render.Field {
	return field("description", render.FieldInfo{
		Type: "string", Label: "Description", HelpText: "Optional description of this " + typ + ".",
		Filterable: new(true), HasDefault: true, Default: "",
	})
}

func variablesField(label string) render.Field {
	return field("variables", render.FieldInfo{
		Type: "json", Label: "Variables", HelpText: label + " variables in JSON or YAML format.",
		Filterable: new(true), HasDefault: true, Default: "",
	})
}

func readOnlyField(name, typ, label, help string, filterable bool) render.Field {
	return field(name, render.FieldInfo{Type: typ, ReadOnly: true, Label: label, HelpText: help, Filterable: new(filterable)})
}

func inventoryFields() []render.Field {
	const deprecated = "This field is deprecated and will be removed in a future release. "
	return append(commonFields("inventory", "Inventory", true),
		nameField("inventory"),
		descriptionField("inventory"),
		field("organization", render.FieldInfo{
			Type: "id", Required: true, Label: "Organization", HelpText: "Organization containing this inventory.", Filterable: new(true),
		}),
		field("kind", render.FieldInfo{
			Type: "choice", Label: "Kind", HelpText: "Kind of inventory being represented.", Filterable: new(true),
			HasDefault: true, Default: "", Choices: [][2]any{{"", "Hosts have a direct link to this inventory."}},
		}),
		readOnlyField("host_filter", "string", "Host filter", "Filter that will be applied to the hosts of this inventory.", false),
		variablesField("Inventory"),
		readOnlyField("has_active_failures", "boolean", "Has active failures", deprecated+"Flag indicating whether any hosts in this inventory have failed.", false),
		readOnlyField("total_hosts", "integer", "Total hosts", deprecated+"Total number of hosts in this inventory.", true),
		readOnlyField("hosts_with_active_failures", "integer", "Hosts with active failures", deprecated+"Number of hosts in this inventory with active failures.", false),
		readOnlyField("total_groups", "integer", "Total groups", deprecated+"Total number of groups in this inventory.", true),
		readOnlyField("has_inventory_sources", "boolean", "Has inventory sources", deprecated+"Flag indicating whether this inventory has any external inventory sources.", false),
		readOnlyField("total_inventory_sources", "integer", "Total inventory sources", "Total number of external inventory sources configured within this inventory.", false),
		readOnlyField("inventory_sources_with_failures", "integer", "Inventory sources with failures", "Number of external inventory sources in this inventory with failures.", false),
		readOnlyField("pending_deletion", "boolean", "Pending deletion", "Flag indicating the inventory is being deleted.", false),
		field("prevent_instance_group_fallback", render.FieldInfo{
			Type: "boolean", Label: "Prevent instance group fallback", Filterable: new(false), HasDefault: true, Default: false,
			HelpText: "Accepted for compatibility. Instance groups are not supported.",
		}),
	)
}

func (s *Server) inventories() *resource.Resource[inv] {
	return &resource.Resource[inv]{
		ListName: "Inventory List", DetailName: "Inventory Detail", Path: "inventories",
		Schema:   inventory.Schema,
		Fields:   inventoryFields(),
		NamedURL: [][]string{{"name"}, {"organization__name"}},
		List:     s.listInventories,
		Count:    s.Inventories.Count,
		Visible: func(ctx context.Context) (query.Cond, error) {
			return s.RBAC.Visible(ctx, currentUser(ctx), rbac.ViewInventory)
		},
		ID:     func(i inv) int64 { return i.ID },
		Render: renderInventory,
		Create: s.createInventory,
		Update: s.updateInventory,
		Delete: s.deleteInventory,
		CanCreate: func(ctx context.Context) (bool, error) {
			return s.RBAC.HasAnywhere(ctx, currentUser(ctx), rbac.AddInventory)
		},
		CanUpdate: func(ctx context.Context, i inv) (bool, error) { return s.canChangeInventory(ctx, i.ID) },
	}
}

func (s *Server) canChangeInventory(ctx context.Context, id int64) (bool, error) {
	return s.RBAC.Has(ctx, currentUser(ctx), rbac.ChangeInventory, &rbac.Object{Type: rbac.TypeInventory, ID: id})
}

func (s *Server) requireChangeInventory(ctx context.Context, id int64) error {
	return s.require(ctx, rbac.ChangeInventory, rbac.TypeInventory, id)
}

func (s *Server) listInventories(ctx context.Context, q *query.Query, limit, offset int) ([]inv, error) {
	items, err := s.Inventories.List(ctx, q, limit, offset)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	cs, err := s.ops.WithCommon(ctx, len(items), func(i int) (*int64, *int64) {
		return items[i].CreatedByID, items[i].ModifiedByID
	})
	if err != nil {
		return nil, err
	}
	orgIDs := make([]int64, len(items))
	for i, x := range items {
		orgIDs[i] = x.OrganizationID
	}
	orgs, err := s.ops.Organizations(ctx, orgIDs)
	if err != nil {
		return nil, err
	}
	out := make([]inv, len(items))
	for i, x := range items {
		out[i] = inv{Counted: x, Common: cs[i]}
		if o, ok := orgs[x.OrganizationID]; ok {
			out[i].org = &orgSummary{ID: o.ID, Name: o.Name, Description: o.Description}
		}
	}
	return out, nil
}

func renderInventory(c *resource.Context, i inv) any {
	var orgName []string
	if i.org != nil {
		orgName = []string{i.org.Name}
	}
	rel := related(c, "inventories", resource.NamedURL([]string{i.Name}, orgName), i.CreatedByID, i.ModifiedByID)
	rel = append(rel, sub(c, "inventories", i.ID, "hosts", "variable_data", "script", "activity_stream", "job_templates", "ad_hoc_commands", "groups", "root_groups")...)
	rel = append(rel, link{"organization", c.URL("organizations", i.OrganizationID)})
	return inventoryJSON{
		ID: i.ID, Type: "inventory", URL: c.URL("inventories", i.ID), Related: rel,
		SummaryFields: inventorySummary{Organization: i.org, CreatedBy: i.CreatedBy, ModifiedBy: i.ModifiedBy},
		Created:       i.Created, Modified: i.Modified, Name: i.Name, Description: i.Description,
		Organization: i.OrganizationID, Variables: i.Variables, TotalHosts: i.TotalHosts, TotalGroups: i.TotalGroups,
		PreventInstanceGroupFallback: i.PreventInstanceGroupFallback,
	}
}

// checkRelated 是 AWX 在建立物件時、欄位驗證之前的權限檢查（BaseAccess.check_related），只對非 superuser：
//
//   - 請求內容為空時只看在任何物件上有沒有 perm，之後交給欄位驗證。
//   - 請求中的 name（關聯物件，類型是 typ）要能解析、看得到，而且在它上面有 perm。沒有出現或為 null 時交給欄位
//     驗證（必填）。看不到與不存在相同回 400，不透露它是否存在。
func (s *Server) checkRelated(ctx context.Context, p *resource.Payload, name, model, typ, perm string) error {
	actor := currentUser(ctx)
	if actor.IsSuperuser {
		return nil
	}
	if p.Empty() {
		return allowed(s.RBAC.HasAnywhere(ctx, actor, perm))
	}
	v, ok := rawValue(p, name)
	if !ok || v == nil {
		return nil
	}
	id, ok := pythonInt(v)
	if !ok {
		return &resource.BadRequestError{Detail: "Bad data found in related field " + name + "."}
	}
	visible, err := s.RBAC.CanViewObject(ctx, actor, rbac.Object{Type: typ, ID: id})
	if err != nil {
		return err
	}
	if !visible {
		return &resource.BadRequestError{Detail: model + " matching query does not exist."}
	}
	return s.require(ctx, perm, typ, id)
}

// commonInput 取出 name、description 與 variables；建立與 PUT 時沒有送出的 description、variables 設為預設值。
// 變數的內容由 core 檢查。
func commonInput(p *resource.Payload) (name, description, variables *string) {
	if v, ok := p.String("name", resource.StringField{Required: true, MaxLength: maxResourceName, NullAsEmpty: true}); ok {
		name = &v
	}
	return name, textInput(p, "description", 0), textInput(p, "variables", 0)
}

// textInput 取出預設值是空字串的欄位。前後的空白對 YAML 有意義，variables 原樣保留。
func textInput(p *resource.Payload, name string, limit int) *string {
	f := resource.StringField{AllowBlank: true, NullAsEmpty: true, MaxLength: limit, KeepWhitespace: name == "variables" || name == "extra_vars"}
	if v, ok := p.String(name, f); ok {
		return &v
	}
	if !p.Partial && !p.Has(name) {
		return new("")
	}
	return nil
}

// boolInput 取出布林欄位，建立與 PUT 時沒有送出則是預設值 def。
func boolInput(p *resource.Payload, name string, def bool) *bool {
	if v, ok := p.Bool(name, resource.BoolField{NullAsFalse: true}); ok {
		return &v
	}
	if !p.Partial && !p.Has(name) {
		return &def
	}
	return nil
}

// inventoryInput 取出 inventory 的欄位。currentOrg 是目前的組織（建立時是 0）：有 inventory 的權限但看不到組織的人，
// 可以送出目前的組織。
func (s *Server) inventoryInput(ctx context.Context, p *resource.Payload, currentOrg int64) (inventory.Changes, error) {
	var ch inventory.Changes
	ch.Name, ch.Description, ch.Variables = commonInput(p)
	ch.PreventInstanceGroupFallback = boolInput(p, "prevent_instance_group_fallback", false)
	id, ok := p.Ref("organization", resource.RefField{Required: true})
	switch {
	case !ok:
	case *id == currentOrg:
		ch.OrganizationID = id
	default:
		visible, err := s.RBAC.CanViewObject(ctx, currentUser(ctx), rbac.Object{Type: rbac.TypeOrganization, ID: *id})
		if err != nil {
			return ch, err
		}
		if !visible {
			p.RefNotFound("organization", *id)
		}
		ch.OrganizationID = id
	}
	// 只有靜態的 inventory。awx.awx.inventory 沒有指定時送出 null。
	if v, ok := p.String("kind", resource.StringField{AllowBlank: true, NullAsEmpty: true}); ok && v != "" {
		p.AddError("kind", `"`+v+`" is not a valid choice.`)
	}
	if v, ok := p.String("host_filter", resource.StringField{AllowBlank: true, NullAsEmpty: true}); ok && v != "" {
		p.AddError("host_filter", "Smart inventories are not supported.")
	}
	return ch, p.Err()
}

func (s *Server) createInventory(ctx context.Context, p *resource.Payload) (inv, error) {
	if err := s.checkRelated(ctx, p, "organization", "Organization", rbac.TypeOrganization, rbac.AddInventory); err != nil {
		return inv{}, err
	}
	ch, err := s.inventoryInput(ctx, p, 0)
	if err != nil {
		return inv{}, err
	}
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return inv{}, err
	}
	var created inventory.Inventory
	err = s.ops.Write(ctx, rb,
		func(ctx context.Context, tx pgx.Tx) error {
			return s.Users.WithTx(tx).ShareOrganization(ctx, *ch.OrganizationID)
		},
		func(ctx context.Context, tx pgx.Tx, rb *rbac.Service, actor identity.User) error {
			err := requireAs(ctx, rb, actor, rbac.AddInventory, rbac.TypeOrganization, *ch.OrganizationID)
			if err == nil {
				created, err = s.Inventories.Create(ctx, tx, &actor.ID, ch.Apply(inventory.Inventory{}))
			}
			return err
		})
	if err != nil {
		return inv{}, ownerGone(err, "organization", *ch.OrganizationID)
	}
	return reload(ctx, s.inventories(), created.ID)
}

// updateInventory 修改 inventory。需要 change_inventory；移到其他組織時另外需要新組織的 add_inventory。
func (s *Server) updateInventory(ctx context.Context, cur inv, p *resource.Payload) (inv, error) {
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return inv{}, err
	}
	actor := currentUser(ctx)
	if err := requireAs(ctx, rb, actor, rbac.ChangeInventory, rbac.TypeInventory, cur.ID); err != nil {
		return inv{}, err
	}
	ch, err := s.inventoryInput(ctx, p, cur.OrganizationID)
	if err != nil {
		return inv{}, err
	}
	check := func(ctx context.Context, rb *rbac.Service, actor identity.User, cur inventory.Inventory) error {
		if err := requireAs(ctx, rb, actor, rbac.ChangeInventory, rbac.TypeInventory, cur.ID); err != nil {
			return err
		}
		if next := ch.Apply(cur).OrganizationID; next != cur.OrganizationID {
			return requireAs(ctx, rb, actor, rbac.AddInventory, rbac.TypeOrganization, next)
		}
		return nil
	}
	if err := check(ctx, rb, actor, cur.Inventory); err != nil {
		return inv{}, err
	}
	var locked inventory.Inventory
	err = s.ops.Write(ctx, rb,
		func(ctx context.Context, tx pgx.Tx) error {
			var err error
			locked, err = s.Inventories.Lock(ctx, tx, cur.ID, ch)
			return err
		},
		func(ctx context.Context, tx pgx.Tx, rb *rbac.Service, actor identity.User) error {
			err := check(ctx, rb, actor, locked)
			if err == nil {
				_, err = s.Inventories.Update(ctx, tx, &actor.ID, locked, ch)
			}
			return err
		})
	if err != nil {
		return inv{}, err
	}
	return reload(ctx, s.inventories(), cur.ID)
}

func (s *Server) deleteInventory(ctx context.Context, i inv) error {
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return err
	}
	if err := requireAs(ctx, rb, currentUser(ctx), rbac.DeleteInventory, rbac.TypeInventory, i.ID); err != nil {
		return err
	}
	var locked inventory.Inventory
	return s.ops.Write(ctx, rb,
		func(ctx context.Context, tx pgx.Tx) error {
			var err error
			locked, err = s.Inventories.Lock(ctx, tx, i.ID, inventory.Changes{})
			return err
		},
		func(ctx context.Context, tx pgx.Tx, rb *rbac.Service, actor identity.User) error {
			if err := requireAs(ctx, rb, actor, rbac.DeleteInventory, rbac.TypeInventory, i.ID); err != nil {
				return err
			}
			return s.Inventories.Delete(ctx, tx, &actor.ID, locked)
		})
}

// editInventory 在一個交易中鎖住 inventory、重新檢查 change_inventory 後執行 fn，修改它的 host 與 group。呼叫端
// 要先檢查過權限，讓沒有權限的請求在欄位驗證之前就回 403。
func (s *Server) editInventory(ctx context.Context, id int64, fn func(ctx context.Context, e *inventory.Edit) error) error {
	rb, err := s.RBAC.PinSettings(ctx)
	if err != nil {
		return err
	}
	var e *inventory.Edit
	err = s.ops.Write(ctx, rb,
		func(ctx context.Context, tx pgx.Tx) error {
			var err error
			e, err = s.Inventories.Edit(ctx, tx, actorID(ctx), id)
			return err
		},
		func(ctx context.Context, _ pgx.Tx, rb *rbac.Service, actor identity.User) error {
			if err := requireAs(ctx, rb, actor, rbac.ChangeInventory, rbac.TypeInventory, id); err != nil {
				return err
			}
			return fn(ctx, e)
		})
	if le, ok := errors.AsType[*inventory.HostLimitError](err); ok {
		return &resource.PermissionError{Detail: le.Error()}
	}
	return err
}

// childInput 取出建立 host 或 group 時的 inventory。
func (s *Server) childInput(ctx context.Context, p *resource.Payload) (int64, error) {
	id, ok := p.Ref("inventory", resource.RefField{Required: true})
	if !ok {
		return 0, nil
	}
	found, err := s.Inventories.ByID(ctx, []int64{*id})
	if err != nil {
		return 0, err
	}
	if _, ok := found[*id]; !ok {
		p.RefNotFound("inventory", *id)
	}
	return *id, nil
}

// inventoryGone 把建立期間 inventory 被刪除的錯誤轉成與一開始就不存在相同的欄位錯誤。子端點的 inventory 來自路徑，
// 不經過這裡，維持 404。
func inventoryGone(err error, p *resource.Payload) error {
	if v, ok := rawValue(p, "inventory"); ok {
		if id, ok := pythonInt(v); ok {
			return ownerGone(err, "inventory", id)
		}
	}
	return err
}

// sameInventory 檢查請求沒有要把 host 或 group 移到其他 inventory（AWX 的 can_change）。
func sameInventory(p *resource.Payload, current int64, msg string) error {
	if v, ok := rawValue(p, "inventory"); ok {
		if id, ok := pythonInt(v); ok && id != current {
			return &resource.PermissionError{Detail: msg}
		}
	}
	return nil
}

// variableData 是 variable_data/：變數以 JSON 物件讀寫，PUT 與 PATCH 都取代全部的內容（同 AWX）。
func variableData[P any](s *Server, name string, parent *resource.Resource[P], variables func(P) string,
	update func(ctx context.Context, item P, p *resource.Payload) (P, error),
) *resource.SubView[P] {
	parse := func(item P) (any, error) { return inventory.ParseVariables(variables(item)) }
	return &resource.SubView[P]{
		Name: name, Parent: parent, Path: "variable_data",
		Get: func(_ *http.Request, item P) (any, error) { return parse(item) },
		Update: func(ctx context.Context, item P, p *resource.Payload) (any, error) {
			vars, err := p.Object()
			if err != nil {
				return nil, err
			}
			text, err := json.Marshal(string(vars))
			if err != nil {
				return nil, err
			}
			item, err = update(ctx, item, resource.NewPayload(map[string]json.RawMessage{"variables": text}, true))
			if err != nil {
				return nil, err
			}
			return parse(item)
		},
	}
}

// inventoryScript 是 script/：ansible 的 inventory script 的輸出（AWX 的 InventoryScriptView）。參數 hostvars、
// towervars、all（包含停用的 host）只要有值就成立；host 只回傳這個 host 的變數。
func (s *Server) inventoryScript(r *http.Request, i inv) (any, error) {
	v := r.URL.Query()
	if v.Get("subset") != "" {
		return nil, &resource.BadRequestError{Detail: "Subset does not use any supported syntax."}
	}
	all := v.Get("all") != ""
	if name := v.Get("host"); name != "" {
		q := query.New(inventory.HostSchema)
		q.And(inventory.HostSchema.Eq("inventory", i.ID))
		q.And(inventory.HostSchema.Eq("name", name))
		if !all {
			q.And(inventory.HostSchema.Eq("enabled", true))
		}
		hosts, err := s.Inventories.ListHosts(r.Context(), q, 1, 0)
		if err != nil {
			return nil, err
		}
		if len(hosts) == 0 {
			return nil, core.ErrNotFound
		}
		return inventory.ParseVariables(hosts[0].Variables)
	}
	return s.Inventories.Data(r.Context(), i.ID, inventory.DataOptions{
		HostVars: v.Get("hostvars") != "", RemoteVars: v.Get("towervars") != "", Disabled: all,
	})
}

// registerInventories 掛上 inventories/、hosts/、groups/ 與它們的子端點（ADR 0045）。
func (s *Server) registerInventories(mux *http.ServeMux, prefix string, orgs *resource.Resource[organization], activity *resource.Resource[activityapi.Entry]) (invs *resource.Resource[inv], hosts *resource.Resource[host], groups *resource.Resource[group]) {
	invs, hosts, groups = s.inventories(), s.hosts(), s.groups()
	resource.Register(mux, s.api, prefix, invs)
	resource.Register(mux, s.api, prefix, hosts)
	resource.Register(mux, s.api, prefix, groups)
	resource.RegisterSubView(mux, s.api, prefix, variableData(s, "Inventory Variable Data", invs, func(i inv) string { return i.Variables }, s.updateInventory))
	resource.RegisterSubView(mux, s.api, prefix, variableData(s, "Host Variable Data", hosts, func(h host) string { return h.Variables }, s.updateHost))
	resource.RegisterSubView(mux, s.api, prefix, variableData(s, "Group Variable Data", groups, func(g group) string { return g.Variables }, s.updateGroup))
	resource.RegisterSubView(mux, s.api, prefix, &resource.SubView[inv]{
		Name: "Inventory Script", Parent: invs, Path: "script", Get: s.inventoryScript,
	})

	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[organization, inv]{
		Name: "Organization Inventories List", Parent: orgs, Child: invs, Path: "inventories",
		Filter: func(o organization) query.Cond { return inventory.Schema.Eq("organization", o.ID) },
	})
	canChange := func(ctx context.Context, i inv) (bool, error) { return s.canChangeInventory(ctx, i.ID) }
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[inv, host]{
		Name: "Inventory Hosts List", Parent: invs, Child: hosts, Path: "hosts", CanCreate: canChange,
		Filter: func(i inv) query.Cond { return inventory.HostSchema.Eq("inventory", i.ID) },
		Create: func(ctx context.Context, i inv, p *resource.Payload) (host, error) {
			return s.createHostIn(ctx, p, i.ID, 0)
		},
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[inv, group]{
		Name: "Inventory Groups List", Parent: invs, Child: groups, Path: "groups", CanCreate: canChange,
		Filter: func(i inv) query.Cond { return inventory.GroupSchema.Eq("inventory", i.ID) },
		Create: func(ctx context.Context, i inv, p *resource.Payload) (group, error) {
			return s.createGroupIn(ctx, p, i.ID, nil)
		},
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[inv, group]{
		Name: "Inventory Root Groups List", Parent: invs, Child: groups, Path: "root_groups",
		Filter: func(i inv) query.Cond { return inventory.RootGroups(i.ID) },
	})
	s.registerMembers(mux, prefix, hosts, groups)

	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[inv, activityapi.Entry]{
		Name: "Inventory Activity Stream List", Parent: invs, Child: activity, Path: "activity_stream",
		Filter: func(i inv) query.Cond { return audit.AboutInventory(i.ID) },
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[host, activityapi.Entry]{
		Name: "Host Activity Stream List", Parent: hosts, Child: activity, Path: "activity_stream",
		Filter: func(h host) query.Cond { return audit.ObjectIs(audit.TypeHost, h.ID) },
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[group, activityapi.Entry]{
		Name: "Group Activity Stream List", Parent: groups, Child: activity, Path: "activity_stream",
		Filter: func(g group) query.Cond { return audit.ObjectIs(audit.TypeGroup, g.ID) },
	})
	return invs, hosts, groups
}
