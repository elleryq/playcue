# 0003. API 相容範圍：controller API 與部分 gateway API

- 狀態：已採用
- 日期：2026-12-05

## 脈絡

使用者已經有大量以 `ansible.controller`（社群版為 `awx.awx`）、`ansible.platform` collection 與 `awx` CLI 撰寫的自動化。API 相容可以讓這些既有資產直接使用。

AAP 2.5 之後，使用者、組織、團隊、驗證與 RBAC 由平台閘道的 API（`/api/gateway/v1/`）管理，controller 的 API 也移到 `/api/controller/v2/`。平台閘道中有一部分資源是用來設定 Envoy 路由與服務間通訊，在單一執行檔中沒有意義（見 [0002](0002-single-binary-postgresql-only.md)）。

## 考慮過的選項

| 選項 | 優點 | 缺點 |
| --- | --- | --- |
| 只相容 controller API | 範圍最小 | `ansible.platform` 與 AAP 2.5 之後的使用方式無法沿用 |
| controller API 加上 gateway API 中與身分、驗證、RBAC、平台設定相關的部分 | 兩套 collection 都能用 | 同一份資料要提供兩種表示 |
| 完整相容 gateway API | 相容性最高 | 路由與服務資源在單一執行檔中沒有意義 |

## 決策

相容 controller API 與部分 gateway API：

- controller API：`/api/v2/`，同時接受 `/api/controller/v2/`。目標是 `ansible.controller` collection 與 `awx` CLI 可直接使用。
- gateway API（`/api/gateway/v1/`）：

| 類別 | 資源 | 決定 |
| --- | --- | --- |
| 身分 | `users`、`organizations`、`teams`、`me`、`session`、`logout` | 做 |
| 驗證 | `authenticators`（local、LDAP、OIDC）、`authenticator_maps`、`authenticator_users`、`tokens` | 做 |
| RBAC | `role_definitions`、`role_user_assignments`、`role_team_assignments`、`role_user_access`、`role_team_access` | 做 |
| 平台 | `settings`、`ping`、`status` | 做 |
| 驗證 | `applications`（OAuth2 application）、`/o/` OIDC provider 端點 | 之後再加 |
| 平台 | `feature_flags` | 之後再加 |
| 路由 | `http_ports`、`service_types`、`service_clusters`、`service_nodes`、`services`、`routes`、`ui_plugin_routes`、`ca_certificates`、`service_keys` | 不做 |
| 給服務用 | `jwt_key`、`jwt_claims`、`service-index` | 不做 |

身分與 RBAC 資源同時出現在兩套 API（例如 `/api/gateway/v1/users/` 與 `/api/v2/users/`），是同一份資料的兩種表示。

為了讓「之後再加」的部分不需要改架構，現在先預留：

- 驗證採可串接的驗證器（session、Basic、personal access token 各一個），之後加入 OAuth2 bearer token 只是多一個驗證器。
- token 的資料模型一開始就包含 `scope`（`read`／`write`）與可為空的 `application` 欄位，權限檢查要考慮 scope。
- 設定採有型別的註冊表，feature flag 可視為一種布林設定。

## 後果

- 平台閘道沒有開源版本，gateway API 只能依 Red Hat 公開的 API 文件與實際 API 行為設計，不可複製其程式碼。
- 領域邏輯與 API 表示必須分開（見 [0011](0011-repository-layout.md)），才能讓同一份資料以兩種形式呈現。
- 相容性以實際執行 collection 模組與 `awx` CLI 的測試驗證。
