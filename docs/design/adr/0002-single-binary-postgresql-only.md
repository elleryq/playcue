# 0002. 單一執行檔、以 controller 為核心、只依賴 PostgreSQL

- 狀態：已採用
- 日期：2026-12-05

## 脈絡

Ansible Automation Platform 2.x 由平台閘道、automation controller、Event-Driven Ansible、automation hub 等獨立服務組成。部署與維運的複雜度大多來自「把多個服務接成一個平台」：

- 平台閘道以 Envoy 代理統一驗證，各服務再透過 django-ansible-base 的 resource registry 同步使用者與組織。
- 每個服務各自有 nginx、uwsgi／gunicorn、daphne、supervisord。
- controller 以 Redis 處理事件佇列與 websocket 廣播。
- 每個服務各用一個 PostgreSQL 資料庫；hub 以 Pulp 為基礎。

本專案的出發點：原版部署太重；目標是企業級部署（高可用、LDAP／OIDC、稽核、多組織隔離），規模為最多 500 台受管主機；API 相容，可直接使用現成的 execution environment（含社群版）與 `ansible-runner`。

## 考慮過的選項

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | 單一執行檔，以 controller 為核心；驗證、RBAC、組織、團隊內建；不實作 hub | 部署最簡單；範圍可控 | 沒有 hub 的 collection 審核與發佈流程 |
| B | 單一執行檔，一開始就涵蓋 controller、EDA、gateway、精簡的 Galaxy API | 功能完整 | 範圍約 A 的兩到三倍 |
| C | 保留多服務架構，各服務以 Go 重寫 | 與原版對應清楚 | 沒有解決部署太重的問題 |

外部相依方面，考慮過「PostgreSQL 加 NATS 或 Redis」與「只依賴 PostgreSQL」。

## 決策

採用 A，並把 EDA 納入範圍，但在 controller 穩定之後才做：

- 一個執行檔加一個 PostgreSQL 就能運作，以角色參數切換職責（見 [0008](0008-process-roles.md)），多副本做水平擴展與高可用。
- 只依賴 PostgreSQL：背景工作以 `LISTEN`／`NOTIFY` 與 advisory lock 協調，job event 批次寫入並依時間分割，websocket 廣播透過 `NOTIFY`。500 台受管主機的規模下這樣足夠；上游 AWX 已改用以 PostgreSQL 為 broker 的 dispatcherd，Pulp 的背景工作也以 PostgreSQL 協調。
- execution environment 從任何 OCI registry 取得；collection 從 Galaxy、私有 Galaxy 或 git 取得。

## 後果

- 不實作 automation hub（Pulp、collection 審核、容器 registry），改用現成工具。
- 不與現有 AWX／AAP 並存，也不從 AWX 資料庫匯入資料。
- 第一階段沒有 UI，以 API 為主。
- 以容器映像檔部署，可用 docker／podman 直接啟動，也可部署到 Kubernetes。
- PostgreSQL 的高可用由外部處理（Kubernetes operator 或雲端託管資料庫）。
- 若規模遠超 500 台受管主機，需要重新評估是否引入訊息佇列。
