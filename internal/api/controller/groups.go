package controller

import (
	"context"
	"time"

	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/core/inventory"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
)

// group 是列表中的 group 與它的關聯物件。
type group struct {
	inventory.Group
	identityapi.Common
	parent inventory.Counted
	org    string // inventory 的組織名稱，給 named URL 使用
}

// groupJSON 是 AWX GroupSerializer 的欄位與順序。
type groupJSON struct {
	ID            int64        `json:"id"`
	Type          string       `json:"type"`
	URL           string       `json:"url"`
	Related       links        `json:"related"`
	SummaryFields groupSummary `json:"summary_fields"`
	Created       time.Time    `json:"created"`
	Modified      time.Time    `json:"modified"`
	Name          string       `json:"name"`
	Description   string       `json:"description"`
	Inventory     int64        `json:"inventory"`
	Variables     string       `json:"variables"`
}

type groupSummary struct {
	Inventory  *parentSummary `json:"inventory,omitempty"`
	CreatedBy  *userSummary   `json:"created_by,omitempty"`
	ModifiedBy *userSummary   `json:"modified_by,omitempty"`
}

func groupFields() []render.Field {
	return append(commonFields("group", "Group", true),
		nameField("group"),
		descriptionField("group"),
		field("inventory", render.FieldInfo{Type: "id", Required: true, Label: "Inventory", Filterable: new(true)}),
		variablesField("Group"),
	)
}

func (s *Server) groups() *resource.Resource[group] {
	return &resource.Resource[group]{
		ListName: "Group List", DetailName: "Group Detail", Path: "groups",
		Schema:       inventory.GroupSchema,
		Fields:       groupFields(),
		DetailFields: fixedInventory(groupFields()),
		NamedURL:     [][]string{{"name"}, {"inventory__name"}, {"inventory__organization__name"}},
		List:         s.listGroups,
		Count:        s.Inventories.CountGroups,
		Visible:      s.visibleInInventory,
		ID:           func(g group) int64 { return g.ID },
		Render:       renderGroup,
		Create: func(ctx context.Context, p *resource.Payload) (group, error) {
			if err := s.checkRelated(ctx, p, "inventory", "Inventory", rbac.TypeInventory, rbac.ChangeInventory); err != nil {
				return group{}, err
			}
			created, err := s.createGroup(ctx, p, nil)
			return created, inventoryGone(err, p)
		},
		Update: s.updateGroup,
		// 同 AWX 的 delete_recursive：只屬於這個 group 的 host 與子 group 一併刪除。
		Delete: func(ctx context.Context, g group) error {
			if err := s.requireChangeInventory(ctx, g.InventoryID); err != nil {
				return err
			}
			return s.editInventory(ctx, g.InventoryID, func(ctx context.Context, e *inventory.Edit) error { return e.DeleteGroup(ctx, g.ID) })
		},
		CanCreate: s.canChangeAnyInventory,
		CanUpdate: func(ctx context.Context, g group) (bool, error) { return s.canChangeInventory(ctx, g.InventoryID) },
	}
}

func (s *Server) listGroups(ctx context.Context, q *query.Query, limit, offset int) ([]group, error) {
	items, err := s.Inventories.ListGroups(ctx, q, limit, offset)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	cs, err := s.ops.WithCommon(ctx, len(items), func(i int) (*int64, *int64) {
		return items[i].CreatedByID, items[i].ModifiedByID
	})
	if err != nil {
		return nil, err
	}
	invIDs := make([]int64, len(items))
	for i, g := range items {
		invIDs[i] = g.InventoryID
	}
	invs, orgs, err := s.parents(ctx, invIDs)
	if err != nil {
		return nil, err
	}
	out := make([]group, len(items))
	for i, g := range items {
		out[i] = group{Group: g, Common: cs[i], parent: invs[g.InventoryID], org: orgs[g.InventoryID]}
	}
	return out, nil
}

func renderGroup(c *resource.Context, g group) any {
	rel := related(c, "groups", resource.NamedURL([]string{g.Name}, []string{g.parent.Name}, []string{g.org}), g.CreatedByID, g.ModifiedByID)
	rel = append(rel, sub(c, "groups", g.ID, "variable_data", "hosts", "potential_children", "children", "all_hosts", "job_events", "job_host_summaries", "activity_stream")...)
	rel = append(rel, link{"inventory", c.URL("inventories", g.InventoryID)})
	return groupJSON{
		ID: g.ID, Type: "group", URL: c.URL("groups", g.ID), Related: rel,
		SummaryFields: groupSummary{Inventory: summarizeInventory(g.parent), CreatedBy: g.CreatedBy, ModifiedBy: g.ModifiedBy},
		Created:       g.Created, Modified: g.Modified, Name: g.Name, Description: g.Description,
		Inventory: g.InventoryID, Variables: g.Variables,
	}
}

func groupInput(p *resource.Payload) inventory.GroupChanges {
	var ch inventory.GroupChanges
	ch.Name, ch.Description, ch.Variables = commonInput(p)
	return ch
}

// createGroup 建立 group；attach 不是 nil 時在同一個交易中以它建立關聯，id 是新的 group。權限由呼叫端先檢查。
func (s *Server) createGroup(ctx context.Context, p *resource.Payload, attach func(ctx context.Context, e *inventory.Edit, id int64) error) (group, error) {
	ch := groupInput(p)
	invID, err := s.childInput(ctx, p)
	if err != nil {
		return group{}, err
	}
	if err := p.Err(); err != nil {
		return group{}, err
	}
	var created inventory.Group
	err = s.editInventory(ctx, invID, func(ctx context.Context, e *inventory.Edit) error {
		var err error
		created, err = e.CreateGroup(ctx, ch.Apply(inventory.Group{}))
		if err != nil || attach == nil {
			return err
		}
		return attach(ctx, e, created.ID)
	})
	if err != nil {
		return group{}, err
	}
	return reload(ctx, s.groups(), created.ID)
}

// createGroupIn 在 inventory 之下建立 group，請求中的 inventory 被取代（AWX 的 parent_key）。
func (s *Server) createGroupIn(ctx context.Context, p *resource.Payload, invID int64, attach func(ctx context.Context, e *inventory.Edit, id int64) error) (group, error) {
	if err := s.requireChangeInventory(ctx, invID); err != nil {
		return group{}, err
	}
	p.Set("inventory", invID)
	return s.createGroup(ctx, p, attach)
}

func (s *Server) updateGroup(ctx context.Context, cur group, p *resource.Payload) (group, error) {
	if err := sameInventory(p, cur.InventoryID, msgGroupInventory); err != nil {
		return group{}, err
	}
	if err := s.requireChangeInventory(ctx, cur.InventoryID); err != nil {
		return group{}, err
	}
	ch := groupInput(p)
	if err := p.Err(); err != nil {
		return group{}, err
	}
	err := s.editInventory(ctx, cur.InventoryID, func(ctx context.Context, e *inventory.Edit) error {
		_, err := e.UpdateGroup(ctx, cur.ID, ch)
		return err
	})
	if err != nil {
		return group{}, err
	}
	return reload(ctx, s.groups(), cur.ID)
}
