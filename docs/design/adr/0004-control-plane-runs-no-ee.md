# 0004. 控制平面不執行 EE

- 狀態：已採用
- 日期：2026-12-05

## 脈絡

AWX 的控制節點會在本機以容器執行 execution environment（EE），用於 project update，以及 hybrid 節點上的 job。本專案的控制平面本身以容器部署（見 [0002](0002-single-binary-postgresql-only.md)），要在其中啟動 EE 容器，必須另外取得容器執行環境。

## 考慮過的選項

| 選項 | 做法 | 缺點 |
| --- | --- | --- |
| a | 控制平面不執行任何 EE，全部交給執行節點或 Kubernetes pod | 至少需要一個執行節點，或部署在 Kubernetes 上 |
| b | 掛載主機的 docker／podman socket | 等於交出主機權限；Kubernetes 上不適用 |
| c | 在容器內再執行 podman | 需要提高容器權限 |

## 決策

採用 a。控制平面維持純 Go、無狀態的容器，不執行任何 EE。

## 後果

- 控制平面不需要特權，便於多副本與部署到 Kubernetes。
- 所有 job 都經由執行器送出（見 [0005](0005-executors-receptor-and-kubernetes.md)）。
- project 同步不能沿用原版「在 EE 中執行 playbook」的做法，需要另外設計（見 [0007](0007-project-sync-and-snapshots.md)）。
- 最小部署是「控制平面 + PostgreSQL + 一個執行節點」。
