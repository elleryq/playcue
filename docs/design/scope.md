# 實作範圍與方向

本文記錄 Playcue 的實作方向與範圍。個別設計決策的背景、考慮過的選項與取捨，另以 ADR 記錄在 [`adr/`](adr/README.md)。

## 出發點

- 原版 AAP 部署太重，維運複雜度高。
- 目標是企業級部署。
- API 相容，可以直接使用現成的 execution environment（含社群版）與 `ansible-runner`。
- collection 只要取得到就能用，不依賴特定來源。

## 為什麼原版很重

Ansible Automation Platform（AAP）2.x 由平台閘道、automation controller、Event-Driven Ansible、automation hub 等獨立服務組成（見 Red Hat 公開的 AAP 文件）。大部分部署複雜度來自「把多個獨立服務接成一個平台」，而不是 Ansible 本身：

| 複雜度來源 | 為什麼存在 | 本專案 |
| --- | --- | --- |
| 平台閘道（Envoy 代理）統一驗證後把身分傳給各服務，各服務再以 django-ansible-base 的 resource registry 同步使用者與組織 | 多個獨立服務要共用登入與 RBAC | 單一服務，不需要 |
| 每個服務各自的 nginx + uwsgi／gunicorn + daphne + supervisord | Python 的部署方式 | Go 單一行程處理 HTTP 與 websocket |
| Redis | AWX 的事件佇列、websocket 廣播、快取 | 以 PostgreSQL 取代 |
| 多個 PostgreSQL 資料庫 | 每個服務各一個 | 一個 |
| Pulp（hub） | 通用內容平台 | 不實作，使用現成工具 |

## 整體方向

**單一執行檔，以 controller 為核心，只依賴 PostgreSQL。**

- 一個執行檔加一個 PostgreSQL 就能運作。以角色參數切換行為（例如 API、背景工作、執行節點），企業部署時以多副本做水平擴展與高可用。
- 驗證、RBAC、組織、團隊內建，不需要獨立的 gateway。
- 實作 controller API 與 gateway API 的相容層，讓現有的 `ansible.controller`、`ansible.platform` collection 與 `awx` CLI 可以直接使用。
- execution environment 從任何 OCI registry 取得；collection 從 Galaxy、私有 Galaxy 或 git 取得。
- EDA 在範圍內，但等 controller 穩定後再做。

```mermaid
flowchart LR
    client([ansible.controller / ansible.platform<br/>awx CLI / API client])
    ext([LDAP / OIDC])
    reg([OCI registry<br/>Quay、Harbor、GitLab…])
    galaxy([Galaxy / 私有 Galaxy / git])

    subgraph app[單一執行檔（多副本）]
        api[HTTP API + websocket<br/>controller API / gateway API 相容層]
        auth[驗證與 RBAC<br/>local / LDAP / OIDC]
        sched[排程與背景工作]
        exec[執行層]
        eda[EDA<br/>（後續階段）]
    end

    pg[(PostgreSQL)]
    nodes[[執行節點<br/>ansible-runner + EE]]

    client --> api
    api --> auth
    auth --> ext
    api --> pg
    sched --> pg
    exec --> nodes
    nodes --> reg
    nodes --> galaxy
    eda -.-> pg
```

圖中只表示大致分工；執行層與行程角色的細節見下文「執行層」與「行程角色」。

見 [ADR 0002](adr/0002-single-binary-postgresql-only.md)。

## 範圍

### 包含

| 項目 | 說明 |
| --- | --- |
| controller API | `/api/v2/`，同時接受 `/api/controller/v2/`；目標是 `ansible.controller` collection 與 `awx` CLI 可直接使用 |
| ad hoc command | 與 job 一起在第一批執行功能中提供 |
| gateway API（部分） | 見下節 |
| 外部驗證 | LDAP、OIDC |
| 高可用 | 多副本，任一副本失效不影響服務 |
| 稽核 | 變更紀錄（相當於 controller 的 activity stream） |
| 多組織隔離 | 以組織為單位隔離資源與權限 |
| EDA | controller 穩定後的階段 |
| 部署 | 容器映像檔；可用 docker／podman 直接啟動，也可部署到 Kubernetes |

### 不包含

- automation hub（Pulp、collection 審核與發佈、容器 registry）。
- 與現有 AWX／AAP 並存，或從 AWX 資料庫匯入資料。
- 第一階段的 UI。
- Lightspeed、MCP server、metrics service。
- Red Hat 重新打包的 collection 與映像檔：不放進 repository，測試與範例一律使用社群 EE（例如 `quay.io/ansible/awx-ee`）與 Galaxy 上的 collection。

## gateway API 相容範圍

前綴 `/api/gateway/v1/`（資源定義依 Red Hat 公開的 AAP API 文件）。見 [ADR 0003](adr/0003-api-compatibility-scope.md)。單一執行檔中沒有 Envoy 與多個後端服務，路由與服務間通訊相關的資源沒有意義。

| 類別 | 資源 | 決定 |
| --- | --- | --- |
| 身分 | `users`、`organizations`、`teams`、`me`、`session`、`logout` | 做 |
| 驗證 | `authenticators`（local、LDAP、OIDC）、`authenticator_maps`、`authenticator_users` | 做 |
| 驗證 | `tokens`（personal access token，含 scope） | 做 |
| RBAC | `role_definitions`、`role_user_assignments`、`role_team_assignments`、`role_user_access`、`role_team_access` | 做 |
| 平台 | `settings`、`ping`、`status` | 做 |
| 驗證 | `applications`（OAuth2 application）、`/o/` OIDC provider 端點 | 之後再加 |
| 平台 | `feature_flags` | 之後再加 |
| 路由 | `http_ports`、`service_types`、`service_clusters`、`service_nodes`、`services`、`routes`、`ui_plugin_routes`、`ca_certificates`、`service_keys` | 不做 |
| 給服務用 | `jwt_key`、`jwt_claims`、`service-index` | 不做 |

身分與 RBAC 資源同時出現在 gateway API 與 controller API（例如 `/api/gateway/v1/users/` 與 `/api/v2/users/`），兩者是同一份資料的兩種表示。

### 為之後加入 OAuth2 與 feature flags 預留

這兩項之後再加不需要改架構，但現在的設計要先預留：

- **驗證採可串接的驗證器**：每種憑證（session、Basic、personal access token）各是一個驗證器，依序嘗試。之後加入 OAuth2 bearer token 只是多一個驗證器。
- **token 的資料模型一開始就包含 `scope` 與可為空的 `application` 欄位**：原版的 personal access token 本來就是沒有 application 的 OAuth2 token，scope 為 `read`／`write`。照這個模型做，之後加入 OAuth2 application 不需要搬移資料。
- **權限檢查要考慮 token scope**：例如 `read` scope 的 token 不能執行寫入操作。
- **OIDC provider 是獨立的一組端點**（authorize、token、userinfo、`.well-known`、JWKS），需要自己的簽章金鑰，不影響其他部分。
- **設定採有型別的註冊表**：每個設定項有名稱、型別、預設值與分類。feature flag 可以視為一種布林設定，之後加入只需要新的分類與 API。

## 規模與企業需求

| 項目 | 目標 |
| --- | --- |
| 受管主機數 | 最多 500 台 |
| 高可用 | 多副本；PostgreSQL 的高可用由外部處理（例如 Kubernetes operator 或雲端託管資料庫） |
| 外部驗證 | LDAP、OIDC |
| 稽核 | 所有資源變更都有紀錄 |
| 多組織隔離 | 資源歸屬於組織，權限以組織為邊界 |

500 台受管主機的規模下，以 PostgreSQL 處理背景工作協調、job event 寫入與 websocket 廣播是足夠的，不需要 Redis 或其他訊息佇列。上游的 AWX 已改用以 PostgreSQL `LISTEN`／`NOTIFY` 為 broker 的 dispatcherd，Pulp 的背景工作也以 PostgreSQL 協調，都是可參考的做法。

## 授權

本專案採用 Apache-2.0，見 [ADR 0012](adr/0012-license-apache-2.md)。

- AWX、django-ansible-base、receptor、ansible-runner、ansible-ui 都是 Apache-2.0，可以引用或移植，需保留著作權聲明，並在 `NOTICE` 註明來源。
- Pulp、galaxy_ng 為 GPL 系授權；本專案不實作 hub，不受影響。
- ansible-core 為 GPL-3.0，但只在 execution environment 容器內以獨立程式執行，不會連結進本專案。
- AAP 的平台閘道（platform gateway）沒有開源版本，**只能依公開文件與 API 行為設計，不可複製其程式碼**。
- Ansible、AWX、Red Hat 是商標；專案名稱與文件避免讓人誤以為是 Red Hat 官方產品。

## 執行層

### 控制平面不執行 EE

原版的控制節點會在本機執行 EE（project update，以及 hybrid 節點上的 job），因此需要容器執行環境。本專案的控制平面本身以容器部署，若要在其中執行 EE，就必須掛載主機的 docker／podman socket，或在容器內再執行 podman，兩者都需要提高權限，也不適用於 Kubernetes。

因此：**控制平面不執行任何 EE**，所有 EE 都交給執行節點或 Kubernetes pod。控制平面維持純 Go、無狀態的容器，便於多副本與部署到 Kubernetes。代價是至少需要一個執行節點，或部署在 Kubernetes 上。見 [ADR 0004](adr/0004-control-plane-runs-no-ee.md)。

### 執行器

內部以統一的「執行器」介面送出工作，第一階段有兩種實作（見 [ADR 0005](adr/0005-executors-receptor-and-kubernetes.md)）：

| 執行器 | 用途 | 做法 |
| --- | --- | --- |
| receptor mesh | VM、docker／podman 部署，以及跨網段的遠端執行節點 | 引入 `github.com/ansible/receptor` 的 Go 套件，控制平面本身就是 mesh 上的一個節點；支援 hop、mTLS、工作簽章、斷線後續讀結果。執行節點可直接使用社群的 receptor 映像檔，由節點上的 podman 執行 EE |
| Kubernetes | 部署在 Kubernetes 上時 | 每個 job 以 EE 映像檔建立一個 pod，執行完刪除（相當於原版的 container group）；以 client-go 直接呼叫 Kubernetes API，不經過 receptor；不需要特權容器 |

```mermaid
flowchart LR
    subgraph cp[控制平面（純 Go 容器，多副本）]
        sched[排程]
        exe{{執行器介面}}
        rx[receptor mesh 執行器<br/>（內嵌 receptor 套件）]
        kx[Kubernetes 執行器<br/>（client-go）]
        tp[transmit / process<br/>（Go 實作）]
    end

    subgraph vm[執行節點（VM / 容器）]
        rn[receptor] --> rw[ansible-runner worker] --> ee1[[EE（podman）]]
    end
    hop[hop 節點<br/>receptor]
    subgraph k8s[Kubernetes]
        pod[[EE pod<br/>ansible-runner worker]]
    end

    sched --> exe
    exe --> rx
    exe --> kx
    rx --> tp
    kx --> tp
    rx <-- "mTLS mesh" --> hop
    hop <-- "mTLS mesh" --> rn
    rx <-- "mTLS mesh" --> rn
    kx -- "建立 pod、串流 stdin/stdout" --> pod
```

PoC（`test/poc/receptor/`）已驗證內嵌 receptor 套件可行：經由 hop、mTLS、工作簽章送出，執行中斷線與控制平面重新啟動後都能接續讀取結果。因此採用內嵌（見 [ADR 0021](adr/0021-embed-receptor.md)）。

代價是相依套件與執行檔大小：client-go 之外，還會帶進 quic-go、viper 等 23 個 module，執行檔多約 14.5 MB。receptor 的套件只在 `internal/executor/receptor` 中使用。若之後 receptor 的 Go API 變動頻繁，或出現無法解決的版本衝突，就改為在同一個映像檔中另外執行 receptor，透過 control socket 送出工作（AWX 的做法）。兩者對外的協定相同，執行器介面不需改變。

### ansible-runner 的 transmit／process 以 Go 實作

控制平面以 Go 實作 ansible-runner 串流協定的送出端（transmit）與結果解析端（process），因此不需要 Python。執行節點與 Kubernetes pod 中仍是原版的 `ansible-runner worker`，EE 不需要任何修改。見 [ADR 0006](adr/0006-runner-streaming-in-go.md)。

依上游 ansible-runner 的實作（`ansible_runner/streaming.py`、`ansible_runner/utils/streaming.py`），格式如下：

| 方向 | 內容 |
| --- | --- |
| 送出 | `{"kwargs": {…}}`，接著 `{"zipfile": <位元組數>}` 與 base64 編碼的 zip（private data dir），最後 `{"eof": true}`，每項一行 |
| 回傳 | 逐行的 status（`{"status": …}`）、event（含 `counter`、`uuid`、`stdout` 等）、artifacts（`{"zipfile": …}` 加 base64 zip），最後 `{"eof": true}` |

主要工作量不在串流格式，而在 `kwargs` 與 private data dir 的內容：inventory、extra vars、憑證注入、環境變數、`ansible-playbook` 參數（AWX 在 `awx/main/tasks/jobs.py` 的 `build_args`、`build_env` 等）。執行節點上的 ansible-runner 版本以 `ansible-runner worker --worker-info` 檢查。

### Project 同步

分成兩步，控制平面都不需要執行容器（見 [ADR 0007](adr/0007-project-sync-and-snapshots.md)）：

1. **原始碼**：由 Go 直接執行 git checkout，依 revision 快取。
2. **相依內容**：`requirements.yml` 中的 collection 與 role，以一個工作的形式送到執行節點（或 Kubernetes pod）的 EE 中，用 `ansible-galaxy` 安裝，結果快取。

job 執行時，transmit 把原始碼與已安裝的相依內容一起打包送出，執行節點不需要事先同步 project，也不需要連到 Galaxy。

#### Project 快照與存放

同步的結果是一份**不可變的 project 快照**：某個 revision 的原始碼，加上 `requirements.yml` 已安裝的 collection 與 role。快照以「project + commit SHA + requirements 內容雜湊」為鍵，只在 project 同步時產生一次。同一個 revision 的所有 job 使用完全相同的內容，不會因為各副本各自安裝而得到不同版本的 collection。

負責某個 job 的可能是任一個控制平面副本，因此快照放在共用的**快照儲存**中，透過介面存取：

| 後端 | 用途 |
| --- | --- |
| PostgreSQL（預設） | 壓縮後以 large object 存入；不增加外部相依，備份與高可用跟著資料庫 |
| S3 相容物件儲存（可選） | 快照數量多或體積大時使用，例如 MinIO、Ceph、雲端物件儲存 |

每個副本在本機磁碟另有一層讀取快取（Kubernetes 上用 emptyDir）。舊快照依保留策略清理，例如每個 project 只保留最近幾個 revision。

不採用的選項：共用檔案系統（企業的 Kubernetes 不一定提供 RWX volume，NFS 本身是維運負擔）；各副本自行重建（未固定版本的 collection 可能在各副本裝出不同版本）。

與原版的差異：原版以 `project_update.yml` playbook 完成整個同步流程，本專案改為 Go 處理 git，因此依賴該 playbook 行為的部分（例如自訂的同步流程）不會相同。

### 並行

同時執行的 job 數可以調整，預設 10。

## 行程角色

單一執行檔以參數決定執行哪些職責，分成三種角色（見 [ADR 0008](adr/0008-process-roles.md)）：

| 角色 | 職責 |
| --- | --- |
| `api` | HTTP API（controller API、gateway API 相容層）與 websocket |
| `worker` | 排程（依 schedule 建立 job、相依處理、指派節點）、job 控制（transmit／process、事件寫入）、receptor mesh 節點、定期維護（清理、健康檢查） |
| `all`（預設） | `api` 與 `worker` 的全部職責，給小型部署與開發使用 |

- `api` 與 `worker` 可以各自擴展副本數。
- 同一時間只能有一個在做的工作（例如排程），以 PostgreSQL advisory lock 從 `worker` 副本中選出負責者。
- 只有 `worker` 是 receptor mesh 節點，`api` 副本不參與 mesh。
- websocket 訊息透過 PostgreSQL `NOTIFY` 送到所有 `api` 副本。

**副本失效**：控制某個 job 的 `worker` 副本失效時，沿用原版的做法，把它控制中的 job 標為失敗。原因是工作由該副本的 receptor 節點送出，結果串流也綁在它身上，其他副本難以接手。接手執行中的 job 列為之後的改進。

```mermaid
flowchart LR
    lb([負載平衡器 / Kubernetes Service])
    subgraph apis[api 副本 xN]
        a1[api]
        a2[api]
    end
    subgraph workers[worker 副本 xM]
        w1[worker<br/>（排程負責者）]
        w2[worker]
    end
    pg[(PostgreSQL)]
    exec[[執行節點 / EE pod]]

    lb --> a1 & a2
    a1 & a2 --> pg
    w1 & w2 --> pg
    pg -. "NOTIFY：派送工作、websocket 訊息" .-> a1 & a2 & w1 & w2
    w1 & w2 --> exec
```

## RBAC

內部只有一套模型，採用 django-ansible-base 的 RBAC 設計（role definition + role assignment）。見 [ADR 0009](adr/0009-rbac-model.md)。

AWX 舊的角色 API 以**轉換層**提供：

- 資源的 `summary_fields.object_roles`（例如 `admin_role`、`execute_role`、`use_role`）與 `/roles/{id}/users/`、`/roles/{id}/teams/`，對應到新模型中「該物件上的對應角色」的指派。
- 需要維護舊角色名稱與新角色定義的對照表，並以新模型重現舊模型隱含的繼承關係（例如組織 admin 自動擁有組織下資源的 admin 權限）。
- `ansible.controller` collection 的 `role` 模組使用舊 API，因此轉換層是讓既有 playbook 可以直接使用的必要條件。
- 轉換層放在 controller API 相容的後期；先完成新 API。

AWX 同時保留兩套模型並在兩者之間同步（`awx/main/models/rbac.py`），本專案不採用這種做法。

## 專案名稱

**Playcue**：play 對應 Ansible 的 play／playbook；cue 是劇場中「下達開始動作的訊號」，對應控制平面的排程、派送與觸發；cue 與 queue 同音，也暗示工作佇列。

名稱避開 Ansible、AWX、Tower、Red Hat 等商標，也不以實作語言命名。見 [ADR 0010](adr/0010-project-name.md)。與 Ansible 的關係以說明文字表達，例如「an AWX API–compatible automation controller for Ansible」。

## Repository 結構

見 [ADR 0011](adr/0011-repository-layout.md)。

- **單一 Go module**，路徑為 `github.com/elleryq/playcue`。只有一個執行檔，改動可以一次提交，版本管理也單純。
- 程式全部放在 `internal/`，不承諾對外的 Go API，不設 `pkg/`。

```
playcue/
├── cmd/playcue/            # 唯一的 main：serve（--role api|worker|all）、migrate、version 等子指令
├── internal/
│   ├── core/               # 領域模型與商業邏輯，不依賴 API 的形狀
│   │   ├── identity/       #   使用者、組織、團隊
│   │   ├── inventory/      #   inventory、host、group、inventory source
│   │   ├── project/        #   project、git checkout、快照產生
│   │   ├── credential/     #   credential、credential type、注入邏輯
│   │   ├── template/       #   job template、workflow、schedule、survey
│   │   └── job/            #   job、狀態轉換、事件
│   ├── api/                # HTTP 層：把 core 轉成相容的 API 表示
│   │   ├── controller/     #   /api/v2/（也接受 /api/controller/v2/）
│   │   ├── endpoint/       #   endpoint 註冊（Allow、OPTIONS、405）
│   │   ├── resource/       #   列表、詳細頁、CRUD 與關聯子端點的共用 HTTP 層
│   │   ├── render/         #   DRF 相容的 JSON 回應與錯誤格式
│   │   ├── gateway/        #   /api/gateway/v1/
│   │   └── ws/             #   websocket
│   ├── auth/               # 可串接的驗證器：session、Basic、token；LDAP、OIDC
│   ├── rbac/               # role definition、assignment、權限計算；之後的舊 /roles/ 轉換層
│   ├── scheduler/          # 相依處理、指派節點、workflow 推進、schedule
│   ├── runner/             # ansible-runner 的 transmit／process 協定
│   ├── executor/           # 執行器介面
│   │   ├── receptor/       #   內嵌 receptor 套件
│   │   └── kubernetes/     #   每個 job 一個 pod
│   ├── snapshot/           # 快照儲存：postgres、s3、本機快取
│   ├── query/              # 列表查詢參數（篩選、排序、搜尋）轉成 SQL
│   ├── store/              # PostgreSQL 存取、migrations、事件分割表
│   ├── bus/                # LISTEN／NOTIFY、advisory lock 選負責者
│   ├── worker/             # worker 行程的登記、心跳與失聯處理
│   ├── jobcontrol/         # 執行指派給 worker 的工作，清除殘留的工作
│   ├── audit/              # 稽核紀錄（activity stream）
│   ├── secret/             # 機密欄位的加密與金鑰
│   ├── settings/           # 有型別的設定註冊表
│   └── eda/                # 之後的階段
├── deploy/
│   ├── container/          # Containerfile
│   ├── compose/            # docker／podman compose 範例（含執行節點）
│   └── helm/playcue/       # Helm chart
├── docs/design/            # 設計文件
│   └── adr/                # ADR
├── test/                   # 整合與端對端測試（只用社群 EE 與 Galaxy 內容）
├── go.mod、Makefile、LICENSE、NOTICE、README.md、CLAUDE.md
```

- **`core` 與 `api` 分開**：API 的形狀（欄位名稱、`summary_fields`、`related` 連結、分頁格式）由 AWX 與 gateway 相容需求決定，不應綁住商業邏輯；同一份資料（例如使用者）也要同時以 controller API 與 gateway API 兩種形式呈現。
- **`core` 依領域分套件**，而不是依層次分成 models、services、handlers。

### 開發流程

開發在自架 GitLab 進行（issue 與 merge request），GitHub `elleryq/playcue` 是唯讀的公開鏡像。

## 技術選型

| 項目 | 選擇 | ADR |
| --- | --- | --- |
| PostgreSQL 存取 | pgx v5 + sqlc + 自寫的 filter 組裝 | [0013](adr/0013-postgresql-access.md) |
| 列表查詢參數 | 沿用 django-ansible-base 的 filter 語意；關聯條件以 `EXISTS` 組成 | [0022](adr/0022-list-query-and-resource-endpoints.md) |
| Migration | goose（embed 進執行檔，advisory lock）；`serve` 不自動執行 | [0014](adr/0014-migrations-goose.md)、[0020](adr/0020-serve-does-not-migrate.md) |
| HTTP router | 標準函式庫 `net/http.ServeMux` | [0015](adr/0015-http-router-stdlib.md) |
| 啟動設定 | 旗標 > `PLAYCUE_` 環境變數 > YAML 設定檔 > 預設值；機密支援 `_FILE` | [0016](adr/0016-startup-configuration.md) |
| CLI | kong | [0017](adr/0017-cli-kong.md) |
| Log | `log/slog` | [0018](adr/0018-logging-slog.md) |
| Lint | golangci-lint v2 | [0019](adr/0019-lint-golangci-lint.md) |
| receptor mesh | 內嵌 receptor 的 Go 套件 | [0021](adr/0021-embed-receptor.md) |
| 機密欄位加密 | AES-256-GCM；金鑰由啟動設定提供 | [0043](adr/0043-secret-encryption.md) |
| 負責者選舉與心跳 | 專用連線的 advisory lock；`workers` 資料表 | [0042](adr/0042-worker-leader-heartbeat-bus.md) |
| 密碼雜湊 | argon2id（PHC 字串），參數變強時於登入成功後重新雜湊 | [0023](adr/0023-password-hashing-argon2id.md) |

其他技術選擇在實作時遇到再以 ADR 決定。
