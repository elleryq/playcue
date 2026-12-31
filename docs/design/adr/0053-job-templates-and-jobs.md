# 0053. job template：啟動時固定執行的內容，另外記下使用者提供的值，會改變執行內容的修改需要 credential 的使用權限

- 狀態：已採用
- 日期：2026-12-31

## 脈絡

執行 job 需要的資源都已完成：inventory（ADR 0045）、credential（ADR 0044）、execution environment（ADR 0050）、project（ADR 0052），以及排程、執行與事件（ADR 0047、0049）。這裡決定 job template 與 job 如何使用它們（#62），目標是 `awx.awx` 的 `job_template`、`job_launch`、`job_wait`、`job_cancel` 可以直接使用。

AWX 的做法：

- job template 與 job 有相同的執行欄位，啟動時複製。`ask_*_on_launch` 決定啟動時可以提供哪些欄位；沒有開放的欄位不會讓啟動失敗，而是列在回應的 `ignored_fields`。
- 啟動時提供的值另外存成 launch config。relaunch 以目前的 job template 加上這些值建立新的 job。
- 啟動時才輸入的密碼加密後存在 job 中。
- extra vars 的字串預設標為 `!unsafe`，ansible 不會當作 Jinja2 範本；只有 job template 中定義的例外（`ALLOW_JINJA_IN_EXTRA_VARS`）。
- 有 job template 管理權限的人，沒有 inventory、project 的使用權限時只能修改部分欄位，包含 `extra_vars`。不檢查 job template 已有的 credential。
- project 設定 `allow_override` 時，job template 或啟動時可以指定其他 branch，由執行 job 的節點在 job 中另外同步一次 project。
- project 最近一次的 update 失敗，而且沒有設定 `scm_update_on_launch` 時，不能啟動 job。
- job template 沒有自己的組織欄位，組織就是 project 的組織。
- project 與 job template 共用一組 id（`unified_job_templates`），workflow 與 schedule 以這個 id 指向它們。

限制：

- 啟動 job 的是 `api` 副本，執行的是 `worker`，兩者只能透過資料庫交換內容。
- job 可能等待很久才執行，這段期間 job template、credential 等都可能被修改或刪除。
- 能決定 playbook、EE 或範本內容的人，就能取得注入的 credential。

## 考慮過的選項

記錄啟動時提供的值：

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A1 | 另外的 launch config 資料表（AWX） | schedule 與 workflow 之後可以共用 | 與 job 的欄位重複，關聯也要重複一份 |
| A2 | job 存放最後的值，另外記下哪些欄位是啟動時提供的 | 沒有重複的內容 | schedule 要另外存放它的值 |

使用 project 以外的 branch（job template 的 `scm_branch`，或啟動時指定）：

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| B1 | 不支援 | 簡單 | `allow_override` 沒有作用；`job_launch` 的 `scm_branch` 不能使用 |
| B2 | 啟動 job 時建立使用該 branch 的 update，job 等它完成並使用它的快照 | 沿用 ADR 0052 的相依關係與快照；失敗原因在 update 中看得到 | 每次啟動都多一個 update |

修改有 credential 的 job template：

| 選項 | 優點 | 缺點 |
| --- | --- | --- |
| C1 同 AWX | 相容 | 沒有 `use_credential` 的管理者，可以換成自己的 project 取得 credential |
| C2 會改變執行內容的修改，需要每個 credential 的 `use_credential` | 與 project（ADR 0052）的規則一致 | 沒有使用權限的管理者能修改的欄位比 AWX 少 |

## 決策

採用 A2、B2 與 C2。

### job template

- 組織是 project 的組織，唯讀；請求中的 `organization` 忽略（同 AWX，`awx.awx.job_template` 會送出它）。project 移到其他組織時，在同一個交易中一起移動。project 刪除後保留原本的組織。
- 名稱在同一個組織中不可重複。移動 project 會造成重複時回 400。
- `project` 與 `playbook` 必填。`inventory` 可以是 null，但這時 `ask_inventory_on_launch` 必須是 true。playbook 必須在 project 的 `playbooks/` 中，project 設定 `allow_override` 時不檢查，因為其他 branch 的 playbook 可能不同。訊息同 AWX。
- 刪除 inventory、project、EE 時，job template 保留並清除該欄位；刪除 credential 時移除關聯。同 AWX。
- `credentials` 以 `job_templates/<id>/credentials/` 設定，只接受 Machine 與 Vault。每種類型一個，Vault 則是每個 `vault_id` 一個。
- PUT 沒有送出 `inventory`、`project`、`execution_environment` 時保留原本的值，理由同 ADR 0044。
- id 與 project 使用同一個 sequence，兩者不會重複，`unified_job_template` 才能唯一指向一個物件。在有 schedule 與 workflow 之前處理，之後不必更換 id。

還沒有支援的功能，欄位輸出預設值；設定其他值時回 400，避免以為有生效：

| 功能 | 欄位 |
| --- | --- |
| survey | `survey_enabled` |
| fact cache | `use_fact_cache` |
| 分割 job | `job_slice_count`、`ask_job_slice_count_on_launch` |
| instance group | `prevent_instance_group_fallback`、`ask_instance_groups_on_launch` |
| label | `ask_labels_on_launch` |
| webhook、callback | `webhook_service`、`webhook_credential`、`host_config_key` |
| virtualenv | `custom_virtualenv` |

### 啟動

- 可以提供的欄位：`extra_vars`、`inventory`、`credentials`、`execution_environment`、`scm_branch`、`limit`、`job_tags`、`skip_tags`、`job_type`、`verbosity`、`diff_mode`、`forks`、`timeout`，以及 `credential_passwords`。
- 沒有開放的欄位，以及還沒有支援的欄位（例如 `labels`），列在 `ignored_fields`，不影響啟動。與 job template 相同的值視為沒有提供。
- `credentials` 是完整的清單：可以加入，或以相同類型的取代，不能只移除。
- 在一個交易中建立 job：鎖住使用的物件、重新檢查權限、複製欄位、建立相依關係。之後修改 job template 不影響已經啟動的 job。鎖的順序是組織 → credential → execution environment → project → inventory → job template → 工作。inventory 的內容、credential 的值與 project 目前的快照在開始執行時才讀取。
- project 的內容：

  | 情況 | 處理方式 |
  | --- | --- |
  | 設定 `scm_update_on_launch` | 依 ADR 0052 等待或建立 update |
  | 從來沒有成功同步過，有還沒結束的 update | 等待它 |
  | 從來沒有成功同步過，也沒有進行中的 update | 400，訊息同 AWX |
  | 有內容，但 project 的 `status` 是 `failed` 或 `error` | 400，同 AWX |
  | 其他 | 使用目前的內容，`scm_revision` 記下實際使用的 commit |

- 開始執行時再檢查一次 project 的 `status`，等待期間同步失敗時 job 也失敗，同 AWX。避免在不知情時以舊的內容執行。有 `scm_update_on_launch` 時由相依的 update 決定，不看之前的失敗。
- 組織的 host 數超過 `max_hosts` 時回 403。

### 使用其他 branch

行為同 AWX：

- 設定 job template 的 `scm_branch` 或 `ask_scm_branch_on_launch` 時，project 要有 `allow_override`，否則回 400。啟動時提供的 `scm_branch` 也一樣。
- 有 job template 使用這兩個欄位時，不能關閉 project 的 `allow_override`，回 400 並列出它們的 id。
- 空字串，或與 project 的 `scm_branch` 相同時，使用 project 目前的內容。
- project 的 `status` 是 `failed` 或 `error` 時，指定其他 branch 也不能啟動，規則同上表。

做法與 AWX 不同，但結果相同：

- 啟動 job 時，在同一個交易中建立使用該 branch 的 update（`launch_type` 是 `sync`），記在 job 的 `project_update`。job 等它完成，並使用它的快照；失敗時 job 也失敗。
- 這種 update 不修改 project 的 `scm_revision`、`playbooks/` 與 `status`，也不當作 project 最近一次的 update。已經有相同的快照時不必下載。
- 找不到 playbook 時，在執行時由 ansible 回報。
- 還沒結束的 job 需要的快照不會被清除。

### 啟動時輸入的密碼

- credential 的欄位是 `ASK` 時，啟動時要在 `credential_passwords` 提供，名稱同 AWX（`ssh_password`、`become_password`、`ssh_key_unlock`、`vault_password`、`vault_password.<vault_id>`）；缺少時回 400 並列在 `passwords_needed_to_start`。
- 以 ADR 0043 的金鑰加密，綁定 job 的 id，存在另外的資料表。job 結束時（包含還沒執行就取消）在同一個交易中刪除。更換金鑰時一併重新加密。
- 不輸出，也不保存給 relaunch 使用。

### 執行

private data dir 與參數對照 AWX 的 `RunJob`：

| 內容 | 來源 |
| --- | --- |
| `project/`、`requirements_collections/`、`requirements_roles/` | 快照 |
| `inventory/hosts` | 可執行的 script，輸出 `inventory.Service.Data` 的內容，不含停用的 host |
| `env/extravars` | extra vars 加上 `awx_*`、`tower_*` 變數（同 AWX） |
| `env/cmdline` | job 的欄位與 credential 的參數；使用者提供的值以 `--name=value` 傳遞，不會被當作其他參數 |
| 環境變數 | `JOB_ID`、`INVENTORY_ID`、`PROJECT_REVISION`、`ANSIBLE_*` 的預設值（同 AWX）、設定 `AWX_TASK_ENV` |

- 沒有 Machine credential 時以 root 連線，同 AWX。
- `ANSIBLE_ROLES_PATH` 與 `ANSIBLE_COLLECTIONS_PATH` 依序是安裝的 requirements、project 的 `ansible.cfg` 指定的、ansible 的預設。`ansible.cfg` 經由 `Dir.FS()` 讀取。
- extra vars 中，啟動時提供的字串一律標為 `!unsafe`，job template 定義的不標。設定 `ALLOW_JINJA_IN_EXTRA_VARS`（`template`、`never`、`always`）的名稱、值與預設值（`template`）同 AWX。
- Machine credential 的 `username`、`become_method`、`become_username` 含有 Jinja2 語法時 job 失敗，同 AWX。
- 使用的 inventory、project 或 credential 在執行前被刪除時，job 失敗並說明原因，不會少了 credential 仍然執行。
- `timeout` 是秒數；0 使用設定 `DEFAULT_JOB_TIMEOUT`（預設 0，沒有限制），負數沒有限制。
- `forks` 不能超過設定 `MAX_FORKS`（預設 200）。設定調低之後，既有的 job template 以上限執行。
- `set_stats` 的內容存成 `artifacts`，寫入之前遮蔽機密；含有 `no_log` 時不輸出內容。

以上沒有列出的設定（`AWX_ANSIBLE_CALLBACK_PLUGINS`、`TOWER_URL_BASE` 等）不提供。

### 排程

- `allow_simultaneous` 是 false（預設）時，同一個 job template 的 job 依建立的順序執行，等待的原因寫在 `job_explanation`。job template 已經刪除時不限制。
- project update 進行中時仍可以執行 job（ADR 0052）。

### relaunch

- job template 還在時，以它目前的內容加上原本提供的值建立新的 job，同 AWX；所以會使用修改之後的 job template。已經刪除時複製原本的 job。
- `hosts` 是 `failed` 時，`limit` 改為上一次失敗與連不到的 host。job 還沒結束，或沒有 host 的結果時回 400。
- 需要的密碼要重新輸入。
- 原本提供的欄位現在已經不開放時，需要 `change_job_template`。

### 權限

新增 `view_`、`change_`、`delete_`、`execute_job_template`，沒有 `add_`（同 AWX）。API 上的名稱同 AWX（`awx.execute_jobtemplate`）。內建角色是 JobTemplate Admin、JobTemplate Execute、Organization JobTemplate Admin；Organization Admin 包含全部，Platform Auditor 可以檢視。

| 操作 | 需要的 permission |
| --- | --- |
| 建立 | `use_project`；指定 inventory 時加上 `use_inventory`，EE 要看得到 |
| 修改不影響執行內容的欄位 | `change_job_template` |
| 修改其他欄位 | 另外需要修改前後的 `use_project`、`use_inventory`，以及每個 credential 的 `use_credential` |
| 加入 credential | `change_job_template` 與它的 `use_credential` |
| 移除 credential | `change_job_template` |
| 啟動 | `execute_job_template` |
| 啟動時提供不在 job template 中的 inventory、credential、EE | 另外需要 `use_inventory`、`use_credential`、看得到 EE |
| relaunch | 同啟動，原本提供的 inventory 與 credential 也要有使用權限 |
| 取消 job | 啟動它的人，或有 `change_job_template` |
| 刪除 job 的紀錄 | `delete_job_template`，還沒結束時回 409 |

- 不影響執行內容的欄位：`name`、`description`、`forks`、`limit`、`verbosity`、`job_tags`、`skip_tags`、`force_handlers`、`diff_mode`、`timeout`，以及對應的 `ask_*_on_launch`。
- AWX 的清單另外包含 `extra_vars` 與 `ask_variables_`、`ask_inventory_`、`ask_credential_on_launch`，這裡不包含。job template 的 `extra_vars` 可以使用 Jinja2，能執行任意指令；開放 `ask_inventory_on_launch` 則讓執行者以自己的 inventory 變數做到相同的事。
- 建立者如果不能管理建立的 job template（例如只有 `use_project`），得到 JobTemplate Admin。
- 看得到 job template 就看得到它的 job、事件與輸出。job template 刪除之後，由組織層級的同一個 permission 決定。
- 有還沒結束的 job 時，刪除 job template、project、inventory、credential 或組織回 409。AWX 刪除 credential 時不檢查，等待中的 job 會少了 credential。

### 稽核

- job template 的建立、修改、刪除，以及加入與移除 credential，依 ADR 0033 記錄。`extra_vars` 不是機密，會出現在紀錄中，同 inventory 的變數。
- 使用者啟動、relaunch、取消與刪除 job 各記一筆，附上 job template（ADR 0052 的通則）。啟動的紀錄列出提供的欄位，其中 `extra_vars` 只記錄有提供，因為常被用來傳遞密碼。

### API

- `job_templates/`、`job_templates/<id>/`，以及 `launch/`、`credentials/`、`jobs/`、`activity_stream/`；`organizations/<id>/job_templates/`、`inventories/<id>/job_templates/`。
- `jobs/`、`jobs/<id>/`，以及 `cancel/`、`relaunch/`、`credentials/`、`job_events/`、`job_host_summaries/`、`stdout/`、`activity_stream/`。
- 啟動與 relaunch 成功時回 201，內容以 `job` 開頭，後面是 job 的欄位；啟動另外有 `ignored_fields`。
- job template 的 `status`、`last_job_run`、`summary_fields.recent_jobs` 等由 job 計算，不另外存放。
- 補上 ADR 0049 留下的部分：host 的 `last_job`、`last_job_host_summary`、`has_active_failures`，`hosts/<id>/` 與 `groups/<id>/` 的 `job_events/`、`job_host_summaries/`，job 的 `playbook_counts`，以及摘要中的 `job_template_id`、`job_template_name`。
- 事件依日期分割，host 與 group 的 `job_events/` 沒有指定 job 時要讀取多個分割，只查詢那些 host 有結果的 job。

不提供：`copy/`、`survey_spec/`、`schedules/`、`labels/`、`instance_groups/`、`callback/`、`access_list/`、`object_roles/`、`slice_workflow_jobs/`、`create_schedule/`、`bulk/job_launch/`、通知與 webhook。

## 後果

- 能修改 project、它的 repo、使用的 EE 或 inventory 變數的人，可以取得執行時注入的 credential。把 credential 加入 job template 的人要信任他們；這裡的檢查只避免 job template 本身被改用在其他地方。
- 沒有 credential 使用權限的 JobTemplate Admin 不能修改 `extra_vars` 等欄位，從 AWX 移過來的權限設定可能要另外給予 Credential Use。
- job 的 `extra_vars`（job template 的加上啟動時提供的）看得到 job 的人都看得到，沒有 survey 的密碼欄位。機密要放在 credential。job 的紀錄刪除之後（`JOB_RETENTION_DAYS`，預設 120 天）就查不到內容，稽核紀錄只留下有提供。
- git 伺服器暫時無法使用而讓 project 同步失敗時，使用它的 job 都不能啟動，要等同步成功。只有啟動 job 不會觸發同步，除非設定 `scm_update_on_launch`。
- 使用其他 branch 的 job，每次啟動都要連到 git 伺服器，並與同一個 project 的其他 update 依序執行。
- 開放 `ask_scm_branch_on_launch` 時，能啟動 job 又能推送到 repo 任何一個 branch 的人，可以執行自己的 playbook 並取得注入的 credential。project 的 `scm_refspec` 包含 pull request 時，能建立 pull request 的人也一樣。
- 使用 fact cache 的 job template 不能直接移過來，要關閉 `use_fact_cache`。
- `AWX_TASK_ENV` 沒有加密，不可放入機密。
- 內建角色使用了三個新的名稱；已有同名的自訂角色時 `migrate` 會失敗並列出它們。
- 依 ADR 0027，要修改使用者必須涵蓋他在 job template 上的權限。

## 參考資料

- [AWX 的 job template 與 job](https://github.com/ansible/awx/blob/24.6.1/awx/main/models/jobs.py)
- [AWX 的 RunJob](https://github.com/ansible/awx/blob/24.6.1/awx/main/tasks/jobs.py)
- [AWX 的權限檢查](https://github.com/ansible/awx/blob/24.6.1/awx/main/access.py)
- [AWX 的啟動檢查（JobLaunchSerializer）](https://github.com/ansible/awx/blob/24.6.1/awx/api/serializers.py)
- [AWX 的 extra vars 處理](https://github.com/ansible/awx/blob/24.6.1/awx/main/utils/safe_yaml.py)
- [awx.awx.job_launch 模組](https://github.com/ansible/awx/blob/24.6.1/awx_collection/plugins/modules/job_launch.py)
