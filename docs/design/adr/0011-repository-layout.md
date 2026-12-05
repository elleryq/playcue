# 0011. Repository 配置與 Go module 結構

- 狀態：已採用
- 日期：2026-12-05

## 脈絡

需要決定：

- 程式碼放在哪裡、如何公開、在哪裡協作。
- Go module 怎麼切、套件怎麼組織。

API 的形狀（欄位名稱、`summary_fields`、`related` 連結、分頁格式）由 AWX 與 gateway API 相容需求決定（見 [0003](0003-api-compatibility-scope.md)），而同一份資料（例如使用者）要同時以兩套 API 呈現。

## 考慮過的選項

協作方式：

| 選項 | 做法 | 缺點 |
| --- | --- | --- |
| A | 在自架 GitLab 開發（issue、merge request），push mirror 到 GitHub 公開 | GitHub 上的 issue 與 PR 不處理 |
| B | 直接在 GitHub 開發 | 與既有的 GitLab 工作流程分開 |

module 結構：

| 選項 | 優點 | 缺點 |
| --- | --- | --- |
| 單一 module | 只有一個執行檔，改動一次提交，版本管理單純 | — |
| 多個 module | 可以各自發版 | 對單一執行檔沒有好處，徒增版本管理 |

套件組織：依層次（models、services、handlers）或依領域。

## 決策

- 協作採用 A：GitLab 為主，GitHub `elleryq/playcue` 是唯讀的公開鏡像。
- 單一 Go module，路徑 `github.com/elleryq/playcue`。
- 程式全部放在 `internal/`，不承諾對外的 Go API，不設 `pkg/`。
- `core` 與 `api` 分開：`internal/core/` 放領域模型與商業邏輯，依領域分套件（identity、inventory、project、credential、template、job）；`internal/api/` 負責把 core 轉成相容的 API 表示（controller、gateway、websocket）。
- 部署檔放在 `deploy/`（Containerfile、compose 範例、Helm chart），整合與端對端測試放在 `test/`。

完整的目錄結構見 [`docs/design/scope.md`](../scope.md#repository-結構)。

## 後果

- API 相容需求不會綁住商業邏輯；同一份資料可以有多種表示。
- 所有內容都會公開：只能引用公開的上游專案與公開文件，不可加入未開源的程式碼或 Red Hat 重新打包的內容。
- 測試與範例只使用社群 EE（例如 `quay.io/ansible/awx-ee`）與 Galaxy 上的 collection。
