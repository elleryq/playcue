# collection 相容測試

以 `ansible.platform`（gateway API）與 `awx.awx`（controller API）collection 的模組對實際的 playcue 做相容測試（#26）。CI 的 `collection-compat` job 執行這裡的測試。

| playbook | collection | 模組 |
| --- | --- | --- |
| `platform.yml` | `ansible.platform` | `organization`、`team`、`user`、`role_definition`、`role_user_assignment`、`role_team_assignment`、`token` |
| `awx.yml` | `awx.awx` | `organization`、`team`、`user`、`role_definition`、`role_user_assignment`、`role_team_assignment`、`token` |

每個 playbook 以 Basic 與 token 各執行一次。每個模組確認：

- 建立、重複執行沒有變更、修改、刪除（`token` 每次執行都建立新的 token，沒有冪等可言）。
- 修改之後以相同的參數再執行一次，確認沒有變更：模組以送出前的差異決定 `changed`，再執行一次才能確認 playcue 確實寫入。
- 權限不足：組織的成員（看得到組織，但不能修改）建立、修改、刪除與指派時回 403；read token 寫入回 403（以 superuser 的 read token 修改它有權限的組織，只有 scope 會擋）；撤銷的 token 回 401；看不到別人的 token。

`awx.awx` 有帳號密碼時，先以 Basic 對 `tokens/` 換一個 token，之後的請求都用這個 token，所以模組只有建立 token 那一個請求是 Basic。controller API 其他端點的 Basic 驗證在 `awx.yml` 中另外以 `uri` 檢查。

測試物件的名稱帶有隨機的前綴，可以對同一個 playcue 重複執行。成功時在最後刪除；中途失敗時以 `rescue` 盡量刪除測試物件與 token，再以原本的錯誤結束。

## collection

- 兩個 collection 都是 GPL-3.0，只在測試時安裝到 `.cache/collections`，不放進 repo。
- `ansible.platform` 不在公開的 Galaxy 上，從 GitHub 以 commit 安裝（tag 可以被移動）；它需要 Python 的 `requests`。
- `run.sh` 安裝失敗時會重試（共 5 次，約 4 分鐘）。安裝完成後，`requirements.yml` 沒有改變就不再安裝，也不連線到 Galaxy 與 GitHub；要重新安裝時刪除 `.cache/collections`。
- CI 以 `requirements.yml` 為 key cache 安裝好的 collection。沒有 cache 時（例如升級版本之後）仍然需要 Galaxy；GitLab 預設把 protected 分支與其他分支的 cache 分開，兩邊各自要有一次成功的安裝。
- 版本固定在 `requirements.yml`。升級時重新執行這裡的測試，模組的參數或行為有變化時一併修改 playbook；ansible-core 與 `requests` 的版本在 `.gitlab-ci.yml`。

## 在本機執行

需要 ansible-core、`requests` 與 git。先啟動 playcue 並建立 superuser：

```sh
export PLAYCUE_DATABASE_URL="postgres://playcue:playcue@localhost:55432/playcue_compat?sslmode=disable"
# 重複使用同一個資料庫時，要使用同一把金鑰。
export PLAYCUE_ENCRYPTION_KEYS="$(openssl rand -base64 32)"
make build
./bin/playcue migrate
PLAYCUE_USER_PASSWORD=compat-admin-password ./bin/playcue user create --superuser --username admin
./bin/playcue serve --role api --listen 127.0.0.1:8080 &
```

再執行測試（參數是 playbook 的名稱，預設全部）：

```sh
export PLAYCUE_COMPAT_URL=http://127.0.0.1:8080
export PLAYCUE_COMPAT_USERNAME=admin
export PLAYCUE_COMPAT_PASSWORD=compat-admin-password
test/compat/collections/run.sh            # 全部
test/compat/collections/run.sh platform   # 只跑 ansible.platform
```

`run.sh` 會清除模組讀取的 `CONTROLLER_*`、`TOWER_*`、`AAP_*`、`GATEWAY_*` 環境變數。`uri` 的 `headers` 中有 token，以 `-vvv` 執行 playbook 時會出現在輸出中。

## 已知的 collection 行為

- `ansible.platform` 的 `state: exists` 遇到任何錯誤（包含 401）都回報不存在而不失敗，所以以回傳的 `exists` 與 id 檢查；確認憑證失效時改用修改。
- `awx.awx` 的 `state: exists` 找不到時會建立。
- `ansible.platform` 的 `role_definition` 在 `state: absent` 時也要求 `content_type` 與 `permissions`。
- `ansible.platform` 的 `organization`、`team`、`user` 沒有變更時，id 只在 `organization.id`、`team.id`、`user.id` 中。
- 兩個 collection 刪除看不到的 token（404）時都視為已經不存在，不會失敗。
