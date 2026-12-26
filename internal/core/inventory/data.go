package inventory

import (
	"context"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/elleryq/playcue/internal/store/db"
)

// DataOptions 是 Data 的選項。
type DataOptions struct {
	// HostVars 為 true 時加上 _meta.hostvars。
	HostVars bool
	// RemoteVars 為 true 時，hostvars 中加上 remote_tower_enabled、remote_tower_id 等（AWX 的 towervars）。
	RemoteVars bool
	// Disabled 為 true 時包含停用的 host。
	Disabled bool
}

// GroupData 是 Data 中的一個 group。
type GroupData struct {
	Hosts    []string       `json:"hosts,omitempty"`
	Children []string       `json:"children,omitempty"`
	Vars     map[string]any `json:"vars,omitempty"`
}

// Data 回傳 ansible 的動態 inventory 格式（inventory script 的 --list）的內容，轉成 JSON 後使用；格式同 AWX 的
// get_script_data。沒有所屬 group 的 host 在 all 之下，所有的 group（包括空的）都是 all 的子 group。
//
// 這是 inventory script 的輸出格式，與 ansible 的 yaml plugin 讀取的靜態檔案不同，執行 job 時要以可執行的 script
// 提供（#59）。inventory 不存在時回傳 core.ErrNotFound。
//
// 所有查詢在同一個 snapshot 中讀取，所以 Service 的 conn 必須是連線池，不能是已經執行過查詢的交易。
func (s *Service) Data(ctx context.Context, id int64, o DataOptions) (map[string]any, error) {
	var out map[string]any
	err := pgx.BeginFunc(ctx, s.conn, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY")
		if err == nil {
			out, err = data(ctx, db.New(tx), id, o)
		}
		return err
	})
	return out, err
}

func data(ctx context.Context, q *db.Queries, id int64, o DataOptions) (map[string]any, error) {
	variables, err := q.GetInventoryVariables(ctx, id)
	if err != nil {
		return nil, notFound(err)
	}
	hosts, err := q.ListInventoryHosts(ctx, id)
	if err != nil {
		return nil, err
	}
	groups, err := q.ListInventoryGroups(ctx, id)
	if err != nil {
		return nil, err
	}
	members, err := q.ListInventoryGroupHosts(ctx, id)
	if err != nil {
		return nil, err
	}
	children, err := q.ListInventoryGroupChildren(ctx, id)
	if err != nil {
		return nil, err
	}

	all := &GroupData{}
	if all.Vars, err = storedVariables("inventory", id, variables); err != nil {
		return nil, err
	}
	hostNames, hostVars := map[int64]string{}, map[string]map[string]any{}
	for _, h := range hosts {
		if !h.Enabled && !o.Disabled {
			continue
		}
		hostNames[h.ID] = h.Name
		if !o.HostVars {
			continue
		}
		vars, err := storedVariables("host", h.ID, h.Variables)
		if err != nil {
			return nil, err
		}
		if o.RemoteVars {
			for _, prefix := range []string{"remote_host", "remote_tower"} {
				vars[prefix+"_enabled"] = strconv.FormatBool(h.Enabled) // AWX 輸出字串
				vars[prefix+"_id"] = h.ID
			}
		}
		hostVars[h.Name] = vars
	}
	byID := map[int64]*GroupData{}
	names := map[int64]string{}
	for _, g := range groups {
		d := &GroupData{}
		if d.Vars, err = storedVariables("group", g.ID, g.Variables); err != nil {
			return nil, err
		}
		byID[g.ID], names[g.ID] = d, g.Name
		all.Children = append(all.Children, g.Name)
	}
	grouped := map[int64]bool{}
	for _, m := range members {
		d, name := byID[m.GroupID], hostNames[m.HostID]
		if d == nil || name == "" {
			continue
		}
		d.Hosts = append(d.Hosts, name)
		grouped[m.HostID] = true
	}
	for _, c := range children {
		if d, name := byID[c.ParentID], names[c.ChildID]; d != nil && name != "" {
			d.Children = append(d.Children, name)
		}
	}
	for _, h := range hosts {
		if name := hostNames[h.ID]; name != "" && !grouped[h.ID] {
			all.Hosts = append(all.Hosts, name)
		}
	}

	out := map[string]any{"all": all}
	for id, d := range byID {
		if len(d.Hosts) > 0 || len(d.Children) > 0 || len(d.Vars) > 0 {
			out[names[id]] = d
		}
	}
	if o.HostVars {
		out["_meta"] = map[string]any{"hostvars": hostVars}
	}
	return out, nil
}

// storedVariables 解析已經存放的變數。寫入時檢查過，無法解析時失敗，而不是以缺少變數的 inventory 執行；錯誤不包含
// 變數的內容。
func storedVariables(typ string, id int64, s string) (map[string]any, error) {
	v, err := ParseVariables(s)
	if err != nil {
		return nil, fmt.Errorf("%s %d has invalid variables", typ, id)
	}
	return v, nil
}
