# 0049. 事件依工作的建立日期分割，worker 直接寫入，寫完才結束工作

- 狀態：已採用
- 日期：2026-12-27

## 脈絡

ansible-runner 逐行回傳事件，每個事件帶有一段輸出。一個工作可能有數十萬個事件，是資料庫中最多的資料（#60）。需要決定事件的配置、寫入與刪除方式，以及如何提供 AWX 的事件與 `stdout/` 端點。

限制：

- AWX 先把事件放進 Redis，由另一個行程寫入資料庫，工作結束時事件可能還沒寫完，以 `event_processing_finished` 表示。Playcue 沒有 Redis（ADR 0002）。
- PostgreSQL 分割資料表的唯一鍵必須包含分割的欄位。
- 事件的內容可能含有注入的機密。AWX 只依賴 playbook 的 `no_log`。

## 考慮過的選項

分割的依據：

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A1 | 工作的建立時間，每天一個（AWX 是每小時一個） | 同一個工作的事件都在一個分割，查詢只讀一個；與工作一起到期 | 查詢要帶工作的建立時間 |
| A2 | 事件的時間 | 分割的大小平均 | 一個工作可能跨越多個分割 |
| A3 | 不分割，逐筆刪除 | 最簡單 | 大量刪除很慢，並留下大量待回收的空間 |

寫入：

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| B1 | 控制工作的 worker 分批寫入，寫完才結束工作 | 不需要佇列；結束時輸出一定完整 | 資料庫慢時，工作較晚結束 |
| B2 | 經過資料庫中的佇列，由其他行程寫入 | 讀取結果不受寫入影響 | 每個事件寫入兩次，結束時不保證寫完 |

## 決策

採用 A1 與 B1。

**資料表**

- `job_events`、`project_update_events`、`ad_hoc_command_events`，欄位相同，以 UTC 的日期分割。
- 分割由 worker 在寫入某個工作的第一批事件之前建立（ADR 0014），先建立再附加，不擋住其他工作的讀寫。因此 `worker` 使用的資料庫帳號要能在 schema 中建立與刪除資料表，也要是這些資料表的擁有者；與 `migrate` 使用相同的帳號即可。
- `job_host_summaries` 不分割，工作刪除時一併刪除。
- `unified_jobs.host_status_counts` 是各種結果的 host 數量。

**寫入**

- 每 500 個事件、4 MiB 或 1 秒寫入一批，所以執行中約 1 秒就能看到輸出。寫入的交易先確認工作仍由這個 worker 控制，被判定失聯之後不會再寫入。
- （工作, counter）不可重複，結果不明時以同一批重試。資料庫無法使用時一直重試；這段期間不再讀取結果，它留在執行器的檔案中，不佔用記憶體。
- 資料庫不接受某個事件的內容時只丟棄那一個。資料庫可以使用、卻因為其他原因持續拒絕或來不及寫入時，5 分鐘後放棄，不讓工作停在 `running`；資料庫無法使用的時間不計入。有事件沒有保存時，在 `job_explanation` 說明。
- 所有事件寫完才改變工作的狀態，所以 `event_processing_finished` 就是工作是否已經結束。
- `Prepared.Secrets` 中的機密與網址中的密碼，在事件的內容、輸出與名稱中遮蔽。這是最後一道防線：轉換過的內容（例如 base64，或中間夾著 ANSI 顏色碼）無法辨識，playbook 仍要使用 `no_log`。用來判斷結果的欄位（inventory 中 host 的名稱、各 host 的次數、`changed`、`failed`）不遮蔽。
- `playbook_on_stats` 的處理同 AWX：產生每個 host 的結果，並把 `failed` 與 `changed` 帶到上一層的事件。

**刪除**

- 設定 `JOB_RETENTION_DAYS`（預設 120 天，與 AWX 內建的清理排程相同；0 表示永久保留）。負責者刪除超過天數、已經結束的工作，再刪除已經沒有工作的分割。
- 刪除分割要短暫鎖住整個事件資料表，等不到鎖時 2 秒後放棄，這個資料表的其他分割也留到下一輪。
- 個別刪除工作時，事件留到那一天的工作都刪除為止，但已經無法從 API 讀取。

**API**

- 端點與欄位同 AWX：`jobs/<id>/job_events/`、`job_events/<id>/`、`job_events/<id>/children/`、`jobs/<id>/job_host_summaries/`、`job_host_summaries/<id>/`、`project_updates/<id>/events/`、`ad_hoc_commands/<id>/events/`、`ad_hoc_command_events/<id>/`，以及各工作的 `stdout/`。
- 看得到工作就看得到它的事件、host 的結果與輸出。AWX 的 `job_events/<id>/` 另外允許看得到 host 的 inventory 的人，這裡不允許：輸出可能包含其他 host 的內容。
- `stdout/` 支援 `json`（預設）、`txt`、`ansi`、`txt_download`、`ansi_download`。超過 1 MiB 時只能下載。下載時分次讀取，每次最多 500 個事件、4 MiB（單一事件超過時單獨讀取），寫出時不佔用資料庫連線。
- 事件列表每頁的內容最多 32 MiB，超過之後的事件 `event_data` 是空的物件，`stdout` 只有前 1,024 個字元；`job_events/<id>/` 與 `ad_hoc_command_events/<id>/` 有完整的內容。

與 AWX 不同的地方：

- `?limit=` 最多 200 筆，與 `page_size` 相同；AWX 沒有上限。
- `stdout/` 沒有給瀏覽器的 `html` 與 `api` 格式。
- 事件列表的每頁有大小上限（見上）。
- 看得到工作就能讀取 `job_host_summaries/<id>/`；AWX 另外允許看得到 host 的 inventory 的人。
- host 沒有 `last_job` 與 `last_job_host_summary`，工作的摘要沒有 `job_template_id` 與 `job_template_name`，在 job template 加入時（#62）再處理。
- 沒有 `X-UI-Max-Events` 標頭與 `job_events/children_summary/`，它們只給 AWX 的 UI 使用。

## 後果

- 執行中與結束後的輸出都在資料庫，備份也會包含。
- 預設會刪除 120 天前的工作，要保留更久時要修改設定。
- 事件的端點在各類型的工作加入時（#61、#62、#63）以 `registerJobOutput` 掛上。
- 停止 worker 時的期限都從停止起算：工作結束 10 秒、事件寫完 15 秒、結果寫入 20 秒、釋放執行節點 30 秒。資料庫沒有回應時還要加上最後一次存取的 10 秒，所以容器的停止時限要在 45 秒以上，compose 範例是 60 秒。
