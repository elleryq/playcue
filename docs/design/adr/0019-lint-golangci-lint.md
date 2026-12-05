# 0019. Lint：golangci-lint

- 狀態：已採用
- 日期：2026-12-05

## 脈絡

CI 需要檢查格式與常見錯誤，本機也要能用相同的工具與規則執行。Playcue 會處理 credential 與外部連線（資料庫、receptor、Kubernetes、git），安全性檢查與 context 傳遞值得在 lint 階段就擋下。

規則需要在專案初期決定：程式碼還少時，開啟規則的成本最低；之後再開啟，就得一次修正大量既有程式碼。

## 考慮過的選項

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | 只用 `gofmt` 與 `go vet` | 沒有額外工具 | 檢查範圍小，沒有 errcheck、staticcheck、安全性檢查 |
| B | `gofmt`、`go vet` 加上個別安裝的 staticcheck、gosec 等 | 每個工具都是原版 | 要各自安裝與設定，版本難以一致 |
| C | [golangci-lint](https://golangci-lint.run/) v2，以單一設定檔管理 | 一個執行檔涵蓋格式與各種 linter；設定集中在 `.golangci.yml`；有官方映像檔可在 CI 使用 | 多一個需要固定版本的工具 |

## 決策

採用 C，設定在 `.golangci.yml`：

- 以 `standard` 為基礎（errcheck、govet、ineffassign、staticcheck、unused），另外開啟 bodyclose、errorlint、gocritic、gosec、misspell、modernize、noctx、nolintlint、unconvert、usestdlibvars。
- formatter 使用 gofmt 與 goimports，本專案的 import 分在獨立的一組。
- `//nolint` 必須指定 linter 並寫明理由。
- gosec 排除與 errcheck 重複的 G104；測試檔不跑 gosec。
- 版本固定，Makefile 的 `GOLANGCI_LINT_VERSION` 與 CI 映像檔的 tag 保持一致。

## 後果

- `make lint` 與 CI 的 lint job 使用相同的版本與設定。
- `make fmt` 改用 `golangci-lint fmt`，同時處理 gofmt 與 goimports。
- 升級 golangci-lint 時，要同時修改 Makefile 與 `.gitlab-ci.yml`，並處理新版本新增的問題。
- 規則需要調整時直接修改 `.golangci.yml`；要關閉整個 linter 或改變上述原則時，新增 ADR。
