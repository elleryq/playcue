package controller

import (
	"net/http"
	"time"

	"github.com/elleryq/playcue/internal/api/render"
)

// pingResponse 是 /api/v2/ping/ 的回應，欄位與順序與 AWX 相同。
type pingResponse struct {
	HA             bool                `json:"ha"`
	Version        string              `json:"version"`
	ActiveNode     string              `json:"active_node"`
	InstallUUID    *string             `json:"install_uuid"`
	Instances      []pingInstance      `json:"instances"`
	InstanceGroups []pingInstanceGroup `json:"instance_groups"`
}

type pingInstance struct {
	Node      string     `json:"node"`
	NodeType  string     `json:"node_type"`
	UUID      string     `json:"uuid"`
	Heartbeat *time.Time `json:"heartbeat"`
	Capacity  int        `json:"capacity"`
	Version   string     `json:"version"`
}

type pingInstanceGroup struct {
	Name      string   `json:"name"`
	Capacity  int      `json:"capacity"`
	Instances []string `json:"instances"`
}

// ping 回報這個安裝的基本資訊。與 AWX 相同，不需要驗證，內容都視為公開。
//
// instance 與 instance group 的資料模型還沒有實作，目前回傳空清單，
// ha 固定為 false。
func (s *Server) ping(w http.ResponseWriter, r *http.Request) {
	installUUID, err := s.Settings.Get(r.Context(), "INSTALL_UUID")
	if err != nil {
		render.ServerError(w, r, s.Logger, err)
		return
	}
	resp := pingResponse{
		HA:             false,
		Version:        s.Version,
		ActiveNode:     s.Node,
		Instances:      []pingInstance{},
		InstanceGroups: []pingInstanceGroup{},
	}
	if v, ok := installUUID.Value.(string); ok {
		resp.InstallUUID = &v
	}
	render.JSON(w, http.StatusOK, resp)
}
