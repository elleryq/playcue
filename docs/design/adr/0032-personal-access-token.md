# 0032. personal access token：只存雜湊，scope 由 API 框架統一檢查

- 狀態：已採用
- 日期：2026-12-13

## 脈絡

CLI、CI 與 collection 需要可以單獨撤銷、不必儲存密碼的憑證。[ADR 0003](0003-api-compatibility-scope.md) 決定提供 `tokens`，資料模型一開始就有 `scope` 與可為空的 `application`；[ADR 0024](0024-authenticator-chain-session-csrf.md) 決定 token 的驗證器排在 session 之前。

公開的上游有兩個參考：

- **AWX 24.6.1**（Apache-2.0，最後一個含 token 的版本；之後移到平台閘道）：controller API 的 `tokens/`、`users/<id>/tokens/`、`personal_tokens/`。token 是沒有 application 的 OAuth2 access token，值是 30 個字元，以明文存在資料庫。
- **django-ansible-base**（DAB，Apache-2.0）的 `ansible_base/oauth2_provider`：gateway API 的 `tokens/`，資料庫存 SHA-256。

客戶端的用法：`awx.awx` 以 POST `tokens/` 取得 token（`description`、`application`、`scope`），結束時以 DELETE 撤銷；請求帶 `Authorization: Bearer <token>`。

## 考慮過的選項

token 的值與儲存方式：

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | 固定的前綴加隨機值，資料庫存 SHA-256 | 資料庫外洩時不能直接使用；前綴讓掃描外洩憑證的工具認得出來；可以用索引查詢 | 遺失後不能再取得 |
| B | 同 AWX，存明文 | 最簡單 | 讀得到資料庫或備份的人可以冒用所有使用者 |
| C | 以 argon2id 雜湊，同密碼 | 猜測的成本高 | 每個請求都要計算；值本身已經有足夠的隨機性，不需要 |

在哪裡檢查 scope：

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | 註冊端點的框架（`endpoint.Register`）依請求方法檢查 | 新增的端點自動受限，不會遺漏 | 只能依方法區分 |
| B | 每個端點自行檢查，同 DRF 的 permission class | 可以個別調整 | 遺漏時 `read` 的 token 可以寫入 |

## 決策

兩者都採用 A。

### token

- **值**是 `playcue_pat_` 加上 `crypto/rand` 的 `rand.Text()`（base32，至少 128 位元）。只在建立的回應中出現一次，之後的回應是遮蔽的字串（controller API `************`，gateway API `$encrypted$`，各同上游）。
- **`tokens` 表**存 SHA-256、使用者、scope、說明、到期時間與最後使用時間。`application_id` 目前都是 NULL，加入 OAuth2 application 時再加外鍵。
- **有效期間**由設定 `OAUTH2_PROVIDER` 的 `ACCESS_TOKEN_EXPIRE_SECONDS` 決定，建立時計算，之後修改設定不影響既有的 token。預設 1000 年，同 AWX，也是上限。
  - AWX 的其他 key 屬於 OAuth2 application，目前寫入時拒絕；讀取時忽略，之後的版本加入 key 時，滾動升級或回退中的舊版仍讀得到有效秒數。
  - 資料庫中的有效秒數不合格時，建立 token 失敗（500），不改用預設值：預設值是最寬鬆的，退回去會讓管理者設定的限制失效。
- **`last_used`** 最多每分鐘更新一次，避免每個請求都寫入資料庫。
- worker 每 10 分鐘刪除過期的 token，與 session 相同。

### 修改密碼時的 token

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | 不撤銷，同 AWX | 換密碼不影響 CI | 帳號外洩時，重設密碼擋不住已經建立的 token |
| B | 管理者重設別人的密碼時撤銷他所有的 token，自己修改時不撤銷 | 處理外洩的帳號時一次完成；定期換密碼不影響 CI | 使用者只是忘記密碼時，也要重新建立 token |
| C | 一律撤銷 | 最安全 | 每次換密碼都要重建 CI 的 token |

採用 B。撤銷與修改密碼在同一個交易中，不論原本的密碼是否相同。controller API 沒有修改密碼的請求（`password` 是空字串或 `$encrypted$`）不撤銷。

### 驗證之後撤銷的憑證

驗證在讀取請求內容之前。送出請求的人可以停在內容中間，等管理者重設密碼或撤銷 token 之後再送完；不處理的話，這個請求仍以原本的憑證建立 token，或把密碼改回去。

- **寫入前重新確認憑證**：建立 token，以及經過 `identityapi` 的身分寫入（使用者、角色、角色的指派），在交易中鎖住使用者之後確認這次請求的憑證還有效，無效時回 401（與操作期間使用者被刪除相同）：
  - token、session：資料列還在而且沒有過期，鎖到交易結束，撤銷要等寫入完成。token 的 scope 要仍包含 `write`，被改成 `read` 時也是 401。
  - Basic：密碼的版本沒有改變。`users.password_version` 每次修改密碼加 1（重新雜湊同一個密碼不算），驗證時與雜湊在同一個查詢中讀出。
  - 鎖的順序是使用者、session 或 token，與修改密碼時刪除它們相同。
- **讀取請求的上限**：`http.Server.ReadTimeout` 為 1 分鐘。其他寫入（例如修改組織）不重新確認，撤銷之後最多再完成 1 分鐘內開始的請求。

### 驗證

- 順序是 Basic、token、session。token 不檢查 CSRF、不建立 session、不更新使用者的 `last_login`。
- token 不存在、已過期、已撤銷或格式不正確時，一律回 401 `Invalid token.`，不區分原因，也不退回 session。匿名的端點也一樣，與 Basic 錯誤時相同。AWX 會把錯誤的 token 視為沒有憑證，匿名的端點因此回 200。
- 只支援 `Bearer`。DAB 另外支援 `Token`，是給 ansible-galaxy 用的，Playcue 沒有這個用途。

### scope

- 只有 `read` 與 `write`，`write` 包含 `read`，預設是 `write`。DAB 另外有 `openid`、`roles`，屬於 OIDC provider，這裡回 400。
- `read` 的 token 只能用 GET、HEAD、OPTIONS，其他方法回 403。檢查在方法是否支援（405）與物件權限之前，同 DRF。因此 `read` 的 token 也不能建立、修改或撤銷 token。OPTIONS 不列出寫入的方法。
- scope 只會縮小權限；能做什麼仍由使用者的角色決定。

### 端點

| 路徑 | controller API | gateway API |
| --- | --- | --- |
| `tokens/`、`tokens/<id>/` | 讀寫 | 讀寫 |
| `users/<id>/tokens/`、`personal_tokens/` | GET、POST | GET（同 DAB） |

- **可見範圍**：自己的 token；superuser 與 Platform Auditor 看得到全部。使用者之下的子端點也套用這個範圍，DAB 沒有。
- **修改與撤銷**：自己的，或是 superuser。
- **只能替自己建立**。對其他使用者的子端點 POST 回 403，superuser 也一樣。AWX 會忽略路徑中的使用者，建立發出請求的人的 token，容易誤會。
- `personal_tokens/` 列出路徑中的使用者的 token；AWX 一律列出發出請求的人的。
- **PUT 沒有 `scope` 時保留原本的值**。設回預設值會讓 `read` 的 token 變成 `write`。
- `application` 只接受 null，其他值的錯誤是物件不存在。controller API 的詳細頁與 `personal_tokens/` 忽略它，OPTIONS 也列為唯讀，同 AWX。`refresh_token` 一律是 null。
- 還沒有 application 時不提供 `authorized_tokens/`。

## 後果

- 讀得到資料庫或備份的人不能使用其中的 token。遺失 token 的值時只能重新建立。
- 預設的有效期間等於不會過期。需要限制時由管理者修改設定。
- **自己修改密碼不會撤銷 token**（session 會）。因為外洩而自己換密碼時，要另外撤銷 token。刪除使用者時 token 一併刪除。
- 重設密碼或撤銷 token 之後，不能再以原本的憑證取得新的 token 或修改身分資料。其他寫入在 1 分鐘內仍可能完成。
- 讀取整個請求超過 1 分鐘的客戶端會失敗。目前的請求內容上限是 10 MiB，之後有上傳大檔案的端點時要另外決定。
- 鎖的順序是使用者、token：建立與修改 token 前先以 `FOR SHARE` 鎖住使用者。建立 token 與身分寫入多一次查詢。
- `write` 的 token 可以再建立其他 token，所以撤銷外洩的 token 之後，要檢查同一個使用者的其他 token。
- 每個帶 token 的請求多兩次查詢（token 與使用者）。
- LDAP、OIDC 的使用者能不能建立 token（AWX 的 `ALLOW_OAUTH2_FOR_EXTERNAL_USERS`），在加入這些驗證方式時決定。
- token 的建立與撤銷要記入 activity stream，由 #25 處理。
- 加入 OAuth2 application 時沿用同一個資料表與驗證器，要另外決定 refresh token 與其他 scope。
