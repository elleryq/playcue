# 0022. 列表查詢參數：沿用 django-ansible-base 的語意，關聯條件以 EXISTS 組成

- 狀態：已採用
- 日期：2026-12-07

## 脈絡

controller API 與 gateway API 的列表端點都用同一組 filter backend：[django-ansible-base](https://github.com/ansible/django-ansible-base) 的 `TypeFilterBackend`、`FieldLookupBackend`、`OrderByBackend`，加上 DRF 的 `SearchFilter`。分頁則是 AWX 的 `Pagination` 與 django-ansible-base 的 `DefaultPaginator`，兩者都以 DRF 的 `PageNumberPagination` 為基礎。

客戶端實際依賴這些行為：

- `ansible.platform` 的 `get_one` 以 `?or__id=N&or__name=N` 查詢物件，名稱中有 `++` 時改用 named URL（`teams/<name>++<organization>/`）。
- `awx.awx` 也以欄位篩選與 named URL 查詢物件。
- 列表回應必須有 `count`、`next`、`previous`、`results`。

[ADR 0013](0013-postgresql-access.md) 已決定由自寫的元件依欄位白名單把查詢參數轉成參數化的 SQL，並要求之後 RBAC 的可見範圍可以加在同一個查詢中。本 ADR 決定這個元件支援的範圍、跨關聯條件的 SQL 寫法，以及與 Django 不同之處。

## 考慮過的選項

跨關聯的條件（例如 `organization__name=x`、`teams__name=x`）：

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | 與 Django 相同，以 JOIN 加上 `DISTINCT` | 語意與 Django 完全相同 | 多個條件時 JOIN 的組合複雜；`DISTINCT` 與排序、分頁、`count` 互相牽制；RBAC 的條件也要配合 JOIN |
| B | 每個條件各自是一個 `EXISTS` 子查詢 | 每個條件獨立，可以任意以 AND、OR、NOT 組合；不會產生重複的列，不需要 `DISTINCT`；RBAC 的條件也只是多一個 `EXISTS` | 少數情況的語意與 Django 不同（見「決策」） |
| C | 只支援本地欄位 | 最簡單 | named URL（`organization__name`）與常見的跨關聯篩選無法使用 |

## 決策

採用 B。

### 套件

- `internal/query`：資源以 `Schema` 宣告可以篩選、排序與搜尋的欄位（白名單），`Parse` 把查詢參數解析成條件，`Select`／`Count` 組出 SQL 與參數。不依賴 pgx，也不執行查詢。
- `store.List`／`store.Count`：執行查詢，把資料列對應到 struct。
- `internal/api/resource`：列表、詳細頁、建立、更新、刪除與關聯子端點的 HTTP 層，controller API 與 gateway API 共用。詳細頁、named URL 與子端點都透過資源的同一個 `List` 查詢。
- 可見範圍（RBAC）由資源的 `Visible` 提供條件，框架統一套用在列表、詳細頁、named URL、子端點的父物件與子物件，以及 associate 的對象，資源的 `List`／`Count` 不需要自行處理。associate 的對象看不到時，與不存在相同回 400，不透露物件是否存在。

### 支援的查詢參數

與 `FieldLookupBackend` 等相同的部分：

- lookup：`exact`、`iexact`、`contains`、`icontains`、`startswith`、`istartswith`、`endswith`、`iendswith`、`regex`、`iregex`、`gt`、`gte`、`lt`、`lte`、`in`、`isnull`。
- 前綴 `or__`、`not__`、`chain__`；同一個參數出現多次時以 AND 結合；`pk` 等同 `id`。
- 值的轉換與錯誤訊息比照 Django：整數、布林（`true`／`1`／`t`）、時間、外鍵（`null`／`none` 為 NULL）；`__in` 以逗號分隔。不合法的 UTF-8 換成 U+FFFD；含 NUL 字元時回 400。
- 同一個參數出現多次時，`search`、`type`、`order_by`、`page`、`page_size` 取最後一個值（Django 的 `QueryDict.get`）。
- 保留名稱（`page`、`page_size`、`order_by`、`search`、`type`、`count_disabled` 等）不當作欄位。
- `search`：每個詞要符合任一個搜尋欄位（`icontains`），所有的詞都要符合；分詞規則同 DRF 的 `search_smart_split`。
- `order_by`（或 `order`）：以逗號分隔，`-` 表示遞減，後面接資源的預設排序。
- `type`：資源的 type 不在清單中時沒有結果。
- 錯誤：欄位不存在、值不正確等回 400 `{"detail": ...}`；`Private` 欄位（例如密碼）回 403 `{"detail": "Filtering on field password is not allowed."}`。

### 與 Django 不同之處

- **多值關聯上的多個條件**：每個條件各自是一個 `EXISTS`，不要求符合同一個關聯物件。這等同 Django 的 `chain__`，所以 `chain__` 與一般條件的結果相同。
- **經過關聯的 `isnull=true`**：以「不存在非 NULL 的值」表示。to-one 關聯與 Django 相同；to-many 關聯中有多個關聯物件且只有部分為 NULL 時，Django 會算符合，這裡不算。
- **排序**：不能經過或停在 to-many 關聯（Django 會因此產生重複的列），回 400。依外鍵排序（例如 `order_by=organization`）時以關聯物件的 id 排序，Django 則使用關聯模型的預設排序（例如組織的 name）。排序的最後一律加上 `id`，讓分頁穩定。
- **正規表示式**：`regex`／`iregex` 使用 PostgreSQL 的語法，不是 Python 的；語法錯誤回 400。
- **不支援**：`__search`（跨關聯搜尋）、`__int`、JSON 欄位的路徑篩選、多型資源的 `type`。`role_level` 等到 RBAC 實作時再處理。不支援的參數一律回 400，不會被忽略。

### 分頁與回應

- 每頁筆數：controller API 預設 25（AWX），gateway API 預設 50（django-ansible-base 的預設值），上限都是 200。`page=last`、`count_disabled` 與 DRF 相同；頁碼不正確或超出範圍時回 404 `{"detail": "Invalid page."}`。
- `next`／`previous` 是相對路徑，查詢參數依名稱排序（DRF `replace_query_param` 的行為）。gateway API 的 `previous` 在第 1 頁時不帶 `page`（`DefaultPaginator`）。
- 驗證錯誤的格式與 DRF 相同；不屬於特定欄位的錯誤，controller API 用 `__all__`（AWX 的 `NON_FIELD_ERRORS_KEY`），gateway API 用 DRF 預設的 `non_field_errors`。
- 物件不存在回 404 `{"detail": "Not found."}`；建立成功回 201 並以物件的 `url` 為 `Location`。

### Named URL

格式與 AWX 相同（`awx/main/utils/named_url_graph.py`）：節點之間以 `++` 連接，同一節點的欄位以 `+` 連接，值中的 `+` 寫成 `[+]`，`;/?:@=&[]` 以百分比編碼。關聯不存在的段落是空字串。資源以欄位路徑宣告格式，例如 team 為 `<name>++<organization__name>`，查詢時依欄位型別轉成一般的篩選條件，轉換失敗時回 404。正整數的 key 一律視為 id。

格式是扁平的段落清單，無法表示 AWX 中「巢狀節點為空時整棵子樹都略過」的情況（例如 workflow node 的 workflow job template 為 null）。目前的資源用不到，需要時再擴充。

## 後果

- 新增資源時只需宣告 `Schema`、`List`／`Count` 與 `Render`，篩選、排序、分頁、named URL 與子端點都由共用的程式處理。
- 白名單以外的欄位一律不能篩選或排序，不會因為新增資料表欄位而意外開放查詢。
- 跨關聯條件以 `EXISTS` 組成，資料量大時要靠關聯欄位的索引；新增資料表時要為外鍵與中介表建立索引。
- 上面列出的語意差異在相容測試（`ansible.platform`、`awx.awx`）中若造成問題，再個別調整。
- gateway API 的每頁筆數與非欄位錯誤的 key 採用上游函式庫的預設值，以相容測試確認。
