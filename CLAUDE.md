# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## 語言

與使用者溝通、撰寫文件時一律使用正體中文（台灣用語）。

## 專案

**Playcue** 是以 Go 實作、與 AWX API 相容的輕量 Ansible 自動化控制平台。設計方向與範圍見 `docs/design/`。

開發機器已安裝 Go 1.26，但 `go` 不在 PATH 上，請使用完整路徑 `/usr/lib/go-1.26/bin/go`，或先執行 `export PATH=/usr/lib/go-1.26/bin:$PATH`。

## 建置與測試

```sh
export PATH=/usr/lib/go-1.26/bin:$PATH
make build                     # 產生 bin/playcue，版本由 git describe 注入
make test                      # go test -race ./...
make lint                      # golangci-lint run（設定在 .golangci.yml，ADR 0019）
make fmt                       # golangci-lint fmt（gofmt + goimports）
make vet                       # go vet ./...（lint 已包含 govet）
make sqlc                      # 依 migrations 與 queries 重新產生 internal/store/db
make sqlc-check                # 確認產生的程式碼與 SQL 一致（CI 也會檢查）
go test ./cmd/playcue -run TestConfigPrecedence        # 執行單一測試
go test ./cmd/playcue -run 'TestConfigPrecedence/flag' # 執行單一子測試
go run ./cmd/playcue serve --role all --log-format text   # 需要 PLAYCUE_DATABASE_URL、PLAYCUE_ENCRYPTION_KEYS，且已執行 migrate
make image                     # 以 deploy/container/Containerfile 建置映像檔（IMAGE=playcue:$(VERSION)）
```

- `make lint` 預設以 `go run` 執行固定版本的 golangci-lint，第一次會比較久；本機已安裝時可用 `make lint GOLANGCI_LINT=golangci-lint`。
- 升級 golangci-lint 時，Makefile 的 `GOLANGCI_LINT_VERSION` 與 `.gitlab-ci.yml` 的映像檔 tag 要一起改。
- sqlc 也以 `go run` 執行固定版本（`SQLC_VERSION`），需要 cgo，第一次建置約兩分鐘。CI 改為下載發行的執行檔（#79），升級時同時修改 `.gitlab-ci.yml` 的 `SQLC_VERSION` 與 `SQLC_SHA256`。
- 需要資料庫的測試用 `internal/store/storetest/migrated`：`migrated.NewPool(t)` 建立該測試專用、已套用所有 migration 的資料庫並回傳連線池，測試結束時刪除。migration 只在共用的 template database（`playcue_template_<migration 的雜湊>`，不會自動刪除，`make test-db-down` 會一起清除）中執行一次，各測試再從它複製。測試 migration 本身或需要空的資料庫時用 `storetest.NewDatabase(t)`（回傳連線字串）；沒有設定 `PLAYCUE_TEST_DATABASE_URL` 時略過測試。CI 的 test job 有 PostgreSQL 17 service 並設定這個變數。
- 本機測試資料庫：

  ```sh
  make test-db-up      # 以 podman 或 docker 啟動 postgres:17（127.0.0.1:55432），並印出要 export 的變數
  export PLAYCUE_TEST_DATABASE_URL="postgres://playcue:playcue@localhost:55432/playcue_test?sslmode=disable"
  make test
  make test-db-down
  ```

- `internal/runner`、`internal/executor/executortest`、`internal/jobcontrol`、`internal/jobrun` 與 `internal/projectupdate`（後三個另外需要測試資料庫）中與實際 `ansible-runner worker` 的相容測試（`TestCompat*`）讀取 `PLAYCUE_TEST_RUNNER_WORKER`（worker 的指令），未設定時略過：

  ```sh
  PLAYCUE_TEST_RUNNER_WORKER="ansible-runner worker" go test -run Compat ./internal/runner/ ./internal/executor/...
  PLAYCUE_TEST_RUNNER_WORKER="docker run --rm -i quay.io/ansible/awx-ee:latest ansible-runner worker" go test -run Compat ./internal/runner/
  ```

- `internal/executor/receptor` 對實際 receptor mesh 的整合測試（`TestMesh`）讀取 `PLAYCUE_TEST_RECEPTOR_PEER` 與 `PLAYCUE_TEST_RECEPTOR_CERTS`，未設定時略過，不在 CI 中執行。環境是 `deploy/compose`（執行節點以 rootless podman 執行 awx-ee）：

  ```sh
  (cd deploy/compose && ./gen-certs.sh && docker compose up -d --build)
  PLAYCUE_TEST_RECEPTOR_PEER=localhost:27199 PLAYCUE_TEST_RECEPTOR_CERTS=$PWD/deploy/compose/certs \
    go test -count=1 -run TestMesh -v ./internal/executor/receptor/
  ```

  升級 receptor 時要跑這個測試。測試的 node ID 是 `playcue-test`，憑證由 `gen-certs.sh` 產生；可以用 `PLAYCUE_TEST_RECEPTOR_NODE_ID` 改用其他憑證，不能與執行中的節點相同。

- `test/compat/collections/`：以 `ansible.platform` 與 `awx.awx` collection（GPL-3.0，只在測試時安裝到 `.cache/collections`，以 alai 安裝，版本固定在 `alai.lock`）對實際的 playcue 做相容測試，Basic 與 token 各跑一次（`awx.awx` 以 Basic 換 token 後都用 token，controller API 的 Basic 另外以 `uri` 檢查）。修改之後以相同的參數再執行一次確認沒有變更，權限不足的檢查要讓只有被測的那一項會擋（例如 read token 用 superuser 的）。`run.sh` 讀取 `PLAYCUE_COMPAT_URL`／`_USERNAME`／`_PASSWORD`（已啟動的 playcue 與 superuser），本機的執行方式見該目錄的 README。修改身分、RBAC、token 端點的行為時要跑這個測試。`job.yml`（不在預設的清單，以 `run.sh job` 執行）另外需要 worker 與執行節點：`execnode/start.sh` 在 `awx-ee` 容器中啟動 receptor 與測試用的 git repo，`execnode/worker.py` 去掉 podman 的參數，直接在容器中執行。修改 project update、job 的執行或它們的 API 時要跑。

CI（`.gitlab-ci.yml`）：`lint`、`sqlc`（`make sqlc-check`）、`test`、`runner-compat`、`collection-compat` 並行，通過後跑 `build`。只修改文件等不在 `.code-paths` 的檔案時只跑 `docs`（檢查 ADR 索引），新增最上層的程式目錄或設定檔時要加進 `.code-paths`；`collection-compat` 在合併後不在 `main` 重跑，可以從網頁手動執行；分支有新的 commit 時取消舊的 pipeline。預設分支與 git tag 另外跑 `build-image`，在 tag 為 `k8s` 的 runner（沒有 privileged）以 kaniko 建置映像檔並推到 GitLab Container Registry（tag 是 git tag 或 commit 的短 SHA，不推 `latest`）。`runner-compat` 以 pip 安裝與 awx-ee 相同版本的 ansible-runner 與 ansible-core（版本寫在 job 的變數中）。`collection-compat` 建置並啟動 playcue（PostgreSQL service）後執行 `test/compat/collections/run.sh`，之後啟動 worker，以 `awx-ee` 的 service 當作執行節點執行 `run.sh job`；playcue、worker 與執行節點的 log 保留為 artifact。測試用的 PostgreSQL 關閉同步寫入（`.postgres`）。`runner-compat` 有 PostgreSQL service，只列出有 `TestCompat*` 的套件，在其他套件新增時要加進去。所有 runner 共用同一個 cache（S3 相容的儲存，設定在 runner，不在本 repo，#80），`lint`、`test`、`collection-compat` 保留 `GOCACHE`，`test` 以 `-count=1` 避免使用上一次的測試結果。module cache 放在專案內的 `.cache/`，以 `.` 開頭的目錄不在 `./...` 內，不要用 `gofmt -l .` 這類會掃整個目錄的指令。

## 程式結構

- `cmd/playcue/`：唯一的執行檔。CLI 以 kong 定義（ADR 0017），子指令 `serve`（`--role api|worker|all`）、`migrate`、`user create`、`secret reencrypt`、`version`。
  - 設定項集中在 struct tag：旗標名稱、`PLAYCUE_` 環境變數、預設值、說明。
  - 優先順序為旗標 > 環境變數 > YAML 設定檔（`--config`）> 預設值（ADR 0016）。kong 原本讓設定檔蓋過環境變數，由 `cli.go` 的 `yamlLoader` 修正。
  - log 使用 `log/slog`，`--log-format json|text`、`--log-level`（ADR 0018）。
  - 任何有環境變數的設定都可以改用 `<ENV>_FILE` 從檔案讀取（例如 `PLAYCUE_DATABASE_URL_FILE`），與 `<ENV>` 同時設定時視為錯誤（`config.go`）。
  - `migrate` 套用 migration；`serve` 不自動 migrate，schema 不是最新時拒絕啟動（ADR 0020）。
  - `user create`（`--superuser` 建立第一個管理員）和 `migrate` 一樣是一次性的指令，schema 不是最新時拒絕執行；密碼從 `PLAYCUE_USER_PASSWORD` 或 `_FILE` 讀取，沒有密碼時拒絕執行。
  - `--encryption-keys`（`PLAYCUE_ENCRYPTION_KEYS`）是加密機密欄位的金鑰（ADR 0043），`serve` 沒有金鑰或少了資料庫登記的金鑰時拒絕啟動。`secret reencrypt` 是更換金鑰的步驟，新增存放密文的資料表時要加入 `cmd/playcue/secret.go` 的 `reencrypt`。
  - `serve` 的 `api`、`all` 角色在 `--listen`（預設 `:8080`）提供 HTTP API；`worker` 不開 HTTP。`--node-name` 預設為 hostname。`worker`、`all` 角色登記自己並更新心跳（`internal/worker`），並參加負責者選舉；負責者執行 `runLeader`（處理失聯的 worker，分批刪除過期的 session、token、驗證失敗的計數，以及超過保留天數的稽核紀錄與工作，ADR 0042、0049）。同一時間只需要一個副本做的工作加在 `runLeader` 中（`worker.go`）。`--receptor-*` 與 `--execution-nodes` 有設定時，worker 加入 mesh、排程並執行工作（ADR 0047）；mesh 節點自行停止時行程以錯誤結束。`--max-git-operations`（預設 2）限制每個 worker 同時執行的 git 子行程，每個的記憶體上限是 1 GiB。值是路徑的環境變數以 `_FILE` 結尾，與上面的 `<ENV>_FILE` 無關。`--session-cookie-secure`（預設 true）決定 session cookie 是否帶 `Secure`。`ReadTimeout` 為 1 分鐘（ADR 0032）。
- `internal/api/`：`NewHandler` 組裝 `http.ServeMux` 並加上 AWX 的 `X-API-Product-Name`（`Playcue`，不送版本，ADR 0054）、`X-API-Node`、`X-API-Time` 標頭。
  - 每個請求先經過驗證器鏈（`withAuth`，ADR 0024），結果以 `auth.NewContext` 放進 context，是否放行由 endpoint 決定。401 的 `WWW-Authenticate` 與說明依前綴而不同（`endpoint.WithChallenge`）：controller API 與 AWX 相同，gateway API 為 `Session`。
  - `/api/login/`、`/api/logout/`（也掛在 `/api/controller/`）是 session 的登入登出，不是 DRF 的 view，不經過 endpoint 的驗證檢查；登入與 POST 登出自行檢查 CSRF。
  - `gateway/`：gateway API（`/api/gateway/v1/`）的身分端點（ADR 0026）：根路徑（匿名）、`users/`、`organizations/`、`teams/`、`organizations/<id>/teams/`、`me/`、`session/`；`login/`、`logout/` 與 `/api/login/` 共用 `api` 套件的處理（gateway 的 GET `login/` 回 200 `{}`）。
    - 表示依 DAB 的 `CommonModelSerializer`（`id`、`url`、`related`、`summary_fields`、`created`、`created_by`、`modified`、`modified_by` 在前），`related` 只列已提供的端點。
    - 成員子端點 `organizations/<id>/users/`、`admins/`，`teams/<id>/users/`、`admins/`（`members.go`，ADR 0031）：GET 列出，`associate/`、`disassociate/` 以 POST `{"instances": [...]}` 在一個交易中指派或撤銷內建角色（`resource.Association`，一次最多 1000 個；移除時不看可見範圍）。
    - 權限依 DAB 的 `AnsibleBaseObjectPermissions`：看不到 404、看得到但沒權限 403；檢查寫在各資源的 `Create`／`Update`／`Delete`，OPTIONS 的 `actions` 由 `CanCreate`／`CanUpdate` 決定。
    - 使用者欄位的權限（username、email 只有管理者能改、is_superuser 只有 superuser 能設）依 DRF `to_internal_value` 的順序：欄位本身的錯誤先累積，依欄位順序第一個沒有權限的欄位立即回 403（不論其他欄位是否有錯），欄位本身不合法時不檢查它的權限。格式先以 `identity.ValidateUser` 檢查，帳號的唯一性以 `identity.Service.UsernameTaken` 查詢（DRF 的 `UniqueValidator`，重複時不檢查帳號的權限；只對能設定帳號的 actor 查詢，不能設定的一律 403，避免列舉帳號，ADR 0038），錯誤與其他欄位錯誤一起累積；權限由 `checkFields` 依欄位順序檢查。
    - GET `session/` 不延長 session（`auth.SessionAuth.NoRefresh`），POST 延長；`SESSION_COOKIE_AGE` 調短而到期時間超過新的逾時時，GET 也縮短（不會延長）並重送 cookie。`expires_in_seconds` 以資料庫的時間計算（`auth.Session.Remaining`）。
    - 使用者的建立、修改、刪除先以驗證當下的內容檢查權限，再交給 `identityapi` 在交易中重新檢查後寫入。
  - `identityapi/`：身分資源在兩套 API 共用的讀寫流程（ADR 0028）：`CurrentUser`、`ActorID`、created_by／modified_by 的使用者摘要（`WithCommon`），以及使用者的寫入（`CreateUser`／`UpdateUser`／`DeleteUser`）。各 API 只負責表示、欄位的取值、錯誤訊息與檢查順序，以檢查函式（`CreateCheck`／`UpdateCheck`）傳入交易中重新檢查。
    - 建立：雜湊在交易外算好，交易中以 `identity.ShareLockUser`（`FOR SHARE`）鎖住 actor、呼叫檢查函式後以 `CreateUserWithHash` 寫入。
    - 修改、刪除：交易中以 `identity.LockUser` 依 id 的順序鎖住 target 與 actor（避免互相修改時 deadlock），以鎖住後重新讀取的 target 與 actor、`rbac.WithTx` 呼叫檢查函式後寫入。
    - `rbac.WithTx` 要先以 `PinSettings` 在交易外讀好設定（`settings.Store` 用連線池，交易中讀取可能用盡連線池而卡住），否則 panic；rbac 讀取的設定以 `policySetting` 常數表示（新增時加在 `numPolicySettings` 之前並填寫 `policySettingKeys`），`PinSettings` 讀取全部；不要在 rbac 中直接呼叫 `settings.Store` 的方法。
    - 指派與撤銷角色（`SetGrant`，多個使用者時為 `SetGrants`）先以 `rbac.LockObject` 鎖住物件，再與修改使用者使用相同的鎖（順序為物件 → 使用者 → 角色，ADR 0031）；建立使用者時以 `Grant` 在同一個交易中指派。指派給使用者一律經過這裡，不要在請求中直接呼叫 `rbac.AssignUser`（鎖的順序，#49）。
    - 密碼雜湊在交易外以 `HashPassword` 先算好，修改密碼時在同一個交易中刪除該使用者其他的 session（`Sessions.WithTx`）；修改別人的密碼時也撤銷他所有的 token（ADR 0032）。鎖的順序是使用者 → token。
    - 鎖住 actor 之後以 `auth.Recheck` 確認請求的憑證還有效（驗證之後可能被撤銷，ADR 0032）；新增鎖住 actor 的寫入流程時也要呼叫。`UserChanges.IsAuditor`（controller 的 `is_system_auditor`）在同一個交易中以 `rbac.SetPlatformAuditor` 寫入。
    - 修改組織、團隊（`UpdateOrganization`／`UpdateTeam`，`objects.go`）：交易中依物件 → 使用者的順序以 `FOR UPDATE` 鎖住並重新讀取物件、以 `FOR SHARE` 鎖住 actor，重新檢查後只套用請求中的欄位（`OrganizationChanges`／`TeamChanges`）。請求指定團隊的組織時，組織先於團隊鎖住（`identity.LockTeam`，與刪除組織的順序相同）。
    - `SetTeamGrant` 是指派與撤銷團隊的角色。`WithActor` 在交易中以 `FOR SHARE` 鎖住 actor 並重新檢查後執行寫入；寫入 role definition 一律經過它（先鎖使用者、再鎖角色，ADR 0030）。`DeleteUser` 刪除前以 `rbac.LockUserRoles` 鎖住相關的角色，避免與刪除角色 deadlock。
  - `rbacapi/`：RBAC 的端點（ADR 0030），兩套 API 共用：`role_definitions/`（含 `user_assignments/`、`team_assignments/`）、`role_user_assignments/`、`role_team_assignments/`。表示依 DAB 的 serializer（controller API 也沒有 `type`），只有 `ObjectDescription` 等少數差異。
    - 指派的列表拒絕 `*_ansible_id` 與 `assignment` 篩選（400，`Resource.CheckQuery`）：忽略它們會讓 collection 刪除別人的指派。撤銷團隊的指派另外允許對團隊有 `change_team` 的人（`rbac.CanUnassignTeam`）。
    - 資源類型與 permission 以 slug 表示（`shared.team`、`shared.view_team`），由 `rbac` 的 `ContentTypeSlug`／`PermissionSlugs`／`Parse*Slug` 轉換。
    - `role_user_access/`、`role_team_access/`（ADR 0031，`access.go`）：能存取物件的使用者與團隊，以及授予權限的指派。查詢在 `rbac.Access`，規則與 `Has` 相同，修改權限計算時兩邊要一起改（`TestAccessMatchesHas` 比對）。列出看不到的使用者，所以只能以輸出的欄位篩選；`role_assignments__role_definition__name` 等只走到授予這個物件權限的指派（`Access.UserSchema`／`TeamSchema`，每個請求產生，ADR 0039）。
  - `tokenapi/`：personal access token 的端點（ADR 0032），兩套 API 共用：`tokens/` 與 `users/<id>/tokens/`、`personal_tokens/`（gateway 的子端點唯讀）。可見範圍、權限與寫入在這裡，表示與欄位在各 API 的 `tokens.go`。只能替自己建立；token 的值只在建立的回應中（`Token.Value`），不可記錄。
  - `settingsapi/`：執行期設定的端點（ADR 0051），兩套 API 共用：`settings/`（分類）與 `settings/<分類>/`（另有 `all`、`changed`）。superuser 可以修改，Platform Auditor 可以讀取。PUT 與 PATCH 相同，沒有送出的不變；在 `settings` 註冊的設定會自動出現。需要查詢資料庫的檢查（例如 `DEFAULT_EXECUTION_ENVIRONMENT` 要存在）寫在這裡。
  - `activityapi/`：稽核紀錄的端點（ADR 0033），兩套 API 共用查詢、可見範圍與遮蔽（`MaskedChanges`）；表示與篩選的欄位在各 API 的 `activity.go`。controller 為 `activity_stream/` 與使用者、組織、團隊的 `activity_stream/` 子端點，gateway 為 `activitystream/`，都只有 GET。操作者只能以 id 與帳號篩選（不可加入 email）。
    - `coverage_test.go` 的 `TestEveryWriteIsRecorded` 以 `endpoint.Observe` 列出所有寫入的端點，逐一確認產生紀錄。新增寫入的端點時要在這裡加上案例；不需要記錄的要明確列為例外。`TestWriteFailsWithoutActivity` 以相同的案例確認紀錄寫不進去時變更也失敗。直接掛在 mux 上的寫入路徑（登入、登出）不會被列出，要另外測試。
  - `apitest/`：API 測試共用的環境（`apitest.New`：實際資料庫、API handler、superuser／Platform Auditor／組織 A 的管理者與成員／沒有角色的使用者）與輔助函式，只給測試使用。
  - `controller/`：controller API，`Server.Register(mux, prefix)` 對 `/api/v2/` 與 `/api/controller/v2/` 各掛一次（ADR 0015）。身分端點見 ADR 0028：根路徑（匿名）、`users/`、`organizations/`、`teams/`、`me/`、成員子端點（以內建角色的直接指派計算：`rbac.DirectUsers`／`DirectObjects`）、`organizations/<id>/teams/`（GET 與建立）。
    - `organizations/<id>/users/`、`admins/` 與 `teams/<id>/users/`（`members.go` 的 `memberList`，ADR 0029）可以 associate、disassociate，以及建立使用者並指派；`users/<id>/organizations/`、`admin_of_organizations/`、`teams/` 唯讀，同 AWX。
    - 表示依 AWX 的 serializer：`id`、`type`、`url`、`related`、`summary_fields`、`created`、`modified` 在前；`related` 是有順序的 `links`，`named_url` 只在詳細頁與建立、修改的回應中（`resource.Context.Detail`）。
    - 能不能做由 gateway 使用的 `rbac` 判斷，AWX 比較嚴格的限制另外加上（例如 POST `users/` 只有 superuser、非 superuser 不能把團隊移到其他組織、`max_hosts` 只有 superuser 能改）。
    - 檢查順序依 AWX：先以請求的原始內容檢查權限（DRF 的 `check_permissions`），使用者再經過 `updateFilter`（AWX 的 `update_filter`，`Cannot change ...`），最後才是欄位驗證。帳號的唯一性在欄位驗證中以 `UsernameTaken` 查詢，與其他欄位錯誤一起回傳；建立成員時只對能建立的 actor 查詢（ADR 0038，#87）。
    - 欄位依 AWX 的 `CharNullField`／`BooleanNullField` 接受 null（`StringField.NullAsEmpty`、`BoolField.NullAsFalse`；`is_system_auditor` 除外）；建立與 PUT 時有預設值的欄位（`description`、`max_hosts`）設為預設值，`is_superuser`、`is_system_auditor` 在 PUT 時保留原本的值。
    - `credential_types/`、`credentials/`（`credentials.go`，ADR 0044）：類型唯讀。建立 credential 時 `user`、`team`、`organization` 恰好一個，先檢查擁有者與權限，再驗證其他欄位；寫入以 `identityapi.Service.Write`（鎖住物件 → actor → 重新檢查）執行。PUT 沒有送出 `organization`、`inputs` 時保留原本的值。`users|teams|organizations/<id>/credentials/` 可以列出與建立。
    - `inventories/`、`hosts/`、`groups/`（`inventories.go`、`hosts.go`、`groups.go`，ADR 0045）：host 與 group 的寫入一律經過 `editInventory`（鎖住 inventory → actor → 重新檢查 `change_inventory`），可見範圍是 `rbac.VisibleThrough`。host 與 group 建立之後不能移到其他 inventory。`variable_data/`（PUT 與 PATCH 都取代全部）與 `script/` 以 `resource.RegisterSubView` 掛上。
    - `joboutput.go`：各類型工作的事件、host 結果與 `stdout/`（ADR 0049），以 `registerJobOutput` 掛上，可見範圍來自工作的資源。host 與 group 的 `job_events/` 以 `job.HostEvents`、`GroupEvents` 限制在它們有結果的 job，才不會讀取所有的分割。
    - `execution_environments/`（`execution_environments.go`，ADR 0050）：權限以 `canManageEE` 檢查（全域的只有 superuser），指定 credential 時需要 `use_credential`。之後指向 execution environment 的欄位以 `rbac.CanViewObject` 檢查看不看得到。
    - `projects/`、`project_updates/`（`projects.go`、`project_updates.go`，ADR 0052）：寫入以 `withProject`、`withUpdate` 鎖住物件並重新檢查權限。使用新的 credential，或把原本的 credential 用在其他網址或 execution environment（`project.RedirectsCredential`）時需要 `use_credential`。啟動 update 需要 `update_project`；取消是啟動它的人或有 `change_project` 的人，已經結束時回 405。工作的權限與稽核的規則是通則，之後的工作類型沿用。
    - `job_templates/`、`jobs/`（`job_templates.go`、`launch.go`、`jobs.go`，ADR 0053）：寫入以 `withTemplate`、`withJob` 鎖住物件並重新檢查權限。修改不在 `jobtemplate.Harmless` 中的欄位時，另外需要 project、inventory 與每個 credential 的使用權限，新增 job template 的欄位時要決定它屬於哪一種。啟動與 relaunch 都經過 `startJob`，權限在 `requireLaunch`。還沒有支援的功能（survey 等）在 `rejectUnsupported` 拒絕，支援之後從那裡移除。job 的權限以 `requireJob` 檢查：看 job template，刪除之後看組織層級的。啟動時輸入的密碼不可記錄，也不可出現在錯誤訊息中。
    - `ad_hoc_commands/`（`ad_hoc_commands.go`，ADR 0055）：另外掛在 `inventories/<id>/ad_hoc_commands/`。建立與 relaunch 都經過 `runAdHoc`（`adhoc_inventory`、`use_credential`），其他權限看 inventory，刪除之後看組織層級的（`requireAdHoc`）。密碼在請求的最上層，不可記錄。
  - `endpoint/`：controller API 與 gateway API 共用。每個 endpoint 以 `endpoint.Register(mux, pattern, endpoint.Endpoint{...})` 註冊，行為同 DRF 的 APIView：每個回應帶 `Allow`（依 Django 的方法順序），OPTIONS 回 metadata（`name`、`description`、`renders`、`parses`，有欄位時加 `actions`，列表加 `types`、`search_fields`、`max_page_size`），其他方法回 405。有 `Actions` 時必須設定 `OnError`（以呼叫端的 logger 處理錯誤），否則 `Register` 會 panic。
    - 預設需要驗證：沒有憑證回 401，驗證先於方法的檢查（沒有憑證時不支援的方法也是 401）。只有 `Anonymous: true` 的 endpoint（API 根路徑、ping）允許匿名；憑證錯誤或 CSRF 失敗時，匿名的 endpoint 也回 401／403。
    - token 的 scope 也在這裡檢查（`auth.Identity.Allows`）：`read` 的 token 送出寫入請求時回 403，先於方法的檢查；各資源不必處理。不經過 `endpoint.Register` 的寫入路徑要自行檢查。
    - 測試直接呼叫 mux 時，要以 `auth.NewContext` 放入已驗證的 `auth.State`，否則都是 401。
  - `resource/`：資源端點的共用 HTTP 層（ADR 0022）。`resource.Register` 依 `Resource[T]` 掛上列表（`<path>/`）與詳細頁（`<path>/<id 或 named URL>/`），`RegisterSubList` 掛上關聯子端點（GET 列出；POST `{"id": N}` associate、加 `"disassociate": true` 為 disassociate、沒有 id 時在父物件下建立）。`SubList.CanCreate` 決定子端點的 OPTIONS 是否列出 POST（依父物件），nil 時使用子資源的 `CanCreate`；欄位與列表不同時用 `Resource.DetailFields`、`SubList.Fields`；父物件看不到時 OPTIONS 也回 404。
    - 資源只提供 `List`／`Count`（以 `query.Query` 查詢）、`ID`、`Render`，以及選用的 `Create`／`Update`／`Delete`；詳細頁、named URL 與子端點都透過 `List` 查詢，不要另外寫以 id 查詢的路徑。列表的內容要與詳細頁不同（例如截斷）時另外設定 `ListPage`。
    - RBAC 的可見範圍放在 `Resource.Visible`，由框架套用到所有讀取路徑；不要在 `List`／`Count` 中自行加條件。
    - 請求內容以 `Payload` 依 DRF serializer 的規則取值（`String`、`NullableString`、`Int`、`Bool`、`Ref`），錯誤訊息與 DRF 相同；最後以 `p.Err()` 取得 `*ValidationError`。
    - `SubList.Association` 另外提供 DAB 格式的 `associate/`、`disassociate/`；`RegisterListView` 是範圍由路徑決定的唯讀列表（不屬於某個資源的子端點）。`RegisterSubView` 是物件之下只有一個值的子端點（GET，選用 PUT、PATCH；不是 JSON 的內容用 `Serve`；取消工作等動作用 `Post`，不讀取請求的內容，成功時回 202；以請求的內容啟動工作用 `Launch`，成功時回 201）。只有詳細頁的資源設定 `DetailOnly`。`SubList.DisassociateID` 是不需要看得到子物件就能移除的關聯。
    - 回傳 `*ValidationError`（與 `core.ValidationError` 是同一個型別）為 400、`ErrNotFound`（或 `core.ErrNotFound`）為 404（`{"detail": "Not found."}`）、`ErrPermissionDenied` 為 403、`core.ErrUnknownActor`（操作期間 actor 被刪除）為 401（驗證失效，`endpoint.WriteActorGone`：帶 `WWW-Authenticate`，detail 依驗證方式與下一個請求相同）、`*query.Error` 為 400／403、`*core.ActiveJobsError`（還有沒結束的工作，不能刪除）為 409、`ErrMethodNotAllowed`（物件目前的狀態不能執行這個動作）為 405，其他錯誤記錄後回 500。
    - `API` 設定兩套 API 的差異：`ControllerAPI`（每頁 25、非欄位錯誤的 key 為 `__all__`、AWX 的 OPTIONS metadata）、`GatewayAPI`（每頁 50、`non_field_errors`、DRF 的 `SimpleMetadata`：`actions` 只有有權限的 POST／PUT，欄位依 `Fields` 的順序）。
    - `*PermissionError` 為有內容的 403（`{"detail": ...}` 或欄位 → 訊息），`*BadRequestError` 為 400 的 `{"detail": ...}`（DRF 的 `ParseError`），`*MessagesError` 為 400 的訊息陣列（DRF 以字串建立的 `ValidationError`）。
    - OPTIONS 的 `POST`／`PUT` 在兩種格式都依 `CanCreate`／`CanUpdate` 決定是否列出（DRF 的 `SimpleMetadata` 與 AWX 的 `determine_actions`）。
  - `render/`：DRF 相容的 JSON 回應與錯誤（`{"detail": ...}`），以及 OPTIONS 的 `Metadata`／`Actions`／`FieldInfo`。endpoint 填寫完整的 `FieldInfo`，輸出時由 `Actions.MarshalJSON` 依方法套用 AWX 的後處理（GET 不輸出 required 等、POST/PUT 省略唯讀欄位）。
  - `/api/` 下沒有對應的路徑時回 JSON 的 404（`The requested resource could not be found.`），與 AWX 相同。
  - 回應的欄位名稱與順序以 AWX 為準，用 struct 定義欄位順序。
- `internal/auth/`：可串接的驗證器（ADR 0024）。`Authenticator` 有三種結果：沒有這種憑證（`nil, nil`，交給下一個）、成功（`*Identity`）、憑證錯誤（`*auth.Error`，401／403，不再嘗試）；其他錯誤由 API 層回 500。`Chain` 的順序是 Basic、token（都是 `Authorization` header）、session（cookie）。
  - `Basic`：訊息同 DRF；`AUTH_BASIC_ENABLED` 為 false 時視為沒有憑證；不建立 session、不更新 `last_login`。驗證失敗記 warning（帳號、來源位址），不記密碼。
  - `Limiter`：Basic 與 session 登入共用的驗證失敗次數限制（ADR 0041）：以（帳號, 來源位址）的 SHA-256 計數在 `auth_failures` 表，15 分鐘內失敗 5 次鎖定 1 分鐘、之後加倍到 1 小時，鎖定中回 429（`Retry-After`，訊息同 DRF 的 `Throttled`）且不驗證密碼。驗證前 `Begin`、驗證後 `Attempt.Fail`／`Succeed`（其他錯誤以 defer 的 `Done` 結束，不計數）；驗證前只讀取一次計數，同一個 key 同時驗證的數量在每個副本中限制為門檻減去已失敗的次數，其他的等待。過期的計數由負責者清理。驗證失敗的 log 以 `FailureLog` 在每個副本中節流（同一個（方式, 帳號, 來源位址）每分鐘一筆，之後附上略過的次數），Basic、token、session 登入共用 `api` 建立的一個；新的驗證失敗路徑也要經過它。
  - `Sessions`：session 存在 `sessions` 表，cookie（`playcue_sessionid`）是隨機 token，資料庫只存 SHA-256。閒置逾時為 `SESSION_COOKIE_AGE`；登入時在同一個交易中刪除超過 `SESSIONS_PER_USER` 的舊 session（同 AWX，-1 不限制，`LoginParams.Limit` 為 nil；有上限時以 `FOR NO KEY UPDATE` 鎖住使用者，讓同一個使用者的登入依序執行）。剩餘時間少於逾時減 1 分鐘時才延長（避免每個請求都寫入），是否延長以資料庫的時間判斷，在 CSRF 檢查之後才延長。`Session` 的 `String`／`LogValue` 不輸出 token。`DeleteUser` 給修改密碼時使用。`Login` 在交易中以 `FOR SHARE` 鎖住使用者並比對密碼的版本（`LoginParams.PasswordVersion`，來自 `identity.AuthenticateVersion`），驗證之後密碼被修改或使用者被刪除時回傳 `identity.ErrInvalidCredentials`，登入回 401。
  - `Tokens`／`TokenAuth`：personal access token（`Authorization: Bearer playcue_pat_...`，ADR 0032）。`tokens` 表只存 SHA-256。不存在、過期或格式不正確都是 401 `Invalid token.`，不退回 session。`last_used` 最多每分鐘更新一次；有效期間由設定 `OAUTH2_PROVIDER` 決定，建立時計算。scope 只有 `read`、`write`（包含 `read`），以 `ParseScope` 檢查。`Create` 在交易中鎖住使用者並以 `Recheck` 確認憑證。
  - `Recheck`：在交易中、鎖住使用者之後，確認請求的憑證沒有在驗證之後被撤銷（session、token 的資料列還在且沒有過期、token 仍有 write scope，Basic 的 `users.password_version` 沒有改變），無效時回傳 `core.ErrUnknownActor`。
  - `SessionAuth`：無效或過期的 session 視為沒有憑證；寫入請求以 `auth.CSRF`（`http.CrossOriginProtection`，不通過時才讀取執行期設定 `CSRF_TRUSTED_ORIGINS` 加入信任來源再檢查，ADR 0040）檢查 CSRF（不發 csrftoken），登入與 POST 登出共用。Basic 與 token 不檢查 CSRF。
- `internal/audit/`：稽核紀錄（ADR 0033）。`core` 與 `auth` 的寫入方法在同一個交易中以 `audit.Record` 記錄，紀錄寫入失敗時變更也失敗；不要在 API 層記錄。
  - 記錄的欄位與敏感欄位以 `audit.Define` 宣告（`identity/audit.go`、`rbac/activity.go`、`auth/token.go`），沒有宣告的欄位不會記錄。敏感欄位只記下有修改，不可把值或雜湊傳給 `audit`。
  - 修改與刪除先鎖住資料列、讀出舊值，以 `Schema.Diff` 計算差異；沒有改變時不寫入也不記錄。刪除操作者自己時，要在刪除之前記錄（帳號由資料庫讀出）。
  - 操作者（`actor`）為 nil 表示系統（CLI）；節點名稱由 `api` 以 `audit.WithNode` 放進 context。
  - 可見範圍由紀錄的 `Organizations`、`Subject` 與 `rbac.VisibleActivity` 決定（先查出可以存取的 id，再以實際的值組成條件，#77）。新增資源時要決定它所屬的組織。
  - `Cleaner` 由負責者執行，依設定 `ACTIVITY_STREAM_RETENTION_DAYS`（預設 365，0 為永久保留）分批刪除；設定不合格時不刪除。
- `internal/core/`：領域邏輯，不依賴 API 的形狀。`core.ValidationError`（欄位錯誤與非欄位錯誤，訊息沿用 Django／DRF）與 `core.ErrNotFound` 由 `resource` 的錯誤處理轉成 400／404，資源可以直接回傳。寫入方法的 actor 不是存在的使用者時回傳 `core.ErrUnknownActor`，以 `core.IsActorConstraint` 判斷外鍵名稱；新增有 `created_by_id`／`modified_by_id` 的資料表時要更新 `core/actor.go` 的清單，`TestActorConstraints` 會從資料庫核對。
  - `identity/`：使用者、組織、團隊。`Service` 提供 `List*`／`Count*`（以 `UserSchema`、`OrganizationSchema`、`TeamSchema` 組成的 `query.Query`）、`Get*`、`Create*`、`Update*`（傳入完整的物件；使用者只驗證與鎖住後的值不同的欄位，資料庫中已存的不合法值不影響其他欄位的修改，#68）、`Delete*`；寫入方法的 `actor` 寫入 `created_by`／`modified_by`，nil 表示系統；actor 不是存在的使用者時回傳 `ErrUnknownActor`（即 `core.ErrUnknownActor`）。唯一性與外鍵以資料庫的 constraint 檢查，轉成 `ValidationError`。
  - 其他資源以 `EXISTS` 指向使用者的關聯（`created_by`、`modified_by`、角色指派與 token 的 `user`）一律以 `identity.UserRef` 宣告（稽核紀錄的操作者是更嚴格的嵌入欄位，不要改）：經過關聯只能以 `id`、`username`、`first_name`、`last_name` 篩選與排序，避免猜出看不到的使用者的 email（ADR 0036）。指向組織、團隊的關聯同樣以 `identity.OrganizationRef`／`TeamRef` 宣告，只能以 `id`、`name`、`description` 篩選與排序，組織沒有 `teams` 關聯（ADR 0037）。關聯的對象有可見範圍時，經過關聯只能使用摘要中的欄位、只走一層，新增資源的關聯時依同樣的規則；所有已驗證的使用者都看得到的資源（role definition、content type）不受限制。
  - 帳號在寫入前以 `NormalizeUsername`（NFKC，同 Django 的 `normalize_username`）正規化（修改時只在帳號有改變時正規化，資料庫中沒有正規化的舊帳號在修改其他欄位時保持原樣），API 在驗證與權限檢查前、session 登入在驗證前也先正規化（Basic 不正規化，同 DRF）；email 依 Django 4.2 的 `EmailValidator` 檢查（`email.go`，網域要有 TLD，只有 `localhost` 例外，#31）。
  - 使用者的密碼雜湊不在 `User` 中，只能以 `SetPassword`、`Authenticate` 存取；空字串表示沒有本地密碼（資料庫為 NULL）。`Authenticate` 對不存在的帳號、沒有本地密碼或雜湊格式錯誤時也以防時間差的雜湊（`Hasher.Placeholder`，在 `New` 中產生）做一次驗證（避免時間差），PostgreSQL 的 text 不接受的帳號（NUL、不合法的 UTF-8）視為不存在，不查詢資料庫，參數比目前弱時重新雜湊（只看較弱，避免升級期間新舊版本來回改寫），不更新 `last_login`（由呼叫端以 `RecordLogin` 決定）。
  - `identity/password/`：argon2id、PHC 字串（ADR 0023）。semaphore 以記憶體加權（總量為同時計算數 × 目前參數的記憶體），`Verify` 依字串中的參數計算時也不會超過；`DefaultParams()` 是函式，不可修改；`New` 與解析雜湊共用參數範圍，參數超出範圍時 `New` 會 panic。
  - 組織與團隊的成員關係不在 identity，由 RBAC 的角色指派表示。
  - `rbac/`：RBAC 核心（ADR 0009、0025），沿用 django-ansible-base 的模型、依 AWX 的設定。資源類型、permission 與父資源定義在 `registry.go`（不是資料表），內建角色由 migration 建立，`TestManagedRoles` 核對 `ManagedRoles()` 與資料庫。
    - role definition 與使用者／團隊的指派（`AssignUser`／`AssignTeam` 依角色的資源類型取物件 id，重複指派回傳既有的指派；多個使用者用 `AssignUsers`／`UnassignUsers`）。在交易中（`WithTx`）的寫入方法不建立 savepoint，除了 `core.ErrNotFound` 以外的錯誤都要讓整個交易失敗。指派以 `content_type`＋`object_id` 參照物件，沒有外鍵：每個 RBAC 物件的資料表都要有呼叫 `rbac_delete_object_assignments` 的 trigger。
    - `DirectUsers`／`DirectObjects` 是列表的條件：在物件上有內建角色（`OrganizationMember` 等常數）的直接使用者指派，給 controller 的成員子端點。`SetPlatformAuditor` 新增或刪除 Platform Auditor 的全域指派。
    - 權限在查詢時以 SQL 計算，不預先展開：`Has`（單一物件；`add_<type>` 檢查父物件）、`HasGlobal`、`HasAnywhere`、`Visible`（列表的 `query.Cond`，給 `Resource.Visible`）、`VisibleThroughOrParent`／`HasOnParent`（父物件刪除之後仍然保留的資源，例如 job；不經過 `query.Query` 的查詢用 `AccessibleIDs`）、`VisibleUsers`／`VisibleTeams`／`CanChangeUser`／`CanAdministerUser`（不含修改自己；兩者都需要時用 `UserAccess`，在鎖住使用者的交易中只查一次）／`CanAddUser`／`CanManageTeams`（DAB 的政策，`CanManageTeams` 依 AWX，讀取 `ORG_ADMINS_CAN_SEE_ALL_USERS`、`MANAGE_ORGANIZATION_AUTH`；`CanChangeUser` 比 DAB 嚴格，actor 要涵蓋 target 所有的權限：每個指派的物件上的 `change_<type>` 與角色中的每個 permission，見 ADR 0026、0027）、`CanManageAssignment`／`CanAssignUser`（誰可以指派角色：actor 要有物件的 `change_<type>` 與角色中的每個 permission，指派含 `member_organization` 的角色時另外要涵蓋對象的權限，ADR 0029）、`PlatformAuditors`。superuser 一律通過。
    - `VisibleAssignments` 是角色指派的可見範圍（看得到物件就看得到指派）；`ModifyRoleDefinition` 以鎖住後的內容修改角色。
    - 沒有 view permission 的類型（execution environment，ADR 0050）看得到父物件就看得到，沒有父物件的所有人都看得到；列表使用 `Viewable`，單一物件使用 `CanViewObject`，不可以用 `"view_"` 加上類型組成 permission。
    - 新增 RBAC 資源時：在 `registry.go` 註冊（含 slug 的前綴，API 的名稱不同時設定 `model`）、在 `rbacapi` 的 `objectPaths` 與 `identityapi` 的 `controllerOnly` 加上 URL 名稱、在 `activityapi` 的 `paths` 與兩套 API 的 `activity.go` 加上類型、資料表加上 trigger、以 migration 更新內建角色。
  - `project/`：project 與 project update（ADR 0052），以及取得原始碼（ADR 0046）。`Fetcher.Resolve` 查詢遠端目前的 commit，`Checkout` 把內容（含 submodule，不含 `.git`）寫到目錄。每次操作以執行檔本身啟動子行程（`HelperCommand`，由 `cmd/playcue/main.go` 處理），限制記憶體與下載大小並與金鑰隔開；`worker` 的方法只在子行程中執行，使用 `Fetcher` 的測試要在 `TestMain` 中呼叫 `project.Helper`。呼叫端要給有期限的 ctx。只有這個套件可以 import go-git（depguard），它的傳輸設定是全域的。不連線到本機與 link-local 的位址（`AllowLocal` 只用於測試）。不支援 `file://` 與本機路徑。錯誤訊息不可包含網址中的密碼；`Auth` 不可記錄。測試以本機的 `git` 指令建立 repo 與 HTTP、SSH 伺服器，沒有 `git` 時略過。
    - 鎖的順序是組織 → credential → execution environment → project → 工作：修改前以 `Service.Lock` 鎖住，建立前以 `Hold` 擋住關聯物件被刪除。建立 project 或修改原始碼的來源時，在同一個交易中啟動 update。
    - `scm_url` 沒有加密，不可以含有密碼；沒有 credential 時也不可以含有帳號（可能是 token，ssh 除外）。其他資源指向 project 的關聯以 `project.Ref` 宣告。
    - 啟動使用 project 的工作時，在同一個交易中呼叫 `DependOnUpdate`，需要時（`scm_update_on_launch`）等待或啟動 update。
  - `jobtemplate/`：job template 與 job（ADR 0053）。啟動時以 `PrepareLaunch`／`PrepareRelaunch` 鎖住使用的物件並決定採用哪些值，呼叫端檢查權限之後以 `Launch.Run` 啟動；鎖的順序寫在套件文件。新增設定的欄位時要一起改 `options.go`（`Options`／`Ask`、欄位清單、稽核、轉換）。`limit` 不接受 `@` 開頭的 pattern（`inventory.PatternReadsFile`，ansible 會讀取檔案並印出內容）。啟動時輸入的密碼加密存在 `job_passwords`，job 結束時由 trigger 刪除。其他資源指向 job template 的關聯以 `jobtemplate.Ref` 宣告。
  - `adhoc/`：ad hoc command（ADR 0055）。啟動時依序呼叫 `Check`（交易外，欄位與設定）、`Hold`、`Run`；relaunch 以 `Relaunch` 取得內容後走同樣的流程。只有 inventory 執行權限的人可以使用 credential，所以 `extra_vars` 不接受可以改變連線對象的變數（`ansible_` 開頭與 `inventory_hostname`），`module_args` 的 Jinja2 檢查（`hasTemplate`）要先解開跳脫字元。可以使用的 module 在設定 `AD_HOC_COMMANDS`，執行時以 `CheckModule` 再檢查一次。稽核紀錄有 `module_args` 的內容，`extra_vars` 只記錄有提供。
  - `credential/`：credential type 與 credential（ADR 0044）。內建類型的輸入欄位在 `builtins`（資料表只有識別與名稱，`TestBuiltinTypes` 核對）。機密欄位在 `inputs` 中以密文存放，空字串與 `ASK` 例外；API 以 `Credential.Display` 輸出，執行時以 `Service.Resolve` 取得明文（`Values`，必填欄位在這時才檢查）、以 `Inject` 組成 ansible 的參數、檔案與密碼提示。這些值都不可記錄。修改要在交易中先 `Lock` 再 `Update`（鎖的順序：金鑰登記 → 組織 → credential）。刪除組織時以 `identity.OnDeleteOrganization` 一併刪除並記錄；之後屬於組織的資源也用這個方式。
    - 角色的對象有限制（`rbac.CheckUserAssignee`／`CheckTeamAssignee`：要在 credential 的組織中），新增指派角色的路徑時也要呼叫。
  - `executionenv/`：execution environment（ADR 0050）。執行工作時以 `Service.Resolve` 決定使用哪一個、以 `Params` 取得 ansible-runner 的容器參數；`Params.Secrets` 要加進 `jobcontrol.Prepared.Secrets`，`*UnavailableError` 的訊息可以顯示給使用者（轉成 `jobcontrol.Failure`）。鎖的順序是組織 → credential → execution environment，刪除前以 `LockForDelete` 先鎖住以它為預設的組織。刪除組織會清除其他組織的欄位時，那些組織要加進 `LockOrganizationsForDelete` 一開始就鎖住。改為全域時以 `rbac.RemoveObjectAssignments` 刪除角色指派。
  - `job/`：各類型的工作共用的欄位與狀態轉換（ADR 0047），狀態一律經過這個套件寫入。建立時在同一個交易中依序呼叫 `Create`、寫入類型的資料、`Start`；要等待其他工作時在 `Start` 之前呼叫 `DependOn`，相依的工作沒有成功時它也會失敗。刪除工作要先 `Lock` 再 `Delete`，不要直接刪除資料列（相依的紀錄會一起消失）。
    - 啟動時輸入的密碼以 `SavePasswords` 加密存在 `job_passwords`、以 `Passwords` 讀取，新的工作類型要加進刪除它的 trigger。刪除物件時要檢查的未結束工作（`ListActive*Jobs`）也要加上新的類型。
    - 事件（ADR 0049）存在各類型的分割資料表，查詢時一定要加上 `EventsOf(j)`，才會只讀取一個分割。`Cleaner` 由負責者執行，依設定 `JOB_RETENTION_DAYS`（預設 120，0 為永久保留）刪除舊的工作與沒有工作的分割。修改事件的欄位時，三個資料表要一起改。
  - `inventory/`：靜態 inventory、host、group（ADR 0045）。host 與 group 的寫入在 `Service.Edit` 回傳的 `Edit` 上，它已鎖住 inventory，名稱、循環與 `max_hosts` 的檢查都依賴這個鎖。`ParseVariables` 依 PyYAML（YAML 1.1）的規則解析變數；變數不是機密，會出現在稽核紀錄中。`Service.Data` 產生給 ansible 的 inventory（inventory script 的格式，不是靜態檔案的格式，要以可執行的 script 提供）。
    - 稽核紀錄以 `Entry.Inventory` 記下所屬的 inventory，看得到 inventory 就看得到它的 host 與 group 的紀錄。
    - `parentSchema`（可以從 inventory 再走到組織）只給 host 與 group 使用，其他資源指向 inventory 的關聯只能有摘要的欄位。
- `internal/query/`：列表查詢參數（ADR 0022）。資源以 `Schema` 宣告可以篩選、排序、搜尋的欄位（白名單），SQL 片段中 `{t}` 是資料表別名、`{r}` 是關聯資源的別名；`Parse` 解析查詢參數，`Select`／`Count` 組出 SQL 與參數。跨關聯的條件各自是一個 `EXISTS`（`Relation.Embedded` 例外，見下文與 ADR 0034）。`Private` 欄位（密碼等）不可篩選或排序。`Relation.Embedded` 是目前資料列中當作關聯資源的幾組欄位（稽核紀錄的物件與關聯物件），條件直接比較這些欄位，可以使用索引；只有一組且沒有 `Where` 時欄位可以有 `Column`，與外鍵一樣可以排序（稽核紀錄的操作者，ADR 0035）。列表先算好總數（`Query.SetCount`），不超過 `Schema.FilterFirst` 時先在 materialized CTE 中篩選再排序，避免 planner 高估筆數時依排序的索引掃描整個資料表（ADR 0034）。設定錯誤由 `Schema.Check` 在 `resource.Register` 時檢查。互相關聯的 `Schema` 先以 `new(query.Schema)` 宣告、在 `init` 中填入內容，避免初始化循環。程式中要加條件時用 `Schema.Eq`、`query.And`／`Or`／`Not`／`SQL`。
- `internal/store/`：`Open` 建立 pgxpool 連線池；`List`／`Count` 執行 `query.Query`（資料列以 `db` tag 對應到 struct，正規表示式錯誤轉成 `*query.Error`）；`Migrate`／`CheckMigrations` 以 goose 處理 `migrations/` 內 embed 的 SQL 檔，並以 advisory lock 避免多個行程同時執行。不可在 log 或錯誤中輸出連線字串。`Open` 讓 timestamptz 一律讀成 UTC（pgx 預設是 `time.Local`），session 的 `timezone` 也預設為 UTC（時間轉成文字的篩選與輸出一致），API 輸出的時間因此以 `Z` 結尾，同 AWX（#75，`internal/api/tztest` 以非 UTC 的 `time.Local` 確認）；連線池要經過 `Open` 建立。
  - 固定查詢寫在 `internal/store/queries/*.sql`，由 sqlc 產生到 `internal/store/db`（package `db`，設定在 `sqlc.yaml`）。產生的程式碼要 commit，不可手動修改。
  - 新增 migration 時檔名依序編號（`00002_...sql`），已合併的 migration 不再修改。
- `internal/bus/`：`LISTEN`／`NOTIFY` 與負責者選舉（ADR 0042），都使用連線池之外的專用連線（`store.Connect`）。
  - `Publish(ctx, tx, channel, payload)` 在交易中呼叫，commit 之後才送出。payload 只放識別資料（最多 7999 位元組），內容從資料庫讀取；大量寫入時一批只通知一次。
  - 訂閱要在 `Bus.Run` 之前以 `Subscribe` 宣告。`Subscription.Next` 收到 `Resync` 時表示可能遺漏訊息，要從資料庫重新讀取；另外以定期檢查作為後備。`Bus` 只在 worker 有設定 mesh 時啟動，新增 `api` 角色的訂閱者時要另外啟動。
  - `Leader.Run` 成為負責者時執行傳入的函式，失去身分時取消它的 ctx。可能短暫有兩個負責者，寫入要以資料列的鎖與狀態條件保護。
- `internal/worker/`：worker 行程的登記與心跳（`workers` 表，一筆是一個行程，不是節點名稱）。`Worker.Session` 是登記期間的工作（`jobcontrol.Controller.Session`），被判定失聯時取消並以新的 id 重新登記；`Reaper.OnLost` 在刪除登記的交易中處理失聯的 worker 控制中的工作。判定之前先寫入 `worker_checks` 確認資料庫可以寫入；寫入失敗或資料庫的時間跳動後，重新等 60 秒才判定。時間一律以資料庫的時鐘計算。
- `internal/scheduler/`：排程（ADR 0047），由負責者執行，在一個交易中把 `pending` 的工作指派到執行節點與 worker。某個工作可以使用哪些節點由 `Scheduler.Nodes` 決定（之後的 instance group）。相依的工作還沒結束的不指派，相依的工作沒有成功的標為失敗；同一個 project 的 update 依序執行（ADR 0052）。
- `internal/jobcontrol/`：worker 執行指派給它的工作（ADR 0047）。新增一種工作時實作 `Handler`，在 `cmd/playcue/worker.go` 加入；注入的機密要放在 `Prepared.Secrets`，寫入資料庫前才會遮蔽（遮蔽前要先經過 `job.Clean`，否則夾著 NUL 的機密會還原）；`Prepared.Hosts` 是 inventory 的 host，事件與結果才能關聯到它們。不必送到執行節點就完成的工作設定 `Prepared.Local`；`Prepared.Artifacts` 接收執行端送回的檔案（內容不可信任）；`Prepared.Save` 與工作的狀態在同一個交易中寫入成果，可能因為重試而呼叫多次。`Prepare` 的 `log` 寫成工作的事件，內容不可包含機密。事件由 `eventWriter` 分批寫入，寫完才結束工作。`Sweeper` 清除失效的 worker 留在執行節點上的工作（ADR 0048）。worker 目前連得到的執行節點（`receptor.Node.Watch` 以 ping 判斷）登記在 `workers.execution_nodes`，排程只指派到這些節點。
- `internal/projectupdate/`：執行 project update 的 `jobcontrol.Handler`（ADR 0052）。worker 取得原始碼，相同的快照已存在（沒有設定 `scm_delete_on_update` 時）或沒有 `requirements.yml` 時直接完成；需要安裝時把原始碼與內建的 `install.yml` 送到 execution environment，送回的 collection 與 role 和原始碼合併成快照。送回的封存檔不可信任，解開時以 `os.Root` 與大小、檔案數的上限限制。project 的 SSH 私鑰會送到 execution environment，HTTPS 的帳號密碼不送。execution environment 使用 update 啟動當時的設定。能修改 execution environment，或以 `change_organization` 更換組織預設的人，可以取得使用它的 project 的私鑰；這是已接受的風險，更換組織的預設時不檢查 credential 的使用權限。
- `internal/jobrun/`：執行 job（`Handler`，ADR 0053）與 ad hoc command（`AdHoc`，ADR 0055，共用 `Handler` 的方法）的 `jobcontrol.Handler`，把 job 轉成 ansible-runner 的 private data dir 與參數，對照 AWX 的 `RunJob`。使用者提供的值以 `--name=value` 傳遞，不可以成為獨立的參數；啟動時提供的變數標為 `!unsafe`，檢查 Jinja2 時只看開頭的分隔字元，不要比對完整的運算式。ad hoc command 的對象固定是 `all`，以 `--limit` 選擇 host，不可以把 `limit` 當作 host pattern：inventory 中沒有 `localhost` 時，ansible 會在 execution environment 中執行。
- `internal/overlay/`：組合要送到執行節點或存成快照的目錄（`overlay.FS`），不必複製檔案。
- `internal/secret/`：機密欄位的加密（ADR 0043）。`Keyring.Encrypt`／`Decrypt` 以 `Ref`（物件類型、id、欄位）綁定密文，所以要先有物件的 id 才能加密，並在寫入密文的交易中呼叫 `Encrypt`（在鎖住存放密文的資料列之前；金鑰已沒有登記時失敗），複製物件時要解密後重新加密。API 輸出機密欄位一律是 `secret.Placeholder`（`$encrypted$`），寫入這個值表示不變。明文與金鑰不可記錄，也不可放進錯誤訊息。
- `internal/snapshot/`：project 快照（ADR 0007、0046）。`Store` 是共用的儲存（`Postgres`：gzip 壓縮的 tar 存成 large object，刪除資料列時由 trigger 一併刪除），`Cache` 是每個副本在本機磁碟的讀取快取。`Cache.Open` 回傳的 `Dir` 用完要 `Close`，內容只能經由 `Dir.FS()` 讀取：快照中的 symlink 來自使用者的 repo，以 `os.DirFS` 或路徑開啟會讀到控制平面的檔案。舊的快照由負責者刪除（設定 `PROJECT_SNAPSHOT_RETENTION`），project 目前使用的一律保留。要取代既有的快照時先以 `Stage` 儲存，在寫入結果的交易中以 `Activate` 啟用。
- `internal/tempdir/`：以檔案鎖標示使用中的暫存目錄，行程異常結束留下的由之後的 `New` 刪除。需要暫存檔時使用它，不要直接使用 `os.MkdirTemp`。
- `internal/settings/`：執行期設定的註冊表（`Registry`／`Definition`）與存取（`Store`），值以 JSONB 存在 `settings` 表，只存修改過的值。啟動設定不在這裡（見套件文件）。內建設定在 `builtin.go` 的 `NewDefaultRegistry`；`ReadOnly` 的設定（例如 migration 產生的 `INSTALL_UUID`）不能由 `Set`／`Reset` 修改，但會讀取資料庫中的值。`Object` 設定的內容以 `Definition.Check` 檢查（讀寫都會檢查，要接受之後的版本加入的內容）；只在寫入時的檢查用 `CheckSet`。`NoFallback` 的設定在資料庫的值不合格時 `Get` 回傳錯誤，不改用預設值（給預設值最寬鬆的安全設定）。`Encrypted` 的設定加密後存放，只能是字串；`Get` 回傳明文，`List` 只回傳 `$encrypted$`，`Set` 收到 `$encrypted$` 時不修改。寫入以 `Update`、`Clear` 在呼叫端的交易中執行並記錄（`Set`、`Reset` 是操作者為系統的版本），與目前的值相同時不寫入；值不合格的訊息會原樣顯示給使用者，格式沿用 DRF。
- `internal/runner/`：ansible-runner 串流協定（ADR 0006）。`Transmit(w, Job{Kwargs, PrivateDataDir fs.FS})` 對應 `ansible-runner transmit`；`Process(r, Handler)` 解析 worker 的輸出（status、event、artifacts、eof），結束碼取自 artifacts 的 `rc`。worker 回報的失敗是 `Result.Status`，不是 error。starting status 的 `Env` 含有注入的憑證，不可記錄、存檔前要遮蔽；錯誤訊息也不可附上 worker 輸出的原文。`testdata/*.stream` 是上游 worker 實際的輸出，產生方式見 `testdata/README.md`。
- `internal/executor/`：執行器介面（ADR 0005）。`Executor.Submit(ctx, id, runner.Job)`（id 以 `NewID` 產生，送出前先登記在 `work_units`，ADR 0048）回傳 `Work`：`Results`（worker 的原始輸出，每次從頭讀，交給 `runner.Process`）、`Status`（搬運的狀態，不是 job 結果）、`Cancel`、`Release`。同時執行數由 scheduler 控制。
  - `receptor/`：內嵌 receptor 套件的執行器（ADR 0021）。`Start(ctx, Config)` 建立 mesh 節點（同一個行程同時只能有一個；ctx 是 worker 的生命週期），`Node.Executor(Target)` 回傳送到某個執行節點的執行器。
    - 送出一律使用 work TLS 與簽章，不提供關閉的設定。`Submit` 等到執行節點收下工作才回傳（`Target.SubmitTimeout`，預設 5 分鐘），失敗時 release。不設定 unit 的 ttl（receptor v1.6.11 有 ttl 時與 Release 有 data race）。
    - `Release` 等本機的 unit 目錄（含 stdin）刪除；執行節點拒絕 release（例如 unit 已不存在）時改用 force release，一定刪除本機目錄。`Node.Close` 等待進行中的 Release；Close 開始後，Submit、Results、Release 等回傳 `ErrClosed`。
    - `Node.Done`／`Err` 回報 mesh 節點停止；節點自行停止（例如 node ID 重複）時是 `ErrNodeStopped`，各方法立即回傳這個錯誤，不等逾時。
    - Close 不等 receptor 的背景 goroutine 全部結束，Close 之後再 Start 只用於測試。
    - receptor 的 log hook 是全域的，只註冊一次，以 atomic 指標切換 logger；`Config.Logger` 為 nil 時不輸出（不用 `slog.Default()`）。
    - 只有這個套件可以 import receptor 的套件，由 `.golangci.yml` 的 depguard 規則檢查。
  - `executortest/`：在本機執行 `ansible-runner worker` 的 `Local`，只用於測試，不可接到 serve（ADR 0004）。worker 的 stdout／stderr 寫到檔案（不用 pipe，避免被繼承 fd 的子行程拖住 `Wait`），並自成 process group，Release 與取消逾時時結束整個 group。單元測試以測試執行檔本身當假的 worker（`TestMain` 加上 `PLAYCUE_FAKE_WORKER`）。
- `test/compat/collections/`：collection 相容測試的 playbook（見「建置與測試」），不是 Go 套件。
- `test/poc/receptor/`：內嵌 receptor 套件的 PoC（ADR 0021），是獨立的 Go module（有自己的 `go.mod`，以 `replace` 引用本 repo），不在 `./...`、lint 與 CI 內。執行方式見該目錄的 README。正式的執行器是 `internal/executor/receptor`。
- `deploy/container/Containerfile`：多階段建置，最終映像檔是 `scratch`，只有執行檔、CA 憑證與可寫的 `/tmp`（runner 的暫存檔用），以 UID 65532 執行。
  - 版本以 `-ldflags "-X main.version=..."` 注入，未注入時取 VCS revision。
- `deploy/compose/`：最小部署範例（PostgreSQL、migrate、playcue、執行節點 `exec`）。執行節點是社群 receptor 映像檔加上 podman，以 rootless podman 執行 EE，需要 privileged。`gen-certs.sh` 產生 mesh 的憑證與簽章金鑰到 `certs/`（不 commit）。說明見該目錄的 README。
- `internal/`：依 `docs/design/scope.md`「Repository 結構」配置。`core/` 依領域分套件，`api/` 負責 API 表示。除了 `store/`、`settings/`、`query/`、`api/`、`auth/`、`audit/`、`runner/`、`executor/`、`bus/`、`worker/`、`secret/`、`core/identity/`、`core/rbac/`、`core/credential/`、`core/executionenv/`、`core/inventory/`、`core/project/`、`core/job/`、`core/jobtemplate/`、`core/adhoc/`、`scheduler/`、`jobcontrol/`、`jobrun/`、`overlay/`、`projectupdate/`、`snapshot/`、`tempdir/`、`api/gateway/`、`api/controller/`、`api/identityapi/`、`api/rbacapi/`、`api/tokenapi/`、`api/settingsapi/` 與 `api/activityapi/`，多數套件目前只有 `doc.go`。

## 設計文件與 ADR

- `docs/design/scope.md`：目前的整體範圍與方向。
- `docs/design/adr/`：架構決策紀錄。重要的設計選擇（技術選型、相容範圍、與 AWX 不同的做法）在實作前先寫 ADR，以 MR 合併；格式見 `template.md`，新增時更新 `README.md` 的索引。
- 已採用的 ADR 不改寫內容；決策改變時新增 ADR，並把舊的狀態改為「已取代」。
- 實作與 ADR 或 scope.md 衝突時，先提出討論，不要自行偏離。

## 本 repo 是公開的

本 repo（GitLab `cowork/playcue`）會 push mirror 到公開的 GitHub `elleryq/playcue`。所有內容（程式碼、文件、commit 訊息、issue 引用）都必須可以公開：

- 只能引用公開的上游專案（AWX、django-ansible-base、receptor、ansible-runner 等）與 Red Hat 公開文件。
- 不可連到研究 repo（`cowork/playcue-research`，private），也不可提及從 AAP 安裝包或其映像檔讀取的內容。
- 不可複製未開源程式碼（例如 AAP 的 platform gateway）；只能依公開文件與 API 行為設計。
- 不可加入 Red Hat 重新打包的 collection 或映像檔；測試與範例使用社群 EE（例如 `quay.io/ansible/awx-ee`）與 Galaxy 上的 collection。
- 引用 Apache-2.0 的上游程式碼時，保留著作權聲明並更新 `NOTICE`。

## 工作流程

- 專案在自架 GitLab（`ellery.no-ip.info`），用 `glab` 操作。`glab` 的預設 output format 不支援 `json`，需要 JSON 時改用 `glab api`。
- 每項工作都要先開 GitLab issue，在分支上工作（分支名稱：`<issue 編號>-<簡短描述>`），再建立 merge request，描述中用 `Closes #N` 連結 issue。不直接 commit 或 push 到 `main`。
- GitHub 只是唯讀鏡像，issue 與 MR 一律在 GitLab 進行。
- Go module 路徑：`github.com/elleryq/playcue`。
