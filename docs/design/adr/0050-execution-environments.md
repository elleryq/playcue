# 0050. execution environment：檢視權限沿用組織，選擇的順序同 AWX，預設是最早建立的全域 execution environment

- 狀態：已採用
- 日期：2026-12-27

## 脈絡

工作在執行節點上以 EE（容器映像檔）執行（ADR 0004、0005），使用者要能登記映像檔，並決定每個工作使用哪一個（#56）。`awx.awx` 的 `execution_environment` 模組與 `organization` 的 `default_environment` 要能使用。

AWX 的做法：

- execution environment 可以屬於組織，也可以是全域的（沒有組織）。它沒有 view permission：看得到組織就看得到，全域的所有人都看得到。
- 全域的只有 superuser 能修改。
- 工作依序使用 job template、project、組織、inventory 的組織的設定，最後是全域的預設。沒有設定全域的預設時，使用內建的映像檔，其次是最新建立的全域 execution environment。
- 可以指定任何 Container Registry credential，不檢查設定的人能不能使用它。

## 考慮過的選項

檢視的權限：

| 選項 | 優點 | 缺點 |
| --- | --- | --- |
| 新增 `view_execution_environment` | 與其他資源相同，不需要特別處理 | 與 AWX 不同；要加進 Organization Member 才看得到，既有的自訂角色會因此不能再指派 Organization Member（ADR 0029） |
| 沿用組織的 view permission | 與 AWX 相同，角色的 permission 也相同 | RBAC 的查詢要處理沒有 view permission 的類型 |

沒有任何設定時的預設：

| 選項 | 優點 | 缺點 |
| --- | --- | --- |
| 最新建立的全域 execution environment（AWX） | 不需要設定 | 新增一個全域的，就改變所有沒有設定的工作 |
| 最早建立的全域 execution environment | 新增時不影響既有的工作 | 刪除內建的之後，預設變成下一個 |
| 必須設定 | 最明確 | 安裝之後要先設定才能執行工作 |

## 決策

**資源與權限**

- 端點是 `execution_environments/` 與 `organizations/<id>/execution_environments/`（唯讀），欄位同 AWX。名稱在所有組織中不可重複，`managed` 一律為 false。
- 採用沿用組織的檢視權限。看得到組織的人看得到它的 execution environment，全域的所有已驗證的使用者都看得到。
- 新增 `add_`、`change_`、`delete_execution_environment`，API 上的名稱同 AWX（`awx.change_executionenvironment`）。內建角色是 ExecutionEnvironment Admin 與 Organization ExecutionEnvironment Admin，名稱同 AWX；Organization Admin 包含全部的 permission。
- 全域的只有 superuser 能建立、修改、刪除，也不能指派角色。屬於組織的可以由 superuser 改為全域，其他組織的變更都不允許（同 AWX）；改為全域時一併刪除它的角色指派，各有一筆稽核紀錄：留下的話，組織管理者會不能再管理有這些指派的成員，也不能自己撤銷。
- 角色的對象必須看得到組織：使用者是 superuser 或對組織有 `view_organization`；團隊屬於這個組織，或在組織上有含 `view_organization` 的角色。團隊的成員不一定看得到組織，看不到的人經由團隊得到的角色沒有作用，要另外加入組織。
- 指定 credential 時需要 `use_credential`，類型必須是 Container Registry。AWX 沒有檢查權限，知道 id 的人就能借用別人的 credential。
- PUT 沒有送出 `organization`、`credential`，或組織的 `default_environment` 時保留原本的值，理由同 ADR 0044：設為 null 會變成全域的。

**選擇**

1. 工作本身、job template、project 指定的（#61、#62 加入）。
2. 工作所屬的組織、inventory 的組織的 `default_environment`。能修改組織而且看得到那個 execution environment 就能設定，可以是其他組織的（同 AWX）。
3. 設定 `DEFAULT_EXECUTION_ENVIRONMENT`。
4. 最早建立的（id 最小的）全域 execution environment。把組織的改為全域時，如果它比目前的預設更早建立，就會變成新的預設；要避免時設定 `DEFAULT_EXECUTION_ENVIRONMENT`。

migration 建立全域的「AWX EE (latest)」（`quay.io/ansible/awx-ee:latest`），安裝之後不必設定就能執行工作；它可以修改或刪除。設定指向不存在的 execution environment，或一個都沒有時，工作失敗並說明原因，不改用其他映像檔。

**執行**

- 參數同 AWX：以 podman 執行，加上 `--user=root`、設定 `DEFAULT_CONTAINER_RUN_OPTIONS`、`--pull=<pull>`。registry 的帳密放在 `container_auth_data`，由執行節點上的 ansible-runner 寫成暫時的 auth file。
- `DEFAULT_CONTAINER_RUN_OPTIONS` 預設是空的，由執行節點的 podman 決定網路。AWX 的預設需要執行節點安裝 slirp4netns，新版的 podman 已改用 pasta。
- 密碼要列入工作的機密，寫入資料庫之前遮蔽。

**稽核**

- 紀錄屬於 execution environment 的組織；全域的只有 superuser 與 Platform Auditor 看得到紀錄。
- 刪除 credential 或 execution environment 而清除其他資源的欄位時，不另外記錄。

## 後果

- 執行節點要能連到 registry。內建的映像檔使用 `latest`，內容會隨上游改變；需要固定版本時改用有版本的 tag 或 digest。
- 修改 execution environment 的人可以決定工作執行的映像檔，因此可以取得使用它的工作所注入的機密。ExecutionEnvironment Admin 只應該指派給可以信任的人。
- 名稱全域唯一，建立時會透露其他組織已經使用這個名稱（同 AWX）。
- 內建角色使用了兩個新的名稱；已有同名的自訂角色時 `migrate` 會失敗並列出它們。
- 設定 `DEFAULT_EXECUTION_ENVIRONMENT` 時要檢查它存在，在設定的 API（#64）加上。
- 不提供 `copy/`、`unified_job_templates/`，以及 AWX 的 `AWX_ISOLATION_SHOW_PATHS`（掛載執行節點的目錄）。

## 參考資料

- [AWX 的 ExecutionEnvironment](https://github.com/ansible/awx/blob/24.6.1/awx/main/models/execution_environments.py)
- [AWX 選擇 execution environment 的順序](https://github.com/ansible/awx/blob/24.6.1/awx/main/models/mixins.py)
- [ansible-runner 的容器執行](https://ansible.readthedocs.io/projects/runner/en/stable/standalone/)
- [映像檔名稱的文法](https://github.com/distribution/reference/blob/v0.6.0/reference.go)
