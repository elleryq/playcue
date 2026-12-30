# 0052. project update：worker 取得原始碼，EE 只安裝 requirements，與結果在同一個交易中更新 project

- 狀態：提議中
- 日期：2026-12-30

## 脈絡

ADR 0007 決定由 Go 執行 git checkout，並在執行節點的 EE 中安裝 `requirements.yml` 的內容，兩者合成一個不可變的快照。取得原始碼與快照（ADR 0046）、排程與執行（ADR 0047）、事件（ADR 0049）與 execution environment（ADR 0050）都已完成，這裡決定如何組成 project 與 project update（#61），以及 job 如何等待它。

AWX 的做法：

- 建立 project，或修改 `scm_type`、`scm_url`、`scm_branch`、`scm_refspec` 時，自動啟動 project update。
- 每次 update 都執行 `project_update.yml`：更新工作目錄，再以 `ansible-galaxy` 安裝。內容相同也會重新安裝。
- 只有組織設定了 Galaxy credential 時才安裝，伺服器與 token 取自 credential。
- project update 使用控制平面的 EE，不能由 project 指定。
- `scm_update_on_launch` 的 project，在排程時替 job 建立 update，job 等它完成。
- 稽核紀錄包含 job 與 ad hoc command 的啟動，不包含 project update。

限制：

- 執行 job 的 worker 不一定是執行 update 的 worker，兩者只能透過資料庫與快照交換內容。
- ansible-runner 的結果串流會送回整個 artifacts 目錄（`artifacts/<ident>`）。已以 ansible-runner 2.4.3 確認：playbook 可以由環境變數 `AWX_ISOLATED_DATA_DIR` 得知它的位置，安裝在其中的 collection 會完整送回，保留執行權限與 symlink。
- `awx.awx.project` 建立 project 之後，以 `summary_fields.current_update` 判斷是否要等待同步完成。

## 考慮過的選項

沒有 `requirements.yml` 時：

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A1 | 一律送一個 playbook 到 EE | 流程只有一種 | 只有原始碼的 project 也要拉取映像檔、傳送內容 |
| A2 | worker 取得原始碼後直接結束，需要安裝時才送出 | 多數的 update 幾秒內完成 | 要讓 `Handler` 可以不送出 |

已經有相同的快照時：

| 選項 | 優點 | 缺點 |
| --- | --- | --- |
| B1 每次都重新安裝（AWX） | 沒有固定版本的 collection 會更新 | 每次都依賴 Galaxy；相同的 revision 內容會改變 |
| B2 使用既有的快照 | Galaxy 無法使用時，已同步過的 revision 不受影響；符合 ADR 0007 | 要更新沒有固定版本的 collection 時，需要另外的方法 |

job 等待 update 的處理時機：

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| C1 | 由排程建立 update（AWX） | 判斷快取是否過期的時間最接近執行 | 排程的交易要寫入更多資料，也要知道各種工作的規則 |
| C2 | 啟動 job 的交易中建立，記下相依關係 | 排程只看相依的工作是否結束；建立者與原因明確 | 工作等待很久時，使用的內容可能比快取逾時更舊 |

## 決策

採用 A2、B2 與 C2。

### 資源

- `projects` 屬於組織，組織必填，名稱在同一個組織中不可重複。刪除組織時一併刪除並記錄。
- `scm_type` 只接受 `git`。沒有指定或空字串在 AWX 是手動管理的 project，這裡回 400：控制平面沒有共用的 project 目錄。
- `scm_url` 含有密碼時回 400，要改用 credential。這個欄位沒有加密，看得到 project 的人與稽核紀錄都看得到它。
- `credential` 必須是 Source Control 類型，指定時需要 `use_credential`；`default_environment` 要看得到。PUT 沒有送出 `organization`、`credential`、`default_environment` 時保留原本的值，理由同 ADR 0044。
- 同步的選項：

  | 欄位 | 處理方式 |
  | --- | --- |
  | `scm_clean` | 接受但沒有作用，每次都是全新的內容 |
  | `scm_delete_on_update` | 重新安裝 `requirements.yml` 的內容並取代既有的快照 |
  | `scm_track_submodules` | true 時回 400（ADR 0046） |
  | `allow_override` | 保存，在 #62 使用 |
  | `local_path`、`custom_virtualenv`、`signature_validation_credential` | 輸出空字串或 null；設定其他值時回 400，避免以為有生效 |

- `playbooks/` 是最後一次成功的 update 找到的 playbook，判斷規則同 AWX，不跟隨 symlink。

### project update

- `project_updates` 複製啟動當時的 `scm_*`、`credential` 與 `timeout`，id 就是 unified job 的 id。
- 建立 project，或修改上述四個欄位時，在同一個交易中啟動 update。
- 同一個 project 的 update 依序執行，由排程保證，較早啟動的 update 不會蓋過較新的結果。job 使用不可變的快照，不必與 update 互相等待；AWX 必須等待，因為它們共用工作目錄。

執行的步驟：

1. worker 查詢遠端的 commit，再取得原始碼。這個 commit 已經有快照時，從快照讀取原始碼，不必重新下載。
2. 計算 requirements 的雜湊：實際會安裝的檔案的路徑與內容，沒有時是空字串。檔案的位置同 AWX：`roles/requirements.yml`、`collections/requirements.yml` 與根目錄的 `requirements.yml`（`.yaml` 也可以）。
3. 相同的快照已經存在，而且沒有設定 `scm_delete_on_update` 時，直接成功。
4. 沒有 requirements 時，worker 直接儲存快照。
5. 需要安裝時，把原始碼與 Playcue 內建的 playbook 送到 EE，以 `ansible-galaxy` 安裝到 artifacts 目錄。worker 收到之後與原始碼合併，存成快照：`project/`、`requirements_collections/`、`requirements_roles/`，後兩個名稱同 AWX。

其他規則：

- 送回的內容不可信任。只取出上述兩個目錄，以 `os.Root` 限制在目錄之內，大小與檔案數的上限同 ADR 0046（1 GiB、50 萬）。
- 工作的結果、project 的 `scm_revision`、快照的識別與 playbook 清單在同一個交易中寫入。看到 update 成功時，新的內容一定可以使用；失敗時 project 保留上一次的內容。
- 步驟 1～4 的說明（網址、revision、是否使用既有的快照、錯誤）寫成 `verbose` 事件，所以沒有送到 EE 的 update 也有 `stdout/`。EE 的事件接在後面，`counter` 與行號連續。
- `jobcontrol` 的 `Prepared` 因此增加三項：不需要送出、接收 artifacts，以及在寫入結果的交易中執行的函式。
- 排程時還不知道需不需要安裝，所以 update 一律指派執行節點並佔用容量。執行節點全部離線時不能同步，但這時也無法執行 job。

### 安裝 requirements

- EE 依序是 project 的 `default_environment`、組織的預設、全域的預設（`executionenv.Service.Resolve`），與使用這個 project 的 job 大致相同，避免以不同版本的 ansible 安裝。AWX 固定使用控制平面的 EE，這裡沒有這種 EE。
- 新增執行期設定，名稱與預設值同 AWX：`AWX_ROLES_ENABLED`、`AWX_COLLECTIONS_ENABLED`（預設 true）、`GALAXY_IGNORE_CERTS`（預設 false）、`GALAXY_TASK_ENV`（預設是空的，proxy 或其他 Galaxy 伺服器在這裡設定）。
- 沒有設定時使用 EE 的預設伺服器（`galaxy.ansible.com`）。ansible-galaxy 在 project 的目錄中執行，所以 repo 的 `ansible.cfg` 也有作用。
- 還沒有 Galaxy credential，需要 token 的伺服器（例如私有的 automation hub）暫時不能使用，另外開 issue 處理。`GALAXY_TASK_ENV` 沒有加密，不可放入 token。
- `requirements.yml` 可能指向私有的 git repo，所以 project 的 SSH 私鑰會送到 EE，同 AWX。HTTPS 的帳號密碼不送。私鑰列入 `Prepared.Secrets`。

### 時間與資源

- `timeout` 是整個 update 的秒數，包含取得原始碼、安裝與儲存；0 使用設定 `DEFAULT_PROJECT_UPDATE_TIMEOUT`。它的預設是 3600，範圍是 1～86400；AWX 預設 0，表示沒有限制。遠端可以一直不回應，不限制的話會一直佔用容量（ADR 0046）。
- 每個 worker 同時最多執行 2 個 git 子行程（啟動設定 `--max-git-operations`），其他的等待。每個的記憶體上限是 1 GiB，部署時要預留。
- 新增執行期設定 `PROJECT_SSH_KNOWN_HOSTS`（known_hosts 的格式），取得原始碼與安裝時都使用。空字串時接受任何主機金鑰，同 AWX。

### job 的相依關係

- 新增 `unified_job_dependencies`（工作, 等待的工作）。排程不指派還有相依工作沒有結束的工作，並在 `job_explanation` 說明；相依的工作失敗、錯誤或取消時，把它標為 `failed`，說明的格式同 AWX（`Previous Task Failed: ...`）。
- `scm_update_on_launch` 的 project，在啟動 job 的交易中先鎖住 project，再看最近一次的 update：

  | 最近一次的 update | 處理方式 |
  | --- | --- |
  | 還沒結束 | 等待它 |
  | 成功，結束後還沒超過 `scm_update_cache_timeout` 秒 | 不需要 update |
  | 其他，包含沒有 update | 建立新的 update（`launch_type` 是 `dependency`）並等待它 |

- 這裡提供函式與排程的處理，#62 在啟動 job 時呼叫。job 開始執行時才讀取 project 目前的快照。

### 權限

- 新增 `view_`、`change_`、`delete_`、`use_`、`update_`、`add_project`。內建角色同 AWX：Project Admin、Project Use、Project Update、Organization Project Admin。Organization Admin 包含全部，Platform Auditor 可以檢視。
- 移到其他組織需要新組織的 `add_project`。
- 看得到 project 就看得到它的 update、事件與輸出。

| 操作 | 需要的 permission |
| --- | --- |
| 啟動 update | `update_project` |
| 取消 update | 啟動它的人，或有 `change_project` |
| 刪除 update 的紀錄 | `delete_project`，還沒結束時回 409 |
| 刪除 project | `delete_project`，有還沒結束的 update 時回 409 |

- 有還沒結束的 update 時，刪除組織也回 409（同 AWX）。
- 這裡是工作的權限的通則：檢視沿用來源的物件，啟動使用來源物件的執行類 permission，取消允許啟動的人與能修改來源物件的人。#62、#63 沿用。

### 稽核

- project 的建立、修改與刪除依 ADR 0033 記錄。
- 使用者啟動、取消與刪除工作各記一筆，附上所屬的 project；系統自動建立的（建立或修改 project、`dependency`）不記錄，原因已經在其他紀錄中。執行的結果不是使用者的操作，也不記錄。#62、#63 沿用這個規則。
- AWX 不記錄 project update。工作本身預設只保留 120 天，稽核紀錄保留 365 天，只靠工作的資料會查不到較早的操作。

### 保留

- 清除舊的工作時，保留每個 project 最近一次的 update（同 AWX），否則很久沒有同步的 project 會變成 `never updated`。
- 清除快照時，保留每個 project 目前使用的快照，不受 `PROJECT_SNAPSHOT_RETENTION` 限制。
- 刪除 project 時一併刪除它的 update 與快照。

### API

- `projects/`、`projects/<id>/`，以及 `update/`、`playbooks/`、`project_updates/`、`activity_stream/`；`organizations/<id>/projects/`。
- `project_updates/`、`project_updates/<id>/`，以及 `cancel/`、`events/`、`stdout/`。
- 欄位、狀態碼與 `related`、`summary_fields`（`current_update`、`last_update` 等）同 AWX，沒有提供的端點不列出。project 的 `status` 由 update 計算：進行中的優先，其次是最近結束的，都沒有時是 `never updated`。

不提供：`copy/`、`schedules/`、`teams/`、`access_list/`、`object_roles/`、`inventories/`、`scm_inventory_sources/`、通知與 websocket。

## 後果

- Galaxy 無法使用時，新的 revision 如果有 `requirements.yml` 就不能同步，但已經有快照的 revision 可以繼續使用。
- 沒有固定版本的 collection 不會因為重新 update 而更新，要修改 `requirements.yml`、固定版本，或設定 `scm_delete_on_update`。設定之後每次 update 都會重新安裝，相同 revision 的內容可能因此改變。
- 沒有組織的 Galaxy credential 也會安裝 `requirements.yml`，與 AWX 不同。不允許連到 Galaxy 的環境要關閉上述設定，或改用內部的伺服器。
- 能修改 repo 或 EE 的人，可以在安裝時取得 project 的 SSH 私鑰，所以要使用只能讀取的 deploy key。
- 停止 worker 時，進行中的 update 會失敗，要重新啟動（ADR 0047）。
- worker 的暫存目錄要能同時放下原始碼、送回的封存檔與合併後的內容。
- 內建角色使用了四個新的名稱；已有同名的自訂角色時 `migrate` 會失敗並列出它們。
- 依 ADR 0027，要修改使用者必須涵蓋他在 project 上的權限。

## 參考資料

- [AWX 的 project 與 project update](https://github.com/ansible/awx/blob/24.6.1/awx/main/models/projects.py)
- [AWX 的 project_update.yml](https://github.com/ansible/awx/blob/24.6.1/awx/playbooks/project_update.yml)
- [AWX 的相依工作](https://github.com/ansible/awx/blob/24.6.1/awx/main/scheduler/task_manager.py)
- [awx.awx.project 模組](https://github.com/ansible/awx/blob/24.6.1/awx_collection/plugins/modules/project.py)
- [ansible-runner 的串流](https://github.com/ansible/ansible-runner/blob/2.4.3/src/ansible_runner/utils/streaming.py)
