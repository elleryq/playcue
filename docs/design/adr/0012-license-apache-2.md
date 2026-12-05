# 0012. 授權：Apache-2.0

- 狀態：已採用
- 日期：2026-12-05

## 脈絡

本專案會參考、可能移植以下上游專案：

| 專案 | 授權 |
| --- | --- |
| AWX、django-ansible-base、receptor、ansible-runner、ansible-ui | Apache-2.0 |
| Pulp、galaxy_ng | GPL 系 |
| ansible-core | GPL-3.0 |

AAP 的平台閘道（platform gateway）沒有開源版本。

## 決策

採用 Apache-2.0，與主要參考的上游專案一致。

## 後果

- 引用或移植 Apache-2.0 上游的程式碼時，保留著作權聲明，並在 `NOTICE` 註明來源。
- 不實作 hub，不涉及 Pulp、galaxy_ng 的 GPL 程式碼。
- ansible-core 只在 EE 容器內以獨立程式執行，不會連結進本專案。
- 平台閘道只能依公開文件與 API 行為設計，不可複製其程式碼。
