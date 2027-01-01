package jobrun

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/elleryq/playcue/internal/core/adhoc"
	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/executionenv"
	"github.com/elleryq/playcue/internal/core/inventory"
	"github.com/elleryq/playcue/internal/core/job"
	"github.com/elleryq/playcue/internal/jobcontrol"
	"github.com/elleryq/playcue/internal/overlay"
	"github.com/elleryq/playcue/internal/runner"
)

// AdHoc 執行 ad hoc command（ADR 0055），Handler 是共用的部分，不使用其中的 Projects 與 Cache。
type AdHoc struct {
	Handler  *Handler
	Commands *adhoc.Service
}

var _ jobcontrol.Handler = (*AdHoc)(nil)

// Prepare 實作 jobcontrol.Handler。
func (h *AdHoc) Prepare(ctx context.Context, uj job.Job, _ func(string)) (*jobcontrol.Prepared, error) {
	c, err := h.Commands.Get(ctx, uj.ID)
	if err != nil {
		return nil, fmt.Errorf("read ad hoc command: %w", err)
	}
	if err := h.Commands.CheckModule(ctx, c.Options); err != nil {
		if e, ok := errors.AsType[*adhoc.ModuleError](err); ok {
			return nil, failed(e.Message)
		}
		return nil, err
	}
	inv, err := h.Handler.inventory(ctx, c.InventoryID)
	if err != nil {
		return nil, err
	}
	creds, err := h.credentials(ctx, c)
	if err != nil {
		return nil, err
	}
	env, err := h.Handler.Environments.Resolve(ctx, executionenv.Sources{
		Environments: []*int64{c.EnvironmentID}, Organizations: []*int64{c.OrganizationID},
	})
	if err != nil {
		return nil, unavailable(err)
	}
	params, err := h.Handler.Environments.Params(ctx, env)
	if err != nil {
		return nil, unavailable(err)
	}
	injected, err := credential.Inject(creds...)
	if err != nil {
		return nil, err
	}
	vars, err := h.extraVars(ctx, c, inv.name, injected)
	if err != nil {
		return nil, err
	}
	args, err := h.args(ctx, c, creds, injected)
	if err != nil {
		return nil, err
	}
	pdd, err := privateData(c.ID, inv, vars, args, injected)
	if err != nil {
		return nil, err
	}
	pdd["project"] = overlay.Files{} // 執行的目錄
	environment, err := h.Handler.baseEnvironment(ctx, c.ID, *c.InventoryID, injected)
	if err != nil {
		return nil, err
	}
	environment["AD_HOC_COMMAND_ID"] = strconv.FormatInt(c.ID, 10)
	environment["ANSIBLE_LOAD_CALLBACK_PLUGINS"] = "1" // ansible 指令預設不載入，沒有時收不到事件
	environment["ANSIBLE_SFTP_BATCH_MODE"] = "False"
	kwargs, err := h.Handler.kwargs(ctx, c.ID, params, 0, environment, injected)
	if err != nil {
		return nil, err
	}
	kwargs["module"] = c.ModuleName
	// 對象固定是 all，以 --limit 選擇：直接以 limit 當作對象時，localhost 會在 execution environment 中執行。
	kwargs["host_pattern"] = "all"
	return &jobcontrol.Prepared{
		Job: runner.Job{Kwargs: kwargs, PrivateDataDir: pdd}, Secrets: withSecrets(params.Secrets, creds), Hosts: inv.hosts,
		ExecutionEnvironmentID: &env.ID,
	}, nil
}

func (h *AdHoc) credentials(ctx context.Context, c adhoc.Command) ([]*credential.Values, error) {
	if !c.HasCredential {
		return nil, nil
	}
	if c.CredentialID == nil {
		return nil, failed(explainCredential)
	}
	prompts, err := h.Commands.CredentialPrompts(ctx, c)
	if err != nil {
		return nil, err
	}
	v, err := h.Handler.credential(ctx, *c.CredentialID, prompts)
	if err != nil {
		return nil, err
	}
	return []*credential.Values{v}, nil
}

// extraVars 產生 env/extravars，都不當作 Jinja2 範本。
func (h *AdHoc) extraVars(ctx context.Context, c adhoc.Command, inventoryName string, injected *credential.Injection) ([]byte, error) {
	vars, err := inventory.ParseVariables(c.ExtraVars)
	if err != nil {
		return nil, fmt.Errorf("ad hoc command %d has invalid extra_vars", c.ID)
	}
	return h.Handler.finishVars(ctx, c.Job, vars, map[string]bool{}, map[string]any{
		"job_id": c.ID, "job_launch_type": c.LaunchType, "inventory_id": *c.InventoryID, "inventory_name": inventoryName,
		"execution_node": c.ExecutionNode,
	}, injected)
}

// args 是 ansible 的參數。
func (h *AdHoc) args(ctx context.Context, c adhoc.Command, creds []*credential.Values, injected *credential.Injection) ([]string, error) {
	var a arguments
	a.flag("--check", c.JobType == adhoc.TypeCheck)
	if err := a.credentials(creds, injected); err != nil {
		return nil, err
	}
	a.flag("--become", c.BecomeEnabled)
	a.flag("--diff", c.DiffMode)
	if err := h.Handler.forks(ctx, &a, c.Forks); err != nil {
		return nil, err
	}
	a.value("--limit", c.Limit)
	a.verbosity(c.Verbosity)
	a.value("--args", c.ModuleArgs) // 不使用 ansible-runner 的 module_args：- 開頭的值會被當作其他參數
	return a, nil
}
