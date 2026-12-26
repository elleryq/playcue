# 0046. 以 go-git 只取得需要的 commit，快照是 gzip 壓縮的 tar，存成 large object

- 狀態：已採用
- 日期：2026-12-26

## 脈絡

ADR 0007 決定由 Go 直接執行 git checkout，並把結果存成不可變的 project 快照，沒有決定使用的套件、不支援的 git 功能如何處理，以及快照的格式（#58）。

- 控制平面的映像檔是 `scratch`，沒有 git 與 ssh 的執行檔。
- repo 的內容與網址由使用者提供，不可信任：檔名、symlink、submodule 的網址都可能是惡意的，而控制平面的行程持有資料庫連線與加密金鑰。
- AWX 以 ansible 的 `git` 模組同步：submodule 一併取得、`scm_refspec` 是另外取得的 ref，並接受任何 SSH 主機金鑰。

## 考慮過的選項

取得原始碼：

| 選項 | 優點 | 缺點 |
| --- | --- | --- |
| 映像檔加入 git 與 ssh | 功能完整 | 映像檔變大，要跟著處理它們的安全更新；要防範 hook、filter、`ext::` 等執行指令的途徑 |
| go-git，保留每個 project 的完整 repo | 之後的同步只下載差異 | 每個副本都要保存與清理；歷史很長的 repo 佔用大量空間 |
| go-git，每次只取得需要的 commit | 不必保存 repo，下載量小 | 內容改變時重新下載整個 commit |

快照的格式：

| 選項 | 優點 | 缺點 |
| --- | --- | --- |
| zip（ansible-runner 的格式） | 可以直接送出 | 要與 inventory、憑證等合併，仍然要重新打包 |
| tar + zstd | 壓縮較好、較快 | 多一個相依套件 |
| tar + gzip | 標準函式庫就有 | 壓縮較慢 |

## 決定

### 取得原始碼

- 使用 go-git v5，只在 `internal/core/project` 中使用。
- 先查詢遠端的 ref，找出 branch、tag 或 commit，再以 depth 1 取得那一個 commit。repo 只在暫存目錄，結束後刪除。遠端目前的 commit 已有快照時不必下載，快照就是「依 revision 的快取」。
- 名稱相同時 branch 優先於 tag，同 ansible 的 `git` 模組。`scm_refspec` 只用來對應名稱，不下載它指定的全部 ref。
- commit 不是任何 ref 目前的位置時，直接要求那個 SHA；伺服器不允許，或 SHA 是縮寫時，才下載全部的 branch 與 tag。
- 檔案直接從 git 的 tree 寫出，不使用 go-git 的 worktree，並以 `os.Root` 限制在目錄之內。檔名是 `..`、`.git`、不是 UTF-8 時失敗。總大小（1 GiB）與檔案數（50 萬）有上限。

### 網址與憑證

- 支援 `http`、`https`、`ssh`、`git` 與 `[user@]host:path`。不支援 `file://` 與本機路徑，它們會讀取控制平面的檔案。
- HTTPS 使用帳號密碼或 token，SSH 只使用私鑰。credential 的值優先於網址中的帳號密碼。錯誤訊息中的網址不含密碼。
- submodule 依上層 commit 指定的版本取得，可以有多層，適用相同的網址限制。帳號密碼只送到與上層相同的來源（協定、主機、port）；SSH 私鑰可以用在其他主機，登入時不會洩漏私鑰。
- 預設接受任何 SSH 主機金鑰，同 AWX。`Fetcher.KnownHosts` 提供 known_hosts 的內容時只接受其中的金鑰，由 #61 加上設定。

### 不支援的 git 功能

| 功能 | 處理方式 |
| --- | --- |
| Git LFS | 得到指標檔案，不是實際的內容 |
| `.gitattributes` 的換行轉換、filter、`export-ignore` | 忽略，內容與 repo 中的物件相同 |
| `.git` 目錄 | 不包含在快照中，playbook 不能對 project 目錄執行 git 指令 |
| 追蹤 submodule 的 branch（`scm_track_submodules`） | 不支援，相同的 revision 會得到不同的內容 |
| `~/.ssh/config`、ssh-agent | 不使用 |
| SHA-256 格式的 repo、dumb HTTP | 失敗 |

### 快照

- 內容是 private data dir 的目錄結構：原始碼在 `project/`，#61 再加上安裝好的 collection 與 role。
- 格式是 gzip 壓縮的 tar，只有目錄、一般檔案與 symlink，保留修改時間（commit 的時間）與執行權限。資料表記下大小與 SHA-256，讀取時核對。
- 存成 PostgreSQL 的 large object，與資料列在同一個交易中寫入；刪除資料列時由 trigger 刪除。
- 每個副本把快照解開到本機的目錄重複使用，預設上限 2 GiB，超過時刪除最久沒有使用的。行程異常結束留下的目錄由下一個行程刪除。
- 每個 project 保留最近使用的 5 個快照（設定 `PROJECT_SNAPSHOT_RETENTION`），一天內使用過的一律保留，由負責者清理。
- symlink 原樣保存並送到執行節點。讀取快照一律經過 `os.Root`，不會跟隨到快照之外。

## 後果

- 資料庫的備份會包含快照。只備份個別資料表時不會包含 large object。
- 暫存目錄（`/tmp` 或 `TMPDIR`）的空間要足夠存放 repo、封存檔與快取，Kubernetes 上使用 emptyDir。
- 使用 Git LFS 的 project 不能直接使用。
- 沒有設定 known_hosts 時，能攔截連線的人可以提供假的原始碼。私鑰不會因此洩漏。
- Azure DevOps 要求用戶端宣告 `multi_ack`，go-git 沒有實作，只是不再因此拒絕連線。只取得單一 commit 時不需要協商，應該可以使用，但沒有實際測試過。
- 舊的 commit 所在的伺服器不允許直接要求 SHA 時，要下載全部的歷史。
- 被刪除的快照要重新同步才能使用；沒有固定版本的 collection 可能裝出不同的版本。

## 參考資料

- [go-git 的相容性](https://github.com/go-git/go-git/blob/v5.19.5/COMPATIBILITY.md)
- [AWX 的 project_update.yml](https://github.com/ansible/awx/blob/24.6.1/awx/playbooks/project_update.yml)
- [ansible 的 git 模組](https://docs.ansible.com/ansible/latest/collections/ansible/builtin/git_module.html)
- [PostgreSQL 的 large object](https://www.postgresql.org/docs/17/largeobjects.html)
