# 0018. Log：log/slog

- 狀態：已採用
- 日期：2026-12-05

## 脈絡

Playcue 以容器部署，log 由容器平台收集，需要結構化格式；開發時則需要容易閱讀的格式。log 需要能帶上 request、job 等脈絡資訊，方便追查。

## 考慮過的選項

| 選項 | 優點 | 缺點 |
| --- | --- | --- |
| 標準函式庫 `log/slog` | 沒有額外相依；結構化；有 JSON 與文字兩種 handler | 效能不是最好 |
| zap、zerolog | 效能更好 | 多一個相依；在這個規模下用不到其效能優勢 |

## 決策

採用 `log/slog`：

- 預設 JSON 格式，可設定為文字格式（開發用）；log level 可設定。
- 以 attribute 帶脈絡資訊，例如 `request_id`、`job_id`、`role`。

## 後果

- 稽核紀錄（相當於 AWX 的 activity stream）存在資料庫，屬於資料，與 log 分開。
- job 的輸出（job event 與 stdout）存在資料庫，不寫進 log。
- 需要效能更好的 handler 時，可以替換 `slog.Handler`，呼叫端不需修改。
