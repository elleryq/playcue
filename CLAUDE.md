# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## 語言

與使用者溝通、撰寫文件時一律使用正體中文（台灣用語）。

## 專案

**Playcue** 是以 Go 實作、與 AWX API 相容的輕量 Ansible 自動化控制平台。設計方向與範圍見 `docs/design/`。

目前尚無 Go module、原始碼、建置系統、測試或 CI。新增這些內容時，請同步更新本檔，寫入實際的建置／lint／測試指令（含如何執行單一測試）以及實際的套件結構。

開發機器已安裝 Go 1.26，但 `go` 不在 PATH 上，請使用完整路徑 `/usr/lib/go-1.26/bin/go`，或先執行 `export PATH=/usr/lib/go-1.26/bin:$PATH`。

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
