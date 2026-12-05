# 0007. Project 同步與不可變快照

- 狀態：已採用
- 日期：2026-12-05

## 脈絡

AWX 以 `project_update.yml` playbook 在 EE 中完成 project 同步：取得原始碼，並安裝 `requirements.yml` 中的 collection 與 role。本專案的控制平面不執行 EE（見 [0004](0004-control-plane-runs-no-ee.md)），而且負責某個 job 的可能是任一個控制平面副本，每個副本都要讀得到相同的 project 內容。

## 考慮過的選項

同步方式：

| 選項 | 做法 | 缺點 |
| --- | --- | --- |
| 3A | 照原版在控制平面的 EE 中執行 | 與 0004 衝突 |
| 3B | Go 直接執行 git checkout；`requirements.yml` 以工作形式送到執行節點的 EE 中安裝，結果快取 | 依賴原版 playbook 行為的自訂同步流程不會相同 |
| 3C | 每個 job 開始時才安裝相依內容 | 每個 job 變慢；執行節點必須能連到 Galaxy |

同步結果的存放位置：

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| C1 | PostgreSQL large object（壓縮後） | 不增加外部相依；備份與高可用跟著資料庫 | 資料庫變大；需要清理 |
| C2 | 共用檔案系統（NFS、Kubernetes RWX volume） | 操作單純 | 企業的 Kubernetes 不一定提供 RWX；NFS 本身是維運負擔 |
| C3 | S3 相容物件儲存 | 容量與高可用沒有問題 | 多一個外部相依 |
| C4 | 各副本自行重建 | 不需共用儲存 | 未固定版本的 collection 可能在各副本裝出不同版本 |

## 決策

- 採用 3B。
- 同步結果是一份**不可變的 project 快照**：某個 revision 的原始碼，加上 `requirements.yml` 已安裝的 collection 與 role。以「project + commit SHA + requirements 內容雜湊」為鍵，只在同步時產生一次。
- 快照透過「快照儲存」介面存取，預設 C1（PostgreSQL），可設定改用 C3（S3 相容，例如 MinIO、Ceph、雲端物件儲存）。每個副本在本機另有一層讀取快取（Kubernetes 上用 emptyDir）。
- job 執行時，transmit 把快照一起打包送出，執行節點不需要事先同步 project，也不需要連到 Galaxy。

## 後果

- 同一個 revision 的所有 job 使用完全相同的內容。
- 小型部署維持只依賴 PostgreSQL；快照多或大時再改用物件儲存。500 台受管主機的規模下，project 通常是幾十個，資料量可控。
- 需要保留策略清理舊快照，例如每個 project 只保留最近幾個 revision。
- 與原版不同，依賴 `project_update.yml` 行為的部分不會相同。
