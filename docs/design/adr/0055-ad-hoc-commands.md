# 0055. ad hoc command：沿用 job 的執行流程，只能在 inventory 的 host 上執行

- 狀態：提議中
- 日期：2027-01-01

## 脈絡

ad hoc command 不需要 project 與 job template，直接在 inventory 的 host 上執行一個 module（#63）。目標是 `awx.awx` 的 `ad_hoc_command`、`ad_hoc_command_wait`、`ad_hoc_command_cancel` 可以直接使用。排程、執行、事件與密碼的處理在 ADR 0047、0049、0053 已經決定，工作的權限與稽核的通則在 ADR 0052，這裡只決定 ad hoc command 特有的部分。

AWX 的做法：

- 建立就是啟動。需要 inventory 的 adhoc 角色與 credential 的使用權限。
- 設定 `AD_HOC_COMMANDS` 是允許使用的 module。
- `limit` 直接當作 `ansible` 指令的 host pattern，沒有指定時是 `all`。
- `extra_vars` 不可以有 `ansible_` 開頭的變數；`module_args` 含有 Jinja2 語法時失敗，除非 `ALLOW_JINJA_IN_EXTRA_VARS` 是 `always`。
- 沒有執行時間的限制。

限制：

- 執行者只能選擇 module、參數與 host，不一定能修改 inventory 或讀取 credential。但是 module 如果在 execution environment 中執行，或參數被當作範本，就能讀取注入的 credential。
- `ansible` 指令的 pattern 是 `localhost` 而 inventory 沒有這個 host 時，會自動加入它，module 就在 execution environment 中執行。以 ansible-core 2.18 實測，pattern 是 `all` 再以 `--limit` 指定 `localhost` 時不會加入，而是回報沒有符合的 host。
- `module_args` 可以是 JSON 或 `key=value`，其中的跳脫字元（例如 `\u007b`）在 ansible 中才解開，之後仍然會當作範本。

## 考慮過的選項

指定 host 的方式：

| 選項 | 優點 | 缺點 |
| --- | --- | --- |
| A1 `limit` 當作 pattern（AWX） | 相容 | 能執行的人可以用 `localhost` 讀取注入的 credential |
| A2 pattern 固定是 `all`，`limit` 以 `--limit=` 傳遞 | 只能在 inventory 的 host 上執行；與 job 的 `limit` 意義相同 | inventory 沒有 `localhost` 時，`limit` 不能使用它 |

稽核紀錄中的 `module_args`：

| 選項 | 優點 | 缺點 |
| --- | --- | --- |
| B1 記錄內容（AWX） | 查得到誰執行了什麼，工作的紀錄刪除之後也是 | 參數中的密碼會留在稽核紀錄 |
| B2 只記錄有提供，同 job 的 `extra_vars` | 不會留下密碼 | 工作刪除之後（預設 120 天），只知道用了哪個 module |

## 決策

採用 A2 與 B1。

### 建立

- 欄位同 AWX：`job_type`（`run`、`check`）、`inventory`（必填）、`credential`（選用，只接受 Machine）、`execution_environment`、`limit`、`module_name`（預設 `command`）、`module_args`、`forks`、`verbosity`、`extra_vars`、`become_enabled`、`diff_mode`。建立後不能修改。
- `module_name` 要在設定 `AD_HOC_COMMANDS` 中，預設值同 AWX。名稱要完全相同，`ansible.builtin.command` 不等於 `command`。
- `command` 與 `shell` 需要 `module_args`。
- `extra_vars` 有 `ansible_` 開頭的變數時回 400，其他的一律標為 `!unsafe`。
- `module_args` 含有 `{{` 或 `{%` 時回 400，包含解開跳脫字元之後才出現的。設定 `ALLOW_JINJA_IN_EXTRA_VARS` 是 `always` 時不檢查。AWX 在執行時才失敗。
- `limit` 不接受 `@` 開頭的 pattern，同 job。
- credential 的欄位是 `ASK` 時，密碼放在請求的最上層（例如 `ssh_password`），同 AWX；缺少時回 400 與 `passwords_needed_to_start`。密碼的存放與刪除同 ADR 0053。
- 組織的 host 數超過 `max_hosts` 時回 403。
- 組織是 inventory 的組織，記在工作中，inventory 刪除之後用來判斷權限。

### 執行

- private data dir、inventory script、credential 的注入與環境變數同 ADR 0053，沒有 project 的部分。另外設定 `AD_HOC_COMMAND_ID`，同 AWX。
- execution environment 依序是指定的、inventory 的組織預設的、全域預設的。
- 開始執行時再檢查一次 module 是否仍然允許。inventory 或 credential 已經刪除時失敗。
- `forks` 不超過 `MAX_FORKS`，執行時間受 `DEFAULT_JOB_TIMEOUT` 限制（預設沒有限制）。AWX 的這兩個設定不影響 ad hoc command，但是沒有上限的指令會一直佔用 `MAX_CONCURRENT_JOBS` 的名額。
- 同一個 inventory 可以同時執行多個，同 AWX。

### relaunch

以相同的內容建立新的工作，重新檢查權限與 `AD_HOC_COMMANDS`，密碼要重新輸入。回應另外有 `ad_hoc_command`（新的 id），同 AWX。

### 權限

依 ADR 0052 的通則，不新增 permission 與角色：

| 操作 | 需要的 permission |
| --- | --- |
| 檢視、事件與輸出 | `view_inventory` |
| 建立、relaunch | `adhoc_inventory`；有 credential 時加上 `use_credential`；指定的 EE 要看得到 |
| 取消 | 啟動它的人，或有 `change_inventory` |
| 刪除紀錄 | `delete_inventory`，還沒結束時回 409 |

- AWX 只有組織的管理者可以刪除紀錄，這裡與其他工作一致。
- inventory 刪除之後，由組織層級的同一個 permission 決定。
- 有還沒結束的 ad hoc command 時，刪除 inventory、credential 或組織回 409。

### 稽核

啟動、relaunch、取消與刪除各記一筆，附上 inventory。啟動的紀錄包含 `module_name`、`module_args`、`limit`、credential 等欄位；`extra_vars` 只記錄有提供。

### API

- `ad_hoc_commands/`、`ad_hoc_commands/<id>/`，以及 `cancel/`、`relaunch/`、`events/`、`stdout/`、`activity_stream/`；`inventories/<id>/ad_hoc_commands/`（列出與建立）。
- 欄位、狀態碼與 `related`、`summary_fields` 同 AWX，沒有提供的端點不列出。輸出的 `name` 是 module 的名稱，同 AWX。

不提供：`hosts/<id>/` 與 `groups/<id>/` 的 `ad_hoc_commands/`、`hosts/<id>/ad_hoc_command_events/`、`notifications/`。對 host 或 group 執行時使用 `limit`。

## 後果

- `limit` 是 `localhost` 的 ad hoc command 從 AWX 移過來時會失敗，要在 inventory 中加入 `localhost`。
- 能修改 inventory 的人可以加入 `localhost` 或改變連線方式，再以自己能使用的 credential 執行，仍然可以取得它的內容。這裡的限制只保護不能修改 inventory 的執行者。
- 在 `AD_HOC_COMMANDS` 加入會讀取控制端檔案的 module（例如 `copy`、`script`、`template`）時，執行者可以把注入的 credential 送到 host。設定的說明要提醒這一點。
- `module_args` 看得到 inventory 的人都看得到，也會留在稽核紀錄（預設 365 天）。機密要放在 credential。
- `shell` 的參數不能有 `{{` 或 `{%`，例如 `docker ps --format '{{.Names}}'`，同 AWX。

## 參考資料

- [AWX 的 ad hoc command](https://github.com/ansible/awx/blob/24.6.1/awx/main/models/ad_hoc_commands.py)
- [AWX 的 RunAdHocCommand](https://github.com/ansible/awx/blob/24.6.1/awx/main/tasks/jobs.py)
- [AWX 的權限檢查](https://github.com/ansible/awx/blob/24.6.1/awx/main/access.py)
- [awx.awx.ad_hoc_command 模組](https://github.com/ansible/awx/blob/24.6.1/awx_collection/plugins/modules/ad_hoc_command.py)
- [ansible 的 implicit localhost](https://docs.ansible.com/ansible/latest/inventory/implicit_localhost.html)
