# collection 相容測試

以 `ansible.platform`（gateway API）與 `awx.awx`（controller API）collection 的模組對實際的 playcue 做相容測試（#26）。CI 的 `collection-compat` job 執行這裡的測試。

| playbook | collection | 模組 |
| --- | --- | --- |
| `platform.yml` | `ansible.platform` | `organization`、`team`、`user`、`role_definition`、`role_user_assignment`、`role_team_assignment`、`token` |
| `awx.yml` | `awx.awx` | `organization`、`team`、`user`、`role_definition`、`role_user_assignment`、`role_team_assignment`、`token`、`credential`、`inventory`、`host`、`group`、`execution_environment`、`project`、`project_update` |
| `job.yml` | `awx.awx` | 以上述模組建立需要的物件，再以 `job_launch`、`job_wait`、`job_cancel`、`job_list` 執行 job，以 `ad_hoc_command`、`ad_hoc_command_wait`、`ad_hoc_command_cancel` 執行 ad hoc command；需要執行節點 |

每個 playbook 以 Basic 與 token 各執行一次。`platform.yml` 與 `awx.yml` 的每個模組確認：

- 建立、重複執行沒有變更、修改、刪除（`token` 每次執行都建立新的 token，沒有冪等可言）。
- 修改之後以相同的參數再執行一次，確認沒有變更：模組以送出前的差異決定 `changed`，再執行一次才能確認 playcue 確實寫入。
- `project` 與 `project_update` 不等待 update 完成：這兩個 playbook 在沒有 worker 時執行。
- 同樣的原因，`job_launch` 啟動的 job 停在 `pending`，以 `job_cancel` 結束；執行的結果由 `job.yml` 測試。
- 權限不足：組織的成員（看得到組織，但不能修改）建立、修改、刪除與指派時回 403；read token 寫入回 403（以 superuser 的 read token 修改它有權限的組織，只有 scope 會擋）；撤銷的 token 回 401；看不到別人的 token。

`awx.awx` 有帳號密碼時，先以 Basic 對 `tokens/` 換一個 token，之後的請求都用這個 token，所以模組只有建立 token 那一個請求是 Basic。controller API 其他端點的 Basic 驗證在 `awx.yml` 中另外以 `uri` 檢查。

測試物件的名稱帶有隨機的前綴，可以對同一個 playcue 重複執行。成功時在最後刪除；中途失敗時以 `rescue` 盡量刪除測試物件與 token，再以原本的錯誤結束。

## collection

- 兩個 collection 都是 GPL-3.0，只在測試時安裝到 `.cache/collections`，不放進 repo。
- `ansible.platform` 不在公開的 Galaxy 上，從 GitHub 以 commit 安裝（tag 可以被移動）；它需要 Python 的 `requests`。
- 以 [alai](https://docs.alai.sh/) 安裝：它使用自己的 index（Galaxy 的鏡像），galaxy.ansible.com 停止服務時也能安裝。alai 還是 0.x，版本固定在 `.gitlab-ci.yml` 的 `ALAI_VERSION`。
- `run.sh` 先只用 cache（`.cache/alai`）安裝，cache 沒有需要的內容時才連線到 `index.alai.sh`、`dl.alai.sh` 與 GitHub。CI 以 `alai.lock` 為 key 保存這個 cache。
- 版本固定在 `alai.toml` 與 `alai.lock`（含 `awx.awx` 的 SHA-256）。升級時修改 `alai.toml`，在這個目錄執行 `alai lock` 並 commit 兩個檔案，再重新執行這裡的測試，模組的參數或行為有變化時一併修改 playbook；ansible-core 與 `requests` 的版本在 `.gitlab-ci.yml`。

## 在本機執行

需要 ansible-core、`requests`、alai（`uv tool install alai-sh==0.2.0`，版本與 CI 相同）與 git。先啟動 playcue 並建立 superuser：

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

## 執行 job（job.yml）

`job.yml`（#66）確認 project 同步、job 成功、失敗與取消時模組回報的結果，以及 job 的輸出、事件與 host 結果；ad hoc command（#63）也確認相同的項目，以及重新執行、不允許的 module，與不能以 `localhost` 在執行環境中執行。執行節點是 `execnode/start.sh`，在 `awx-ee` 容器中啟動：

- receptor 直接執行 `ansible-runner worker`（`execnode/worker.py`），容器本身就是 execution environment，所以不需要 privileged。playcue 送出的參數不變，由 `worker.py` 去掉 podman 的部分。以 podman 執行的完整路徑以 `TestMesh` 與 `deploy/compose` 確認。
- 同時以 HTTP 提供測試用的 project（`execnode/project`）。playcue 不連線到 loopback 的位址，所以網址使用容器的位址。
- 產生的憑證與金鑰寫到共用的目錄，只在測試中使用。

playcue 改用 `--role all`（或另外啟動 `--role worker`）執行：

```sh
mkdir -p .cache/exec-node && chmod 777 .cache/exec-node
docker run -d --name playcue-compat-exec -p 127.0.0.1:27199:27199 -e PLAYCUE_COMPAT_EXEC_HOST=localhost \
  -v "$PWD/test/compat/collections/execnode:/execnode:ro" -v "$PWD/.cache/exec-node:/shared" \
  quay.io/ansible/awx-ee:latest sh /execnode/start.sh /shared
# 等到 .cache/exec-node/ready 出現。

export PLAYCUE_RECEPTOR_PEERS=localhost:27199 PLAYCUE_EXECUTION_NODES=exec=1
export PLAYCUE_RECEPTOR_CA_CERT_FILE=.cache/exec-node/ca.crt PLAYCUE_RECEPTOR_SIGNING_KEY_FILE=.cache/exec-node/work_private.pem
export PLAYCUE_RECEPTOR_CERT_FILE=.cache/exec-node/playcue.crt PLAYCUE_RECEPTOR_KEY_FILE=.cache/exec-node/playcue.key
./bin/playcue serve --role all --node-name playcue --listen 127.0.0.1:8080 &

ip=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' playcue-compat-exec)
export PLAYCUE_COMPAT_SCM_URL=http://$ip:8000/cgi-bin/git/project.git
test/compat/collections/run.sh job
```

## 已知的 collection 行為

- `awx.awx` 的 `project` 等待 update 時不理會 `interval`，會連續送出請求；失敗時只回報 `Project update failed`，不含 update 的狀態。

- `ansible.platform` 的 `state: exists` 遇到任何錯誤（包含 401）都回報不存在而不失敗，所以以回傳的 `exists` 與 id 檢查；確認憑證失效時改用修改。
- `awx.awx` 的 `state: exists` 找不到時會建立。
- `ansible.platform` 的 `role_definition` 在 `state: absent` 時也要求 `content_type` 與 `permissions`。
- `ansible.platform` 的 `organization`、`team`、`user` 沒有變更時，id 只在 `organization.id`、`team.id`、`user.id` 中。
- 兩個 collection 刪除看不到的 token（404）時都視為已經不存在，不會失敗。
