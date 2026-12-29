package executionenv

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/settings"
)

// UnavailableError 表示沒有可以使用的 execution environment，或它的設定不完整。訊息可以顯示給使用者。
type UnavailableError struct{ Message string }

func (e *UnavailableError) Error() string { return e.Message }

// Sources 是決定工作使用哪個 execution environment 的來源，nil 表示沒有設定。
type Sources struct {
	// Environments 依優先順序是工作本身、job template、project 指定的 execution environment。
	Environments []*int64
	// Organizations 依優先順序是工作與 inventory 的組織，使用組織的預設。
	Organizations []*int64
}

// Resolve 依 AWX 的順序決定工作使用的 execution environment：src 中指定的、組織的預設、設定
// DEFAULT_EXECUTION_ENVIRONMENT，最後是最早建立的全域 execution environment（migration 建立的，除非已經刪除）。
// 沒有可以使用的時回傳 *UnavailableError。不檢查權限，由設定這些欄位時檢查。
func (s *Service) Resolve(ctx context.Context, src Sources) (ExecutionEnvironment, error) {
	for _, id := range src.Environments {
		if id != nil {
			return s.get(ctx, *id, "The execution environment of this job no longer exists.")
		}
	}
	for _, org := range src.Organizations {
		if org == nil {
			continue
		}
		q := query.New(Schema)
		q.And(query.SQL(func(arg func(any) string, t string) string {
			return t + ".id = (SELECT o.default_environment_id FROM organizations o WHERE o.id = " + arg(*org) + ")"
		}))
		items, err := s.List(ctx, q, 1, 0)
		if err != nil {
			return ExecutionEnvironment{}, err
		}
		if len(items) > 0 {
			return items[0], nil
		}
	}
	v, err := s.settings.Get(ctx, settings.DefaultExecutionEnvironment)
	if err != nil {
		return ExecutionEnvironment{}, err
	}
	if id, ok := v.Value.(int64); ok {
		return s.get(ctx, id, "The execution environment in the setting "+settings.DefaultExecutionEnvironment+" does not exist.")
	}
	q := query.New(Schema)
	q.And(query.SQL(func(arg func(any) string, t string) string {
		return t + ".id = (SELECT min(e.id) FROM execution_environments e WHERE e.organization_id IS NULL)"
	}))
	items, err := s.List(ctx, q, 1, 0)
	if err != nil {
		return ExecutionEnvironment{}, err
	}
	if len(items) == 0 {
		return ExecutionEnvironment{}, &UnavailableError{"No execution environment is configured. Create a global execution environment or set " +
			settings.DefaultExecutionEnvironment + "."}
	}
	return items[0], nil
}

func (s *Service) get(ctx context.Context, id int64, missing string) (ExecutionEnvironment, error) {
	found, err := s.ByID(ctx, []int64{id})
	if err != nil {
		return ExecutionEnvironment{}, err
	}
	e, ok := found[id]
	if !ok {
		return e, &UnavailableError{missing}
	}
	return e, nil
}

// Params 是在 execution environment 中執行的 ansible-runner 參數。含有 registry 的密碼，不可記錄。
type Params struct {
	// Kwargs 要加進 runner.Job.Kwargs。
	Kwargs map[string]any
	// Secrets 要加進 jobcontrol.Prepared.Secrets。
	Secrets []string
}

// String 不輸出內容。
func (*Params) String() string { return "executionenv.Params" }

// GoString 不輸出內容。
func (p *Params) GoString() string { return p.String() }

// LogValue 不輸出內容。
func (p *Params) LogValue() slog.Value { return slog.StringValue(p.String()) }

// Params 組成在 e 中執行的參數，同 AWX 的 build_execution_environment_params。credential 不能使用時回傳
// *UnavailableError。
func (s *Service) Params(ctx context.Context, e ExecutionEnvironment) (*Params, error) {
	extra, err := s.settings.StringList(ctx, settings.DefaultContainerRunOptions)
	if err != nil {
		return nil, err
	}
	// 執行節點以 rootless podman 執行，EE 中的 root 對應到執行節點的服務使用者，才能寫入掛載的目錄。
	options := append([]string{"--user=root"}, extra...)
	if e.Pull != "" {
		options = append(options, "--pull="+e.Pull)
	}
	p := &Params{Kwargs: map[string]any{
		"process_isolation":            true,
		"process_isolation_executable": "podman",
		"container_image":              e.Image,
		"container_options":            options,
	}}
	if e.CredentialID == nil {
		return p, nil
	}
	v, err := s.creds.Resolve(ctx, *e.CredentialID, nil)
	if _, ok := errors.AsType[*credential.MissingInputsError](err); ok || errors.Is(err, core.ErrNotFound) {
		return nil, &UnavailableError{fmt.Sprintf("The credential of the execution environment %q is incomplete.", e.Name)}
	}
	if err != nil {
		return nil, err
	}
	host, username, password := v.Get("host"), v.Get("username"), v.Get("password")
	// credential 的類型可能在設定之後改變。
	if v.Namespace != credential.NamespaceRegistry || host == "" || username == "" || password == "" {
		return nil, &UnavailableError{fmt.Sprintf("The credential of the execution environment %q must be a Container Registry credential "+
			"with the host, username and password fields filled in.", e.Name)}
	}
	p.Kwargs["container_auth_data"] = map[string]any{
		"host": host, "username": username, "password": password, "verify_ssl": v.Bool("verify_ssl"),
	}
	p.Secrets = []string{password}
	return p, nil
}
