package controller

import (
	"context"
	"net/http"
	"time"

	"github.com/elleryq/playcue/internal/api/identityapi"
	"github.com/elleryq/playcue/internal/api/render"
	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/core/inventory"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/store/db"
)

// maxInstanceID 是 AWX Host.instance_id 的長度上限。
const maxInstanceID = 1024

// host 是列表中的 host 與它的關聯物件。
type host struct {
	inventory.Host
	identityapi.Common
	parent inventory.Counted
	org    string // inventory 的組織名稱，給 named URL 使用
	groups inventory.GroupSummary
	recent []db.ListHostRecentJobsRow // 新的在前，只有看得到的 job
}

// hostJSON 是 AWX HostSerializer 的欄位與順序。
type hostJSON struct {
	ID                   int64       `json:"id"`
	Type                 string      `json:"type"`
	URL                  string      `json:"url"`
	Related              links       `json:"related"`
	SummaryFields        hostSummary `json:"summary_fields"`
	Created              time.Time   `json:"created"`
	Modified             time.Time   `json:"modified"`
	Name                 string      `json:"name"`
	Description          string      `json:"description"`
	Inventory            int64       `json:"inventory"`
	Enabled              bool        `json:"enabled"`
	InstanceID           string      `json:"instance_id"`
	Variables            string      `json:"variables"`
	HasActiveFailures    bool        `json:"has_active_failures"`
	HasInventorySources  bool        `json:"has_inventory_sources"`
	LastJob              *int64      `json:"last_job"`
	LastJobHostSummary   *int64      `json:"last_job_host_summary"`
	AnsibleFactsModified *time.Time  `json:"ansible_facts_modified"`
}

type hostSummary struct {
	Inventory          *parentSummary     `json:"inventory,omitempty"`
	LastJob            *hostJobSummary    `json:"last_job,omitempty"`
	LastJobHostSummary *hostResultSummary `json:"last_job_host_summary,omitempty"`
	CreatedBy          *userSummary       `json:"created_by,omitempty"`
	ModifiedBy         *userSummary       `json:"modified_by,omitempty"`
	Groups             hostGroups         `json:"groups"`
	RecentJobs         []hostRecentJob    `json:"recent_jobs"`
}

type hostJobSummary struct {
	lastJobSummary
	JobTemplateID   *int64  `json:"job_template_id,omitempty"`
	JobTemplateName *string `json:"job_template_name,omitempty"`
}

type hostResultSummary struct {
	ID     int64 `json:"id"`
	Failed bool  `json:"failed"`
}

// hostRecentJob 的 name 是 job template 的名稱，已經刪除時是空字串。
type hostRecentJob struct {
	ID       int64      `json:"id"`
	Name     string     `json:"name"`
	Type     job.Type   `json:"type"`
	Status   job.Status `json:"status"`
	Finished *time.Time `json:"finished"`
}

type hostGroups struct {
	Count   int64            `json:"count"`
	Results []activityObject `json:"results"`
}

func hostFields() []render.Field {
	return append(commonFields("host", "Host", true),
		nameField("host"),
		descriptionField("host"),
		field("inventory", render.FieldInfo{Type: "id", Required: true, Label: "Inventory", Filterable: new(true)}),
		field("enabled", render.FieldInfo{
			Type: "boolean", Label: "Enabled", HelpText: "Is this host online and available for running jobs?",
			Filterable: new(true), HasDefault: true, Default: true,
		}),
		field("instance_id", render.FieldInfo{
			Type: "string", Label: "Instance id", HelpText: "The value used by the remote inventory source to uniquely identify the host",
			MaxLength: new(maxInstanceID), Filterable: new(true), HasDefault: true, Default: "",
		}),
		variablesField("Host"),
		readOnlyField("has_active_failures", "field", "Has active failures", "", false),
		readOnlyField("has_inventory_sources", "field", "Has inventory sources", "", false),
		readOnlyField("last_job", "id", "Last job", "", false),
		readOnlyField("last_job_host_summary", "id", "Last job host summary", "", false),
		readOnlyField("ansible_facts_modified", "datetime", "Ansible facts modified", "The date and time ansible_facts was last modified.", false),
	)
}

// fixedInventory 回傳 fields，其中的 inventory 是唯讀的：建立之後不能修改。
func fixedInventory(fields []render.Field) []render.Field {
	for i := range fields {
		if fields[i].Name == "inventory" {
			fields[i].Info.ReadOnly, fields[i].Info.Required = true, false
		}
	}
	return fields
}

func (s *Server) hosts() *resource.Resource[host] {
	return &resource.Resource[host]{
		ListName: "Host List", DetailName: "Host Detail", Path: "hosts",
		Schema:       inventory.HostSchema,
		Fields:       hostFields(),
		DetailFields: fixedInventory(hostFields()),
		NamedURL:     [][]string{{"name"}, {"inventory__name"}, {"inventory__organization__name"}},
		List:         s.listHosts,
		Count:        s.Inventories.CountHosts,
		Visible:      s.visibleInInventory,
		ID:           func(h host) int64 { return h.ID },
		Render:       renderHost,
		Create: func(ctx context.Context, p *resource.Payload) (host, error) {
			if err := s.checkRelated(ctx, p, "inventory", "Inventory", rbac.TypeInventory, rbac.ChangeInventory); err != nil {
				return host{}, err
			}
			created, err := s.createHost(ctx, p, 0)
			return created, inventoryGone(err, p)
		},
		Update: s.updateHost,
		Delete: func(ctx context.Context, h host) error {
			if err := s.requireChangeInventory(ctx, h.InventoryID); err != nil {
				return err
			}
			return s.editInventory(ctx, h.InventoryID, func(ctx context.Context, e *inventory.Edit) error { return e.DeleteHost(ctx, h.ID) })
		},
		CanCreate: s.canChangeAnyInventory,
		CanUpdate: func(ctx context.Context, h host) (bool, error) { return s.canChangeInventory(ctx, h.InventoryID) },
	}
}

// visibleInInventory 是 host 與 group 的可見範圍：看得到 inventory 就看得到。
func (s *Server) visibleInInventory(ctx context.Context) (query.Cond, error) {
	return s.RBAC.VisibleThrough(ctx, currentUser(ctx), rbac.ViewInventory, "inventory_id")
}

func (s *Server) canChangeAnyInventory(ctx context.Context) (bool, error) {
	return s.RBAC.HasAnywhere(ctx, currentUser(ctx), rbac.ChangeInventory)
}

// parents 回傳 inventory 與它們的組織名稱。
func (s *Server) parents(ctx context.Context, ids []int64) (map[int64]inventory.Counted, map[int64]string, error) {
	invs, err := s.Inventories.ByID(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	var orgIDs []int64
	for _, i := range invs {
		orgIDs = append(orgIDs, i.OrganizationID)
	}
	orgs, err := s.ops.Organizations(ctx, orgIDs)
	if err != nil {
		return nil, nil, err
	}
	names := map[int64]string{}
	for id, i := range invs {
		names[id] = orgs[i.OrganizationID].Name
	}
	return invs, names, nil
}

func (s *Server) listHosts(ctx context.Context, q *query.Query, limit, offset int) ([]host, error) {
	items, err := s.Inventories.ListHosts(ctx, q, limit, offset)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	cs, err := s.ops.WithCommon(ctx, len(items), func(i int) (*int64, *int64) {
		return items[i].CreatedByID, items[i].ModifiedByID
	})
	if err != nil {
		return nil, err
	}
	ids, invIDs := make([]int64, len(items)), make([]int64, len(items))
	for i, h := range items {
		ids[i], invIDs[i] = h.ID, h.InventoryID
	}
	invs, orgs, err := s.parents(ctx, invIDs)
	if err != nil {
		return nil, err
	}
	groups, err := s.Inventories.GroupSummaries(ctx, ids)
	if err != nil {
		return nil, err
	}
	// 看得到 host 的人不一定看得到 job，範圍與 jobs 的 Visible 相同。
	visible, err := s.RBAC.AccessibleIDs(ctx, currentUser(ctx), rbac.ViewJobTemplate)
	if err != nil {
		return nil, err
	}
	rows, err := db.New(s.DB).ListHostRecentJobs(ctx, db.ListHostRecentJobsParams{
		Ids: ids, AllJobs: visible.All, TemplateIds: visible.Objects, OrganizationIds: visible.Parents,
	})
	if err != nil {
		return nil, err
	}
	recent := map[int64][]db.ListHostRecentJobsRow{}
	for _, r := range rows {
		recent[r.HostID] = append(recent[r.HostID], r)
	}
	out := make([]host, len(items))
	for i, h := range items {
		out[i] = host{Host: h, Common: cs[i], parent: invs[h.InventoryID], org: orgs[h.InventoryID], groups: groups[h.ID], recent: recent[h.ID]}
	}
	return out, nil
}

func renderHost(c *resource.Context, h host) any {
	rel := related(c, "hosts", resource.NamedURL([]string{h.Name}, []string{h.parent.Name}, []string{h.org}), h.CreatedByID, h.ModifiedByID)
	rel = append(rel, sub(c, "hosts", h.ID, "variable_data", "groups", "all_groups", "job_events", "job_host_summaries", "activity_stream")...)
	rel = append(rel, link{"inventory", c.URL("inventories", h.InventoryID)})
	groups := hostGroups{Count: h.groups.Total, Results: []activityObject{}}
	for _, g := range h.groups.Groups {
		groups.Results = append(groups.Results, activityObject{g.ID, g.Name})
	}
	out := hostJSON{
		ID: h.ID, Type: "host", URL: c.URL("hosts", h.ID), Related: rel,
		SummaryFields: hostSummary{
			Inventory: summarizeInventory(h.parent), CreatedBy: h.CreatedBy, ModifiedBy: h.ModifiedBy,
			Groups: groups, RecentJobs: []hostRecentJob{},
		},
		Created: h.Created, Modified: h.Modified, Name: h.Name, Description: h.Description,
		Inventory: h.InventoryID, Enabled: h.Enabled, InstanceID: h.InstanceID, Variables: h.Variables,
	}
	for i, r := range h.recent {
		name := ""
		if r.TemplateName != nil {
			name = *r.TemplateName
		}
		out.SummaryFields.RecentJobs = append(out.SummaryFields.RecentJobs, hostRecentJob{r.ID, name, job.TypeJob, job.Status(r.Status), r.Finished})
		if i > 0 {
			continue
		}
		out.HasActiveFailures, out.LastJob, out.LastJobHostSummary = r.HostFailed, &r.ID, &r.SummaryID
		out.Related = append(out.Related, link{"last_job", c.URL("jobs", r.ID)}, link{"last_job_host_summary", c.URL("job_host_summaries", r.SummaryID)})
		out.SummaryFields.LastJob = &hostJobSummary{
			lastJobSummary: lastJobSummary{
				objectSummary: objectSummary{r.ID, r.Name, r.Description}, Finished: r.Finished, Status: job.Status(r.Status), Failed: r.Failed, CanceledOn: r.CanceledOn,
			},
			JobTemplateID: r.TemplateID, JobTemplateName: r.TemplateName,
		}
		out.SummaryFields.LastJobHostSummary = &hostResultSummary{r.SummaryID, r.HostFailed}
	}
	return out
}

func hostInput(p *resource.Payload) inventory.HostChanges {
	var ch inventory.HostChanges
	ch.Name, ch.Description, ch.Variables = commonInput(p)
	ch.Enabled = boolInput(p, "enabled", true)
	ch.InstanceID = textInput(p, "instance_id", maxInstanceID)
	return ch
}

// createHost 建立 host；groupID 不是 0 時在同一個交易中加入這個 group。權限由呼叫端先檢查。
func (s *Server) createHost(ctx context.Context, p *resource.Payload, groupID int64) (host, error) {
	ch := hostInput(p)
	invID, err := s.childInput(ctx, p)
	if err != nil {
		return host{}, err
	}
	if err := p.Err(); err != nil {
		return host{}, err
	}
	var created inventory.Host
	err = s.editInventory(ctx, invID, func(ctx context.Context, e *inventory.Edit) error {
		var err error
		created, err = e.CreateHost(ctx, ch.Apply(inventory.Host{}))
		if err != nil || groupID == 0 {
			return err
		}
		return e.SetHost(ctx, groupID, created.ID, true)
	})
	if err != nil {
		return host{}, err
	}
	return reload(ctx, s.hosts(), created.ID)
}

// createHostIn 在 inventory（與 group）之下建立 host，請求中的 inventory 被取代（AWX 的 parent_key）。
func (s *Server) createHostIn(ctx context.Context, p *resource.Payload, invID, groupID int64) (host, error) {
	if err := s.requireChangeInventory(ctx, invID); err != nil {
		return host{}, err
	}
	p.Set("inventory", invID)
	return s.createHost(ctx, p, groupID)
}

func (s *Server) updateHost(ctx context.Context, cur host, p *resource.Payload) (host, error) {
	if err := sameInventory(p, cur.InventoryID, msgHostInventory); err != nil {
		return host{}, err
	}
	if err := s.requireChangeInventory(ctx, cur.InventoryID); err != nil {
		return host{}, err
	}
	ch := hostInput(p)
	if err := p.Err(); err != nil {
		return host{}, err
	}
	err := s.editInventory(ctx, cur.InventoryID, func(ctx context.Context, e *inventory.Edit) error {
		_, err := e.UpdateHost(ctx, cur.ID, ch)
		return err
	})
	if err != nil {
		return host{}, err
	}
	return reload(ctx, s.hosts(), cur.ID)
}

// registerMembers 掛上 host 與 group 之間的子端點。
func (s *Server) registerMembers(mux *http.ServeMux, prefix string, hosts *resource.Resource[host], groups *resource.Resource[group]) {
	canChangeGroup := func(ctx context.Context, g group) (bool, error) { return s.canChangeInventory(ctx, g.InventoryID) }
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[host, group]{
		Name: "Host Groups List", Parent: hosts, Child: groups, Path: "groups",
		Filter: func(h host) query.Cond { return inventory.HostGroups(h.ID) },
		Associate: func(ctx context.Context, h host, g group) error {
			return s.linkMember(ctx, h.InventoryID, g.InventoryID, func(ctx context.Context, e *inventory.Edit) error { return e.SetHost(ctx, g.ID, h.ID, true) })
		},
		Disassociate: func(ctx context.Context, h host, g group) error {
			return s.linkMember(ctx, h.InventoryID, g.InventoryID, func(ctx context.Context, e *inventory.Edit) error { return e.SetHost(ctx, g.ID, h.ID, false) })
		},
		Create: func(ctx context.Context, h host, p *resource.Payload) (group, error) {
			return s.createGroupIn(ctx, p, h.InventoryID, func(ctx context.Context, e *inventory.Edit, id int64) error {
				return e.SetHost(ctx, id, h.ID, true)
			})
		},
		CanCreate: func(ctx context.Context, h host) (bool, error) { return s.canChangeInventory(ctx, h.InventoryID) },
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[host, group]{
		Name: "Host All Groups List", Parent: hosts, Child: groups, Path: "all_groups",
		Filter: func(h host) query.Cond { return inventory.AllHostGroups(h.ID) },
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[group, host]{
		Name: "Group Hosts List", Parent: groups, Child: hosts, Path: "hosts",
		Filter: func(g group) query.Cond { return inventory.GroupHosts(g.ID) },
		Associate: func(ctx context.Context, g group, h host) error {
			return s.linkMember(ctx, g.InventoryID, h.InventoryID, func(ctx context.Context, e *inventory.Edit) error { return e.SetHost(ctx, g.ID, h.ID, true) })
		},
		Disassociate: func(ctx context.Context, g group, h host) error {
			return s.linkMember(ctx, g.InventoryID, h.InventoryID, func(ctx context.Context, e *inventory.Edit) error { return e.SetHost(ctx, g.ID, h.ID, false) })
		},
		Create: func(ctx context.Context, g group, p *resource.Payload) (host, error) {
			return s.createHostIn(ctx, p, g.InventoryID, g.ID)
		},
		CanCreate: canChangeGroup,
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[group, host]{
		Name: "Group All Hosts List", Parent: groups, Child: hosts, Path: "all_hosts",
		Filter: func(g group) query.Cond { return inventory.AllGroupHosts(g.ID) },
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[group, group]{
		Name: "Group Children List", Parent: groups, Child: groups, Path: "children",
		Filter: func(g group) query.Cond { return inventory.GroupChildren(g.ID) },
		Associate: func(ctx context.Context, g, child group) error {
			return s.linkMember(ctx, g.InventoryID, child.InventoryID, func(ctx context.Context, e *inventory.Edit) error { return e.SetChild(ctx, g.ID, child.ID, true) })
		},
		Disassociate: func(ctx context.Context, g, child group) error {
			return s.linkMember(ctx, g.InventoryID, child.InventoryID, func(ctx context.Context, e *inventory.Edit) error { return e.SetChild(ctx, g.ID, child.ID, false) })
		},
		Create: func(ctx context.Context, g group, p *resource.Payload) (group, error) {
			return s.createGroupIn(ctx, p, g.InventoryID, func(ctx context.Context, e *inventory.Edit, id int64) error {
				return e.SetChild(ctx, g.ID, id, true)
			})
		},
		CanCreate: canChangeGroup,
	})
	resource.RegisterSubList(mux, s.api, prefix, &resource.SubList[group, group]{
		Name: "Potential Children List", Parent: groups, Child: groups, Path: "potential_children",
		Filter: func(g group) query.Cond { return inventory.PotentialChildren(g.Group) },
	})
}

// linkMember 修改 host、group 之間的關聯，兩者必須屬於同一個 inventory。
func (s *Server) linkMember(ctx context.Context, invID, other int64, fn func(context.Context, *inventory.Edit) error) error {
	if err := s.requireChangeInventory(ctx, invID); err != nil {
		return err
	}
	if invID != other {
		return &resource.BadRequestError{Detail: msgOtherInventory}
	}
	return s.editInventory(ctx, invID, fn)
}
