# 0038. gateway 的帳號唯一性只對能設定帳號的 actor 在欄位驗證中檢查

- 狀態：已採用
- 日期：2026-12-25

## 脈絡

DRF 以 `UniqueValidator` 在欄位驗證中檢查帳號的唯一性：帳號已存在時與其他欄位錯誤一起回 400，而且不會呼叫 `validate_username`。DAB 的 `validate_username` 限制只有管理者能改帳號（403）。playcue 原本在寫入時才以 constraint 檢查唯一性，所以非管理者把帳號改成已存在的帳號時回 403，帳號重複又有其他欄位錯誤時第一次只回其他欄位的錯誤（#67）。

照 DRF 的順序，所有使用者都能修改自己，任何持有 write 權限的一般成員送出 `PATCH users/<自己>/ {"username": "X"}`：

- X 已存在時回 400（`A user with that username already exists.`）
- X 不存在時回 403（`Username updates are restricted to administrators.`）

這是不受可見範圍限制、不寫入也不留下稽核紀錄的帳號列舉管道，包括 `ORG_ADMINS_CAN_SEE_ALL_USERS` 為 false 時看不到的使用者。修改前一律回 403，沒有這個管道。專案已經避免從登入的時間差猜出帳號是否存在（ADR 0023、#85）。

controller API 依 AWX 的 `update_filter`，非管理者在欄位驗證之前就回 403，沒有這個問題。

## 考慮過的選項

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | 只對能設定帳號的 actor（修改時能管理 target，建立時已通過建立使用者的權限）在欄位驗證中查詢唯一性；其他 actor 不查詢，由 `validate_username` 回 403 | 不能藉此列舉帳號；管理者得到與 DRF 相同的回應 | 非管理者送出已存在的帳號時回 403，DRF 回 400 |
| B | 與 DRF 相同，對所有 actor 查詢 | 完全相容 | 一般成員可以列舉所有帳號 |
| C | 維持寫入時才檢查 | 不用修改 | 管理者的回應也與 DRF 不同（#67） |

## 決策

採用 A。

- gateway 的 `userInput` 在格式檢查之後、`checkFields` 之前，對能設定帳號的 actor 以 `identity.Service.UsernameTaken` 查詢（修改時排除自己）。帳號已存在時與其他欄位錯誤一起累積，並且不檢查帳號的權限；其他欄位的權限照常檢查。
- 不能設定帳號的 actor 不查詢，帳號存不存在都由 `checkFields` 回同樣的 403。
- 查詢不套用可見範圍：能設定帳號的 actor 寫入時本來就會碰到 constraint。寫入時仍以 constraint 檢查，同時進行的寫入以它為準。

## 後果

- 非管理者把帳號改成已存在的帳號時回 403，與 DRF 的 400 不同。這是刻意的差異。
- 之後在其他地方檢查唯一性（例如 controller API，或其他有唯一欄位的資源）時，要先確認 actor 能設定該欄位，再查詢。
- `UsernameTaken` 的註解註明呼叫端要先確認權限。
