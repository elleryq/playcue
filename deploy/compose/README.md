# compose 範例：控制平面加一個執行節點

Playcue 的最小部署（[ADR 0004](../../docs/design/adr/0004-control-plane-runs-no-ee.md)）：PostgreSQL、playcue，以及一個以社群映像檔組成的執行節點。

```text
┌──────────┐   ┌─────────┐
│ postgres │◀──│ playcue │  serve --role all，127.0.0.1:8080
└──────────┘   └─────────┘
               ┌─────────────────────────────────────────────┐
  mTLS ──────▶ │ exec（receptor，127.0.0.1:27199）            │
               │   └─ ansible-runner worker                  │
               │        └─ rootless podman ─▶ EE（awx-ee）    │
               └─────────────────────────────────────────────┘
```

- `migrate`：一次性的 service，在 `serve` 之前執行 `playcue migrate`（[ADR 0020](../../docs/design/adr/0020-serve-does-not-migrate.md)）。
- `playcue`：以 `deploy/container/Containerfile` 建置。它加入 receptor mesh（node ID `playcue`），把 job 送到執行節點 `exec`（[ADR 0047](../../docs/design/adr/0047-unified-jobs-and-scheduling.md)）。
- `exec`：社群映像檔 `quay.io/ansible/receptor:v1.6.11`（已有 ansible-runner）加上 podman，見 `Containerfile.exec`。
  - receptor 以 work-command 執行 `ansible-runner worker`。控制平面送出 `process_isolation` 參數後，ansible-runner 以 podman 在 EE 中執行 playbook。
  - 與 AWX 的執行節點相同，podman 以 rootless 方式由 receptor 使用者執行。
  - 容器內再執行 podman 需要 `privileged`。正式環境的執行節點建議用 VM。
  - 連線與送出工作都要求 mTLS，工作要求簽章（[ADR 0021](../../docs/design/adr/0021-embed-receptor.md)）。

## 啟動

```sh
cd deploy/compose
./gen-certs.sh        # 產生 certs/：CA、exec 與 playcue 的憑證、工作簽章金鑰；.env：加密機密欄位的金鑰與執行 playcue 的 UID
docker compose up -d --build
curl http://127.0.0.1:8080/api/v2/ping/

# 建立第一個管理員（一次性的指令，serve 不會自動建立）。密碼以環境變數傳入，
# 不放在命令列；也可以用 PLAYCUE_USER_PASSWORD_FILE 指定檔案。
read -rs PLAYCUE_USER_PASSWORD && export PLAYCUE_USER_PASSWORD
docker compose run --rm -e PLAYCUE_USER_PASSWORD migrate user create --username admin --superuser

# 選用：先下載 EE（約 1.5 GB），避免第一個 job 等太久
docker compose exec exec podman pull quay.io/ansible/awx-ee:latest
```

本機以 docker 測試過。podman compose 應該也能使用，但沒有實際測試。

ping 以外的 API 都需要驗證，可以用 Basic（`curl -u admin ...`）。這個範例以 HTTP 提供 API，而 session cookie 預設帶 `Secure`（ADR 0024），客戶端不會在 HTTP 連線送回。要以 session 登入（`/api/login/`）時，在 `playcue` 的環境變數加上 `PLAYCUE_SESSION_COOKIE_SECURE: "false"`。Basic 驗證不受影響。

## 執行 playbook

以下用 `curl` 與 `jq` 建立 project、inventory 與 job template，再執行 job。第一次執行時，執行節點要先下載 EE。

```sh
URL=http://127.0.0.1:8080/api/v2
# 密碼放在只有自己能讀取的檔案，不出現在命令列。
(umask 077; printf 'user = "admin:%s"\n' "$PLAYCUE_USER_PASSWORD" > ~/.playcue-curlrc)
api() { curl -sS -K ~/.playcue-curlrc -H 'Content-Type: application/json' "$@"; }

ORG=$(api $URL/organizations/ -d '{"name": "Demo"}' | jq .id)
PROJECT=$(api $URL/projects/ -d '{"name": "samples", "organization": '$ORG', "scm_type": "git",
  "scm_url": "https://github.com/ansible/ansible-tower-samples.git"}' | jq .id)
api $URL/projects/$PROJECT/ | jq -r .status          # 等到 successful

INVENTORY=$(api $URL/inventories/ -d '{"name": "local", "organization": '$ORG'}' | jq .id)
# 這個 host 是 EE 容器本身；要連到其他主機時填主機名稱，並建立 Machine credential。
api $URL/inventories/$INVENTORY/hosts/ -d '{"name": "localhost", "variables": "ansible_connection: local"}' | jq .id
TEMPLATE=$(api $URL/job_templates/ -d '{"name": "hello", "project": '$PROJECT', "inventory": '$INVENTORY',
  "playbook": "hello_world.yml"}' | jq .id)

JOB=$(api $URL/job_templates/$TEMPLATE/launch/ -d '{}' | jq .id)
api $URL/jobs/$JOB/ | jq -r .status                  # 等到 successful
api "$URL/jobs/$JOB/stdout/?format=txt"

# ad hoc command
CMD=$(api $URL/ad_hoc_commands/ -d '{"inventory": '$INVENTORY', "module_name": "command", "module_args": "id"}' | jq .id)
api "$URL/ad_hoc_commands/$CMD/stdout/?format=txt"   # 結束後才有完整的輸出
```

試用完刪除 `~/.playcue-curlrc`。

## 執行節點的整合測試

以 `internal/executor/receptor` 的整合測試把 playbook 送到執行節點。測試以 node ID `playcue-test` 加入 mesh（可以用 `PLAYCUE_TEST_RECEPTOR_NODE_ID` 改為其他有憑證的 node ID），連到 `localhost:27199`，送到執行節點 `exec`：

```sh
# 在 repo 根目錄
export PLAYCUE_TEST_RECEPTOR_PEER=localhost:27199
export PLAYCUE_TEST_RECEPTOR_CERTS=$PWD/deploy/compose/certs
go test -count=1 -run TestMesh -v ./internal/executor/receptor/
```

測試涵蓋以下情境：

| 情境 | 確認的內容 |
| --- | --- |
| successful | playbook 在 EE 中執行（工作目錄是 `/runner/project`）；`successful`、rc 0；結果可以從頭重讀；release 後本機的 unit 目錄已刪除 |
| failed playbook | `failed`、rc 不為 0 |
| cancel | 執行中取消，unit 狀態為 Canceled |
| abandoned | 只憑執行節點與 unit ID 停止並釋放執行中的 unit（ADR 0048） |

EE 預設為 `quay.io/ansible/awx-ee:latest`，可以用 `PLAYCUE_TEST_EE_IMAGE` 指定其他映像檔。awx-ee 的版本 tag 停在 24.6.1，之後只持續發布 `latest`；需要固定版本時，指定 digest（`quay.io/ansible/awx-ee@sha256:...`）。

執行節點上的 unit 可以用 receptorctl 查看：

```sh
docker compose exec exec receptorctl --socket /tmp/receptor.sock work list
```

## 憑證

`gen-certs.sh` 以 receptor 映像檔中的 `receptor --cert-*` 與 openssl 產生：

| 檔案 | 用途 | 權限 |
| --- | --- | --- |
| `ca.crt`、`ca.key` | CA | `ca.key` 0600 |
| `exec.crt`、`exec.key` | 執行節點，node ID `exec`，DNS 名稱 `exec`、`localhost` | 0644，容器內的 receptor（UID 998）要讀取 |
| `playcue.crt`、`playcue.key` | 控制平面，node ID `playcue` | `playcue.key` 0600 |
| `playcue-test.crt`、`playcue-test.key` | 整合測試，node ID `playcue-test` | `playcue-test.key` 0600 |
| `work_private.pem` | 控制平面簽署工作 | 0600 |
| `work_public.pem` | 執行節點驗證簽章 | 0644 |

- 執行節點只掛 `ca.crt`、`exec.crt`、`exec.key`、`work_public.pem`。執行節點執行使用者的 playbook，CA 私鑰與簽章私鑰不可放進去，否則拿到這些檔案的人可以簽發憑證、對工作簽章。
- `exec.key` 是 0644，主機上的其他使用者也讀得到，這份範例只適合開發機。正式環境的執行節點應以自己的使用者持有私鑰，例如部署在 VM 上。

- `playcue` 以執行 `gen-certs.sh` 的使用者執行（`.env` 的 `PLAYCUE_UID`、`PLAYCUE_GID`），才能讀取 0600 的私鑰。
- 同一個 node ID 在 mesh 上只能有一個節點，重複時 `serve` 會結束。每個 worker 副本要有自己的 `--node-name` 與含有這個 node ID 的憑證。

從舊版升級時，`certs/` 沒有 `playcue-test` 的憑證，要執行整合測試時刪除 `certs/` 重新產生，再重新啟動所有 service。

## 執行節點與並行上限

- 執行節點列在 `PLAYCUE_EXECUTION_NODES`，以逗號分隔，可以加上該節點同時執行的工作數上限（`exec1=5,exec2`）。所有 worker 的設定要相同。
- 所有節點合計的上限是執行期設定 `MAX_CONCURRENT_JOBS`，預設 10。
- 結束的工作與它的事件、輸出保留 120 天，由執行期設定 `JOB_RETENTION_DAYS` 調整，0 表示永久保留。
- 停止 `playcue` 時，執行中的 job 會中止並標為失敗。`playcue` 異常結束時，它的 job 約 1 分鐘後標為失敗，留在執行節點上的工作再過約 1 分鐘內停止。

## 加密機密欄位的金鑰

已經有 `certs/` 時（從舊版升級），`gen-certs.sh` 仍會先產生 `.env`，再以 `certs/ already exists` 結束，這是正常的。

資料庫中的機密欄位以 `PLAYCUE_ENCRYPTION_KEYS` 加密（[ADR 0043](../../docs/design/adr/0043-secret-encryption.md)），沒有設定時 `serve` 拒絕啟動。值是 base64 編碼的 32 位元組隨機金鑰（`openssl rand -base64 32`）；正式環境改用 `PLAYCUE_ENCRYPTION_KEYS_FILE` 從 secret 讀取。

- 所有副本要使用相同的金鑰。資料庫會登記用過的金鑰，設定中少了任何一把時 `serve` 拒絕啟動。
- 金鑰遺失時，資料庫中的機密無法還原。備份時要另外保管金鑰，不要與資料庫備份放在一起。

更換金鑰時不必停機，多把金鑰以逗號或空白分隔，第一把用來加密，其他的只用來解密：

1. 改成 `舊,新`，更新所有副本。
2. 改成 `新,舊`，更新所有副本。
3. 所有副本都更新之後（還在以舊金鑰加密的副本之後無法寫入機密），執行 `playcue secret reencrypt`（這個範例是 `docker compose run --rm migrate secret reencrypt`）。
4. 改成 `新`，更新所有副本。

舊的金鑰已經外洩時，也要更換機密本身：取得舊備份的人仍能解密。

## 驗證失敗的 log 與鎖定

- 驗證失敗時，playcue 記一筆 warning，內容是帳號、驗證方式與來源位址，不記密碼（ADR 0041）。使用者偶爾把密碼打在帳號欄位，所以 log 中的帳號可能含有密碼，要限制 log 的存取權限。同一個帳號從同一個位址的失敗，每個副本每分鐘只記一筆，之後再記時附上略過的次數（`suppressed`）。相關的 log：
  - `authentication failed`：`method`、`username`（token 沒有；超過 150 個字元時截斷）、`remote_addr`（連線的位址，含 port），有略過的次數時加上 `suppressed`。
  - `authentication failures suppressed`：一段期間結束後還沒記錄的略過次數，`source` 是計數用的來源（去掉 port，IPv6 是 `/64` 的網段）。
  - 同一個來源超過 20 個帳號時，其他帳號的失敗合併計算，log 帶 `other_usernames=true`。
  - 每個副本最多記住 10000 個組合，超過時新的組合不記錄，之後記一筆 `authentication failures suppressed`，帶 `reason="too many distinct sources"` 與次數。
- 同一個帳號從同一個位址在 15 分鐘內失敗 5 次，就鎖定 1 分鐘，之後每次再失敗鎖定時間加倍，最多 1 小時。鎖定期間以帳密登入與 Basic 驗證都回 429，token 與已登入的 session 不受影響。playcue 在反向代理之後時，所有請求的來源位址都是代理的位址。要提前解除鎖定，刪除 `auth_failures` 表的資料列：表中只存雜湊，無法挑出特定帳號，只能用 `DELETE FROM auth_failures` 全部解除。

## 清除

```sh
docker compose down -v      # 連同 PostgreSQL 與 EE 映像檔的 volume
docker rmi playcue:compose playcue-exec:compose
rm -rf certs .env           # 保留資料庫時不要刪除 .env，否則無法解密其中的機密
```
