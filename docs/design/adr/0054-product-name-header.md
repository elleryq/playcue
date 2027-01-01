# 0054. X-API-Product-Name 為 Playcue，不送 X-API-Product-Version

- 狀態：已採用
- 日期：2027-01-01

## 脈絡

AWX 的每個 API 回應都帶 `X-API-Product-Name`（`AWX` 或 `Red Hat Ansible Automation Platform`），已驗證的請求另外帶 `X-API-Product-Version`。playcue 目前只有 `X-API-Node` 與 `X-API-Time`。

`awx.awx` 24.6.1 的模組在第一個回應檢查這兩個 header：

- 沒有 `X-API-Product-Version` 時不檢查，也不看名稱。
- 有版本時，名稱不是 `AWX` 就警告 `You are using the awx version of this collection but connecting to ...`；名稱是 `AWX` 時比對主版本，不同時也警告。
- 都只是警告，不影響執行，但每個模組都會出現一次。

awxkit 24.6.1 的 API 與 CLI 客戶端、`ansible.platform` 的模組沒有讀取這兩個 header。playcue 的版本可以從 `ping/` 取得。

## 考慮過的選項

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | 名稱 `Playcue`，不送版本 | 據實表明身分；`awx.awx` 不警告 | 與 AWX 不同，少一個 header |
| B | 名稱 `Playcue`，也送版本 | header 與 AWX 一致 | `awx.awx` 的每個模組都警告 |
| C | 名稱 `AWX`，版本 `24.6.1` | 沒有警告 | 冒充 AWX，客戶端可能因此使用 playcue 沒有的功能，也無法分辨問題來自哪一個產品 |
| D | 都不送（目前的做法） | 不必修改 | 客戶端無法從回應分辨連到什麼 |

## 決策

採用 A。

- `X-API-Product-Name: Playcue` 的範圍與 `X-API-Node` 相同：每個 API 回應都有，包含匿名的請求與錯誤的回應。AWX 也對匿名的請求送出名稱。
- 不送 `X-API-Product-Version`。版本以 `ping/` 的 `version` 為準。

## 後果

- 使用 `awx.awx` 時不會因為產品或版本而出現警告，也就不會提醒使用者 collection 的版本是否合適；相容的版本由文件與 `test/compat/collections` 說明。
- 以名稱等於 `AWX` 判斷功能的客戶端會把 playcue 當成其他產品。
- collection 之後的版本改為只有名稱時也檢查，或有客戶端需要從 header 取得版本時，要重新檢討。相容測試升級 collection 時確認沒有出現警告。

## 參考資料

- [AWX 送出 header 的位置（generics.py）](https://github.com/ansible/awx/blob/24.6.1/awx/api/generics.py)
- [awx.awx 的檢查（controller_api.py）](https://github.com/ansible/awx/blob/24.6.1/awx_collection/plugins/module_utils/controller_api.py)
