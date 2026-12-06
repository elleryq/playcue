# PoC：內嵌 receptor 套件

驗證把 [receptor](https://github.com/ansible/receptor) 的 Go 套件（`pkg/netceptor`、`pkg/workceptor`）內嵌到控制平面（issue #12、[ADR 0005](../../../docs/design/adr/0005-executors-receptor-and-kubernetes.md)）。結論見 [ADR 0021](../../../docs/design/adr/0021-embed-receptor.md)。

這是獨立的 Go module，不在主 module 的 `./...` 內，也不在 CI 中建置；主 module 的 `go.mod` 沒有因此加入 receptor。

## 架構

```text
receptor-poc（node playcue，內嵌 receptor）
   │ mTLS（tcp-peer → 127.0.0.1:27323）
   ▼
hop（社群 receptor 映像檔，只轉送）
   ▲ mTLS（exec 主動連到 hop）
   │
exec（社群 receptor 映像檔 + ansible-core，work-command ansible-runner worker）
```

- 控制平面只連得到 hop，送到 exec 的工作經由 mesh 路由。
- 送出工作時，再以 mTLS 連到 exec 的 control service（`tls: work`），憑證檢查 receptor node ID。
- exec 的 `ansible-runner` work type 要求工作簽章（`verifysignature: true`）。
- 工作內容由 `internal/runner.Transmit` 產生，結果交給 `internal/runner.Process` 解析。

## 執行

```sh
./gen-certs.sh                 # 產生 certs/（CA、playcue/hop/exec 憑證、簽章金鑰）
docker compose up -d --build   # 或 podman compose
go build -o receptor-poc .

./receptor-poc submit -certs certs -data-dir data
```

## 驗證的情境

| 情境 | 指令 | 結果 |
| --- | --- | --- |
| 經由 hop、mTLS、簽章送出 | `submit` | 12 個 event，`successful`、rc 0；release 後兩端都沒有殘留的 unit |
| 簽章金鑰不對 | `submit -sign-key=wrong_private.pem` | exec 拒絕：`could not verify signature: crypto/rsa: verification error` |
| 沒有簽章 | `submit -sign-key=` | exec 拒絕：`could not verify signature: signature is empty` |
| 送出工作不用 TLS | `submit -no-work-tls` | `insecure connection to secure service`，unit 為 Failed |
| 執行中斷線 | `submit -pause 25`，期間停掉 hop 10 秒 | job 在 exec 上繼續執行，hop 恢復後結果補齊，`successful` |
| 控制平面當掉後接續 | `submit -pause 20 -exit-after 8`，再 `resume -unit <ID>` | 以同一個 data dir 重新啟動，從頭讀到 14 個 event 與 artifacts，`successful` |
| 取消 | `submit -pause 30 -cancel-after 8` | worker 回報 `canceled`（rc 254），串流有 eof，unit 為 Canceled |

## 清除

```sh
docker compose down
docker rmi playcue-poc-exec:latest
rm -rf certs data receptor-poc
```
