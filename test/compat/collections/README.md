# collection 相容測試

以 `ansible.platform`（gateway API）與 `awx.awx`（controller API）collection 的模組對實際的 playcue 做相容測試（#26）。CI 的 `collection-compat` job 執行這裡的測試。

| playbook | collection | 模組 |
| --- | --- | --- |
| `platform.yml` | `ansible.platform` | `organization`、`team`、`user`、`role_definition`、`role_user_assignment`、`role_team_assignment`、`token` |
| `awx.yml` | `awx.awx` | `organization`、`team`、`user`、`role_definition`、`role_user_assignment`、`role_team_assignment`、`token` |

每個 playbook 以 Basic 與 token 各執行一次，確認建立、重複執行沒有變更、修改、刪除，以及權限不足時的錯誤（沒有權限的寫入、read token 的寫入）。測試物件的名稱帶有隨機的前綴，結束時刪除，可以對同一個 playcue 重複執行。

## collection

- 兩個 collection 都是 GPL-3.0，只在測試時安裝到 `.cache/collections`，不放進 repo。
- `ansible.platform` 不在公開的 Galaxy 上，從 GitHub 的 tag 安裝；它需要 Python 的 `requests`。
- 版本固定在 `requirements.yml`。升級時重新執行這裡的測試，模組的參數或行為有變化時一併修改 playbook；ansible-core 與 `requests` 的版本在 `.gitlab-ci.yml`。

## 在本機執行

需要 ansible-core、`requests` 與 git。先啟動 playcue 並建立 superuser：

```sh
export PLAYCUE_DATABASE_URL="postgres://playcue:playcue@localhost:55432/playcue_compat?sslmode=disable"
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

## 已知的 collection 行為

- `ansible.platform` 的 `state: exists` 遇到任何錯誤（包含 401）都回報不存在而不失敗，因此確認憑證失效時改用修改。
- `ansible.platform` 的 `role_definition` 在 `state: absent` 時也要求 `content_type` 與 `permissions`。
- `ansible.platform` 的 `team` 沒有變更時，id 只在 `team.id` 中。
