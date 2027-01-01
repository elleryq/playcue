# 架構決策紀錄（ADR）

重要的設計決策各寫成一份 ADR，保留決策當時的脈絡、考慮過的選項與後果。整體範圍與方向見 [`../scope.md`](../scope.md)。

## 使用方式

- 新增 ADR：複製 [`template.md`](template.md)，取下一個編號，檔名為 `NNNN-簡短英文描述.md`，並更新下方索引。
- 已採用的 ADR 不改寫內容。決策改變時新增一份 ADR，並把舊的狀態改為「已取代」。
- 只能引用公開的上游專案與公開文件。

規則的完整說明見 [0001](0001-record-architecture-decisions.md)。

## 索引

| 編號 | 標題 | 狀態 |
| --- | --- | --- |
| [0001](0001-record-architecture-decisions.md) | 以 ADR 記錄架構決策 | 已採用 |
| [0002](0002-single-binary-postgresql-only.md) | 單一執行檔、以 controller 為核心、只依賴 PostgreSQL | 已採用 |
| [0003](0003-api-compatibility-scope.md) | API 相容範圍：controller API 與部分 gateway API | 已採用 |
| [0004](0004-control-plane-runs-no-ee.md) | 控制平面不執行 EE | 已採用 |
| [0005](0005-executors-receptor-and-kubernetes.md) | 執行器介面：內嵌 receptor 與 Kubernetes pod | 已採用 |
| [0006](0006-runner-streaming-in-go.md) | ansible-runner 的 transmit／process 以 Go 實作 | 已採用 |
| [0007](0007-project-sync-and-snapshots.md) | Project 同步與不可變快照 | 已採用 |
| [0008](0008-process-roles.md) | 行程角色：api、worker、all | 已採用 |
| [0009](0009-rbac-model.md) | RBAC：單一模型，舊角色 API 以轉換層提供 | 已採用 |
| [0010](0010-project-name.md) | 專案名稱：Playcue | 已採用 |
| [0011](0011-repository-layout.md) | Repository 配置與 Go module 結構 | 已採用 |
| [0012](0012-license-apache-2.md) | 授權：Apache-2.0 | 已採用 |
| [0013](0013-postgresql-access.md) | PostgreSQL 存取：pgx、sqlc 與自寫的 filter 組裝 | 已採用 |
| [0014](0014-migrations-goose.md) | Migration：goose | 已採用 |
| [0015](0015-http-router-stdlib.md) | HTTP router：標準函式庫 ServeMux | 已採用 |
| [0016](0016-startup-configuration.md) | 啟動設定：旗標、環境變數、設定檔 | 已採用 |
| [0017](0017-cli-kong.md) | CLI 框架：kong | 已採用 |
| [0018](0018-logging-slog.md) | Log：log/slog | 已採用 |
| [0019](0019-lint-golangci-lint.md) | Lint：golangci-lint | 已採用 |
| [0020](0020-serve-does-not-migrate.md) | serve 不自動執行 migration | 已採用 |
| [0021](0021-embed-receptor.md) | 內嵌 receptor 套件作為 mesh 節點 | 已採用 |
| [0022](0022-list-query-and-resource-endpoints.md) | 列表查詢參數：沿用 django-ansible-base 的語意，關聯條件以 EXISTS 組成 | 已採用 |
| [0023](0023-password-hashing-argon2id.md) | 密碼雜湊：argon2id，參數變強時於登入成功後重新雜湊 | 已採用 |
| [0024](0024-authenticator-chain-session-csrf.md) | 驗證器鏈、PostgreSQL session 與以 Fetch Metadata 防 CSRF | 已採用 |
| [0025](0025-rbac-evaluation-in-sql.md) | RBAC：沿用 django-ansible-base 的角色模型，權限在查詢時以 SQL 計算 | 已採用 |
| [0026](0026-gateway-identity-endpoints.md) | gateway API 的身分端點：沿用 django-ansible-base 的表示與權限檢查 | 已採用 |
| [0027](0027-change-user-permission-coverage.md) | 修改使用者：actor 要擁有 target 的每個 permission | 已採用 |
| [0028](0028-controller-identity-endpoints.md) | controller API 的身分端點：表示與請求的處理依 AWX，權限與 gateway 相同 | 已採用 |
| [0029](0029-role-assignment-permission.md) | 指派角色：指派者要擁有角色的每個 permission，組織成員另外檢查對象使用者 | 已採用 |
| [0030](0030-rbac-api.md) | RBAC API：兩套 API 共用 django-ansible-base 的表示，修改角色的規則較嚴格 | 已採用 |
| [0031](0031-role-access-and-gateway-members.md) | 誰能存取物件的端點與 gateway 的成員子端點：沿用 django-ansible-base，列出所有有權限的對象 | 已採用 |
| [0032](0032-personal-access-token.md) | personal access token：只存雜湊，scope 由 API 框架統一檢查 | 已採用 |
| [0033](0033-activity-stream.md) | 稽核：在寫入的交易中明確記錄，一份紀錄以兩套 API 的格式輸出 | 已採用 |
| [0034](0034-list-query-large-tables.md) | 大量資料的列表查詢：同一列的關聯不用 EXISTS，符合的筆數少時先篩選再排序 | 已採用 |
| [0035](0035-embedded-to-one-relation.md) | 同一列中只有一組欄位的關聯可以當作外鍵排序 | 已採用 |
| [0036](0036-related-user-filter-fields.md) | 經過關聯篩選使用者時只能使用摘要中的欄位 | 已採用 |
| [0037](0037-related-team-organization-filter-fields.md) | 經過關聯篩選團隊與組織時只能使用摘要中的欄位，組織不能以團隊篩選 | 已採用 |
| [0038](0038-username-uniqueness-check-authorized-only.md) | gateway 的帳號唯一性只對能設定帳號的 actor 在欄位驗證中檢查 | 已採用 |
| [0039](0039-access-list-role-assignments-filter.md) | 存取列表的 role_assignments 只走到授予這個物件權限的指派 | 已採用 |
| [0040](0040-session-limit-csrf-trusted-origins.md) | session 數上限與 CSRF 信任來源沿用 AWX 的執行期設定 | 已採用 |
| [0041](0041-authentication-failure-limit.md) | 驗證失敗以帳號加來源位址計數，存在 PostgreSQL，超過時回 429 | 已採用 |
| [0042](0042-worker-leader-heartbeat-bus.md) | worker 以專用連線的 advisory lock 選負責者，以資料表心跳判定失聯，NOTIFY 只送識別資料 | 已採用 |
| [0043](0043-secret-encryption.md) | 機密欄位以 AES-256-GCM 加密，金鑰由啟動設定提供，資料庫登記使用中的金鑰 | 已採用 |
| [0044](0044-credentials.md) | credential：內建類型定義在程式中，整個 inputs 視為機密，擁有者以角色指派表示 | 已採用 |
| [0045](0045-static-inventory.md) | 靜態 inventory：host 與 group 的權限來自 inventory，變數依 PyYAML 的規則解析，寫入時鎖住 inventory | 已採用 |
| [0046](0046-git-checkout-snapshot-format.md) | 以 go-git 只取得需要的 commit，快照是 gzip 壓縮的 tar，存成 large object | 已採用 |
| [0047](0047-unified-jobs-and-scheduling.md) | 工作的共用欄位放在一個資料表，由負責者指派，由 worker 執行 | 已採用 |
| [0048](0048-abandoned-work-units.md) | 送出之前先登記 unit，由負責者清除失效的 worker 留下的工作 | 已採用 |
| [0049](0049-job-events.md) | 事件依工作的建立日期分割，worker 直接寫入，寫完才結束工作 | 已採用 |
| [0050](0050-execution-environments.md) | execution environment：檢視權限沿用組織，選擇的順序同 AWX，預設是最早建立的全域 execution environment | 已採用 |
| [0051](0051-settings-api.md) | 設定的端點兩套 API 共用，沒有送出的設定不變，拒絕不存在的名稱，每個改變的設定各有一筆稽核紀錄 | 已採用 |
| [0052](0052-projects-and-updates.md) | project update：worker 取得原始碼，EE 只安裝 requirements，與結果在同一個交易中更新 project | 已採用 |
| [0053](0053-job-templates-and-jobs.md) | job template：啟動時固定執行的內容，另外記下使用者提供的值，會改變執行內容的修改需要 credential 的使用權限 | 已採用 |
| [0054](0054-product-name-header.md) | `X-API-Product-Name` 為 `Playcue`，不送 `X-API-Product-Version` | 已採用 |
| [0055](0055-ad-hoc-commands.md) | ad hoc command：沿用 job 的執行流程，只能在 inventory 的 host 上執行 | 已採用 |
| [0056](0056-websocket.md) | websocket：`NOTIFY` 只送工作的變更，各 `api` 副本從資料庫讀取事件，只送給看得到工作的連線 | 提議中 |
