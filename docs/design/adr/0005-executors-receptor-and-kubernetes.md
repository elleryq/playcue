# 0005. 執行器介面：內嵌 receptor 與 Kubernetes pod

- 狀態：已採用
- 日期：2026-12-05

## 脈絡

控制平面不執行 EE（見 [0004](0004-control-plane-runs-no-ee.md)），工作必須送到別處執行。需求：

- 支援 VM 與 docker／podman 部署，以及跨網段的遠端執行節點與 hop 節點。
- 支援直接部署在 Kubernetes 上。
- 執行節點使用原版的 `ansible-runner worker`，EE 不需修改。
- 同時執行的 job 數可以調整，預設 10。

AWX 透過 [receptor](https://github.com/ansible/receptor)（Go、Apache-2.0）的 mesh 把工作送到執行節點：控制節點上另外執行 receptor，透過其 control socket 送出工作。receptor 提供 hop、mTLS、工作簽章、斷線後續讀結果。

## 考慮過的選項

送到執行節點的方式：

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| 1A | 引入 receptor 的 Go 套件，控制平面本身就是 mesh 上的一個節點 | 現成的 mesh 功能；執行節點可直接使用社群的 receptor 映像檔；不多一個行程 | 相依套件多（含 Kubernetes client-go、quic-go）；套件是否適合當函式庫、介面是否穩定未知 |
| 1B | 同一映像檔中另外執行 receptor，透過 control socket 送出工作（AWX 的做法） | 耦合最低，做法已被驗證 | 多一個行程要管理 |
| 1C | 自訂 agent 協定 | 完全掌控 | hop、簽章、續傳都要自己做 |
| 1D | 不做 mesh | 最簡單 | 不支援跨網段遠端節點 |

Kubernetes 上的執行方式：

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| K1 | 一樣經由 receptor 送到 Kubernetes | 只有一種路徑 | 多一層轉手 |
| K2 | 以 client-go 直接為每個 job 建立一個 EE pod，執行完刪除（相當於 AWX 的 container group） | 不需要 receptor 與特權容器 | 多一種執行器實作 |

## 決策

- 內部定義統一的「執行器」介面：送出工作、串流結果、取消、查詢狀態。
- 第一階段有兩種實作：
  - **receptor mesh 執行器**：採用 1A，先做 PoC。PoC 不順利時改用 1B。兩者對外的協定相同，執行器介面不需改變。
  - **Kubernetes 執行器**：採用 K2。
- 同時執行的 job 數可設定，預設 10。

## 後果

- receptor 套件的相依數量與介面穩定性，由 PoC 確認後另寫 ADR 記錄結論。
- 只有 `worker` 角色的副本是 mesh 節點（見 [0008](0008-process-roles.md)）。
- 兩種執行器共用 ansible-runner 串流協定的實作（見 [0006](0006-runner-streaming-in-go.md)）。
