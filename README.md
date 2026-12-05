# Playcue

Playcue 是以 Go 實作的輕量 Ansible 自動化控制平台，目標是與 AWX 的 REST API 相容，讓現有的 `ansible.controller`、`ansible.platform` collection 與 `awx` CLI 可以直接使用，並沿用現成的 execution environment 與 `ansible-runner`。

> Playcue 是獨立的開源專案，與 Red Hat 或 Ansible 專案沒有隸屬關係。Ansible、AWX 與 Red Hat 是 Red Hat, Inc. 的商標。

## 設計方向

- **單一執行檔**：一個執行檔加一個 PostgreSQL 即可運作，以 `api`、`worker`、`all` 角色切換，多副本水平擴展與高可用。
- **只依賴 PostgreSQL**：背景工作、事件寫入、websocket 廣播都以 PostgreSQL 協調，不需要 Redis。
- **控制平面不執行 EE**：job 交給執行節點（透過 receptor mesh，支援 hop）或 Kubernetes pod 執行。
- **API 相容**：controller API（`/api/v2/`）與部分 gateway API（`/api/gateway/v1/`）。
- **容器部署**：可用 docker／podman 直接啟動，也可部署到 Kubernetes。

詳細的範圍與設計決策見 [`docs/design/`](docs/design/)。

## 目前狀態

專案處於設計階段，尚未有可用的程式碼。

## 參與方式

GitHub 上的 repository 是唯讀鏡像，開發在其他平台進行，**請勿在 GitHub 提出 pull request**。

## 授權

[Apache License 2.0](LICENSE)
