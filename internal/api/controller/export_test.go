package controller

import (
	"context"
	"net/http"

	"github.com/elleryq/playcue/internal/api/resource"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/core/rbac"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/store"
)

// RegisterTestJobs 掛上三種工作的事件與輸出端點，父資源是只有 id 的假資源，看得到組織就看得到工作。
// 各類型實際的資源在 #61、#62、#63 加入。
func (s *Server) RegisterTestJobs(mux *http.ServeMux, prefix string) {
	for typ, names := range map[job.Type][2]string{
		job.TypeJob: {"jobs", "Job"}, job.TypeProjectUpdate: {"project_updates", "Project Update"}, job.TypeAdHocCommand: {"ad_hoc_commands", "Ad Hoc Command"},
	} {
		schema := &query.Schema{
			Model: names[1], Type: string(typ), Table: "unified_jobs {t}",
			Fields: []query.Field{{Name: "id", Column: "{t}.id", Type: query.Int}, {Name: "type", Column: "{t}.type", Type: query.String}},
		}
		parent := &resource.Resource[job.Job]{
			Path: names[0], Schema: schema,
			Visible: func(ctx context.Context) (query.Cond, error) {
				c, err := s.RBAC.VisibleThrough(ctx, currentUser(ctx), rbac.ViewOrganization, "organization_id")
				if c == nil || err != nil {
					return schema.Eq("type", string(typ)), err
				}
				return query.And(c, schema.Eq("type", string(typ))), nil
			},
			List: func(ctx context.Context, q *query.Query, limit, offset int) ([]job.Job, error) {
				rows, err := store.List[struct{ ID int64 }](ctx, s.DB, q, "{t}.id", limit, offset)
				if err != nil || len(rows) == 0 {
					return nil, err
				}
				j, err := job.Get(ctx, s.DB, rows[0].ID)
				return []job.Job{j}, err
			},
		}
		registerJobOutput(s, mux, prefix, jobOutput[job.Job]{Type: typ, Name: names[1], Parent: parent, Job: func(j job.Job) job.Job { return j }})
	}
}
