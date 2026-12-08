# 0024. 驗證器鏈、PostgreSQL session 與以 Fetch Metadata 防 CSRF

- 狀態：已採用
- 日期：2026-12-08

## 脈絡

API 要支援數種憑證，之後還會增加（見 `docs/design/scope.md`「為之後加入 OAuth2 與 feature flags 預留」）。

- **憑證種類**：
  - `ansible.platform` 與 `awx.awx` 預設以 HTTP Basic 驗證，每個請求都帶帳號密碼。
  - awxkit（`awx` CLI）可以改用 session 登入。
  - 之後會加入 personal access token、OAuth2 bearer token、LDAP 與 OIDC。
- **awxkit 的 session 登入流程**（AWX 的 `awxkit/api/client.py`）：
  - 先以 GET 取得 API 根路徑，讓伺服器設定 `csrftoken` cookie。
  - 再以表單 POST `<api base>/login/`（`username`、`password`、`next`）。寫入請求帶 `X-CSRFToken`（取自 cookie）與 `Referer`。
  - 跟著 302 轉址，並從回應的 `X-API-Session-Cookie-Name` header 取得 session cookie 的名稱。API base 為 `/api/controller/` 而找不到 cookie 時，改用 `gateway_sessionid`。
- **`ansible.platform` 的流程**：建立連線時先不帶憑證 GET `/api/gateway/v1/`，之後每個請求都帶 Basic 或 Bearer。兩個 collection 都使用 cookie jar，伺服器設定的 cookie 會被帶回來。
- **AWX 的行為**（DRF）：
  - 驗證依序嘗試 JWT（平台閘道）、session、Basic。
  - 沒有憑證時回 401，`detail` 為 `Authentication credentials were not provided. To establish a login session, visit /api/login/.`，並帶 `WWW-Authenticate: Bearer realm=api authorization_url=/api/o/authorize/`。AWX 刻意不回 `Basic`，避免瀏覽器跳出帳密對話框並記住帳密。
  - Basic 的憑證錯誤時直接回 401（`Invalid username/password.`），不再嘗試其他方式。
  - session 驗證的寫入請求要通過 Django 的 CSRF 檢查（cookie 加 `X-CSRFToken` header；HTTPS 時另外檢查 `Origin`／`Referer`），失敗回 403 `CSRF Failed: ...`；Basic 與 token 不檢查。
  - 有效的 session 每個請求都把閒置逾時重設為 `SESSION_COOKIE_AGE`（預設 1800 秒），並回傳 `Session-Timeout` header。
  - `/api/`、`/api/v2/` 根路徑與 `ping` 不需要驗證。
- **django-ansible-base 的 `SessionAuthentication`**：challenge 為 `Session`。
- **部署方式**：Playcue 是單一服務，controller API 與 gateway API 共用同一份使用者資料，也應共用同一個 session。控制平面多副本、無狀態，只依賴 PostgreSQL（ADR 0002）。
- **Go 標準函式庫**：Go 1.25 起提供 `http.CrossOriginProtection`，依 `Sec-Fetch-Site`，或 `Origin` 與 `Host` 的比對，拒絕跨來源的寫入請求，不需要 token。所有主要瀏覽器自 2023 年起都會送出 `Sec-Fetch-Site`。

## 考慮過的選項

### session 的儲存

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | PostgreSQL 的 `sessions` 表，cookie 是隨機 token，資料庫只存 token 的 SHA-256 | 任一副本都能驗證；可以立即撤銷（登出、刪除使用者）；不增加外部相依；資料庫外洩時無法直接拿 token 登入 | 每個以 session 驗證的請求都要查詢資料庫；要定期清除過期資料 |
| B | 簽章的 cookie（session 內容放在 cookie 中） | 不需要查資料庫 | 無法在伺服器端撤銷；要管理並在副本之間共用簽章金鑰 |
| C | Redis 等外部快取 | 查詢快 | 增加外部相依，違反 ADR 0002 |

### CSRF

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | `http.CrossOriginProtection`（Fetch Metadata 與 Origin） | 不需要 token，也不需要發 cookie；標準函式庫維護 | 只靠瀏覽器送出的 header，2023 年以前的瀏覽器在缺少 `Origin` 時無法判斷；與 Django 的 token 機制不同 |
| B | 沿用 Django 的 double-submit token（`csrftoken` cookie 加 `X-CSRFToken` header） | 與 AWX 相同，awxkit 會送出 header | 要自行實作 token 的遮罩與比對；要發 cookie；在 HTTPS 下還要另外檢查 `Referer` |

### 嘗試的順序

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | 先看 `Authorization` header（Basic，之後加上 token），再看 session cookie | 客戶端明確帶的憑證優先；cookie jar 中殘留的 session 不會讓帶 Basic 的寫入請求意外受到 CSRF 檢查 | 與 AWX 的順序不同 |
| B | 與 AWX 相同，先看 session 再看 Basic | 行為一致 | 同時帶兩者時，以 session 驗證並要求 CSRF，帶 Basic 的客戶端可能被擋 |

## 決策

### 驗證器鏈（`internal/auth`）

- **驗證器的結果**：每種憑證各是一個驗證器，依序嘗試。每個驗證器有三種結果：
  - 沒有這種憑證：交給下一個驗證器。
  - 驗證成功：回傳使用者與驗證方式。
  - 憑證錯誤：回傳 401 或 403 的錯誤，不再嘗試後面的驗證器，與 DRF 相同。
- **順序**：採用選項 A，先 Basic、後 session。之後的 personal access token 與 OAuth2 bearer token 也讀 `Authorization` header，排在 session 之前。
- **由 API 層套用**：每個 API 請求都經過驗證器鏈，結果放在 request 的 context。
  - endpoint 預設需要驗證，只有標為匿名的 endpoint（根路徑、ping）允許沒有憑證。
  - 憑證錯誤時，即使是匿名 endpoint 也回錯誤，與 DRF 相同。
  - 驗證先於方法檢查：沒有憑證時，不支援的方法也回 401，不是 405。
- **401 的格式**：
  - controller API：與 AWX 相同，`detail` 後面加上 ` To establish a login session, visit /api/login/.`。`WWW-Authenticate` 為 `Bearer realm=api`；還沒有 OAuth2，所以不帶 `authorization_url`。
  - gateway API：`detail` 只有 DRF 的訊息，`WWW-Authenticate` 為 `Session`（django-ansible-base 的 challenge）。
  - 兩者都不回 `Basic`，理由與 AWX 相同。
- **Basic**：
  - 錯誤訊息與 DRF 相同（`Invalid basic header. ...`、`Invalid username/password.`）。
  - 執行期設定 `AUTH_BASIC_ENABLED`（預設 true）為 false 時，視為沒有這種憑證。
  - Basic 驗證不建立 session、不更新 `last_login`，與 Django 相同。
- **log**：驗證失敗（Basic 與登入）記 warning，內容是帳號、驗證方式與來源位址，不記密碼。

### session

- **儲存**：採用選項 A，存在 PostgreSQL。
  - token 是 32 位元組的 `crypto/rand`，以 base64url 編碼放在 cookie。
  - `sessions` 表只存 token 的 SHA-256、使用者與到期時間。刪除使用者時一併刪除 session。
- **cookie**：
  - 名稱為 `playcue_sessionid`。登入的回應帶 `X-API-Session-Cookie-Name`，awxkit 依這個 header 找 cookie。
  - 屬性：`Path=/`、`HttpOnly`、`SameSite=Lax`、`Max-Age` 等於閒置逾時。
  - `Secure` 預設開啟，與 AWX 相同。啟動設定 `--session-cookie-secure=false` 可以關閉，給以 HTTP 測試的環境使用。Python 的 cookie jar 不會在 HTTP 連線送出 `Secure` 的 cookie。
- **逾時**：
  - 閒置逾時沿用 AWX 的執行期設定 `SESSION_COOKIE_AGE`（預設 1800 秒，最少 60 秒）。上限沿用 AWX 的 3e10 秒，但 Go 的 `time.Duration` 最多約 292 年（約 9.2e9 秒），超過時以 292 年計算。
  - 以 session 驗證的請求會延長到期時間，並回傳 `Session-Timeout` header。
  - 為了避免每個請求都寫入資料庫，剩餘時間少於逾時減 60 秒時才延長，同時重送 cookie。因此實際的閒置逾時最多短 60 秒。
  - 是否延長由資料庫以自己的時間判斷，與到期時間的基準相同，不受副本時鐘誤差影響。
  - 延長在 CSRF 檢查之後：被拒絕的請求不延長 session。
- **登入**：`POST /api/login/`（也接受 `/api/controller/login/`）。
  - 接受表單或 JSON 的 `username`、`password`、`next`。
  - 成功時：
    - 建立新的 session，舊 cookie 的 session 一併刪除。
    - 更新 `last_login`，記 info log。
    - 302 轉址到 `next`。`next` 只接受同站的路徑，否則轉到 `/api/`，與 Django 檢查 `next` 的目的相同。
  - 失敗時回 401 `{"detail": "Invalid username/password."}`，帶與 controller API 相同的 `WWW-Authenticate`。AWX 回 HTML 表單，Playcue 沒有 UI，改回 JSON。
  - `GET` 回 405（AWX 回登入表單）。
- **登出**：`GET` 或 `POST /api/logout/`（也接受 `/api/controller/logout/`），刪除 session、讓 cookie 失效，轉址到 `next` 或 `/api/`。AWX 為了相容保留 GET，這裡相同；但瀏覽器以 `Sec-Fetch-Site` 標示為跨站的 GET 回 403，避免其他網站以連結或圖片強制登出。直接輸入網址與非瀏覽器的客戶端不受影響。`HEAD` 是安全方法，不接受（405）。
- **gateway API**：`login/`、`logout/`、`session/` 使用同一個 session，在 gateway API 的身分端點中提供。
- **清除**：過期的 session 不能再用於驗證。資料列由 `worker` 角色定期刪除，因為定期維護屬於 worker（ADR 0008）。

### CSRF

- **做法**：採用選項 A，`http.CrossOriginProtection`。
  - 只檢查以 session 驗證的請求，以及登入、登出的 POST（GET 登出另外拒絕跨站的請求，見上文）。Basic 與 token 不檢查，與 AWX 相同。
  - GET、HEAD、OPTIONS 不檢查。
  - 失敗時回 403，`detail` 以 DRF 的 `CSRF Failed: ` 開頭。
- **與 awxkit 的相容**：Playcue 不發 `csrftoken` cookie。awxkit 送出的 `X-CSRFToken` 是空值，不影響結果。非瀏覽器的客戶端不帶 `Sec-Fetch-Site` 與 `Origin`，會被放行。

## 後果

- 驗證器鏈的介面讓之後的 token、OAuth2、LDAP（以帳密登入時）只是多一個驗證器或登入方式，不需要改 API 層。
- endpoint 預設需要驗證；新增匿名 endpoint 時要明確標示。API 根路徑在 controller API 與 gateway API 的身分端點中加入時，要標為匿名。
- 驗證會增加資料庫查詢，執行期設定目前沒有快取：
  - 以 session 驗證的每個請求：讀取 `SESSION_COOKIE_AGE`、查詢 session、查詢使用者；需要延長時再多一次 UPDATE。
  - 以 Basic 驗證的每個請求：讀取 `AUTH_BASIC_ENABLED`、查詢使用者，以及一次密碼雜湊。

  之後若成為瓶頸，再合併查詢，或為設定與 session 加上短暫的快取。
- `Origin` 與 `Host` 不一致的部署（例如反向代理改寫了 `Host`），session 的寫入請求會被拒絕。之後要提供信任來源的設定（相當於 AWX 的 `CSRF_TRUSTED_ORIGINS`）。
- 尚未實作：
  - `SESSIONS_PER_USER`（同時登入數上限）。
  - 修改密碼時讓該使用者的 session 失效：`internal/auth` 提供刪除某個使用者所有 session 的方法，由修改密碼的 endpoint 呼叫。
  - AWX 登入時設定的 `userLoggedIn` cookie（給 UI 用）。
  - gateway API 的 `login/`、`logout/`、`session/`：在 gateway API 的身分端點中提供。
- 與 AWX 的差異：
  - 驗證順序（header 優先）。
  - CSRF 的做法（不發 token）。
  - 登入失敗回 JSON 的 401，`GET` 登入回 405。
  - 登出不接受 `HEAD`。
  - `SESSION_COOKIE_AGE` 超過約 292 年時以 292 年計算。
  - cookie 名稱。

  這些在相容測試中若造成問題，再個別調整。
