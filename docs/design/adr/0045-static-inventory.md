# 0045. 靜態 inventory：host 與 group 的權限來自 inventory，變數依 PyYAML 的規則解析，寫入時鎖住 inventory

- 狀態：已採用
- 日期：2026-12-26

## 脈絡

執行 job 與 ad hoc command 需要 inventory（#57）。v0.4 只需要手動維護的靜態 inventory，並以 `awx.awx` 的 `inventory`、`host`、`group` 模組建立；動態的 inventory source、smart 與 constructed inventory 不在範圍內。

AWX 的做法：

- host 與 group 不是可以指派角色的物件，權限來自 inventory。
- 變數以原文（YAML 或 JSON）保存，以 PyYAML 解析。
- host 與 group 的名稱在同一個 inventory 中不可重複、group 不可形成循環，這些檢查與寫入之間沒有鎖。
- 刪除 inventory 是非同步的工作（202）；刪除 group 時一併刪除只屬於它的 host 與子 group。

權限依 ADR 0025，稽核依 ADR 0033，關聯的篩選依 ADR 0037。組織的 `max_hosts` 在 ADR 0028 中只保存，等 inventory 實作後生效。

## 考慮過的選項

同時修改同一個 inventory：

| 選項 | 優點 | 缺點 |
| --- | --- | --- |
| 只靠 unique constraint | 寫入可以並行 | 擋不住 host 與 group 同名，也擋不住兩個請求合起來形成的循環 |
| serializable 交易 | 不需要自己設計鎖 | 衝突時要重試整個請求，與目前以鎖保護的寫入流程不一致 |
| 寫入時鎖住 inventory | 所有檢查都不會競爭，鎖的順序單純 | 同一個 inventory 的寫入依序執行 |

變數的解析：

| 選項 | 優點 | 缺點 |
| --- | --- | --- |
| 直接使用 Go 的 YAML 套件 | 最簡單 | 依 YAML 1.2 為主的規則，`yes`、`0644`、`22:30` 等值與 ansible 讀到的不同 |
| 以 Go 的套件解析語法，沒有引號的值依 PyYAML 的規則判斷型別 | 與 ansible 一致 | 要自己維護型別的規則 |
| 原文交給 ansible 解析 | 不必解析 | 寫入時無法檢查，錯誤到執行 job 時才出現 |

## 決定

### 資源與權限

- `inventories`、`hosts`、`groups` 各一個資料表，成員關係是 `group_hosts` 與 `group_children`。
- inventory 必須屬於組織（AWX 允許 null）；刪除組織時一併刪除並記錄。`kind` 只接受空字串（null 視為空字串），`host_filter` 只接受空值。
- 可以指派角色的只有 inventory。看得到 inventory 就看得到它的 host 與 group；host 與 group 的所有寫入都需要 `change_inventory`。移動 inventory 到其他組織需要新組織的 `add_inventory`。
- 內建角色為 Inventory Admin、Use、Adhoc、Update、Read，以及 Organization Inventory Admin。Inventory Read 是 Playcue 加上的：沒有它就無法只給檢視的權限。
- host 與 group 建立之後不能移到其他 inventory（403，同 AWX）。

### 寫入

- 修改 host、group 與成員關係時，先以 `FOR NO KEY UPDATE` 鎖住 inventory，再檢查名稱與循環。host 與 group 共用名稱。
- 新增 host 時檢查組織的 `max_hosts`，規則同 AWX（同名的 host 在組織中只算一次，superuser 也適用，0 為不限制），以 advisory lock 讓同一個組織的檢查依序執行。改名與移動 inventory 不檢查，因此可以超過上限：AWX 在啟動 job 時再檢查一次，Playcue 也必須在 #59 加上。
- 刪除 inventory 同步執行，回傳 204。刪除 group 同 AWX，遞迴刪除只屬於它的 host 與子 group。

### 變數

- 保存原文。先以 JSON 解析，失敗時以 YAML 解析，沒有引號的值依 PyYAML（YAML 1.1）的規則判斷型別。
- 無法以 JSON 表示的值（日期、`.nan`、`!vault` 等 tag）與重複的 key 是驗證錯誤。
- 原文最多 1 MiB，展開 alias 之後最多是原文的 10 倍加 64 KiB。沒有上限時，1 MB 的內容可以展開成 100 GB。自己從語法樹轉換，不使用 YAML 套件的解碼：它檢查重複 key 的時間是 key 數的平方。
- 變數不是機密：看得到 inventory 的人都看得到，也會記錄在稽核中。機密要放在 credential。

### 給 ansible 的 inventory

- `inventories/<id>/script/` 與 job 使用同一個函式，輸出 inventory script（`--list`）的格式，格式同 AWX。停用的 host 不會出現。
- 這個格式與靜態檔案不同，執行 job 時要以可執行的 script 提供（#59）。

### 稽核

- host 與 group 的紀錄另外記下 inventory 的 id，看得到 inventory 就看得到這些紀錄，包括已經刪除的 host 與 group。移動到其他組織之後，新的組織也看得到移動之前的紀錄（包含以前的變數）。
- 刪除 inventory 只記一筆，附上 host 與 group 的數量；刪除 group 時一併刪除的物件各有一筆。

### 不提供

- `inventories/<id>/hosts/` 與 `groups/` 的 associate、disassociate：AWX 的 disassociate 會刪除 host。
- `groups/<id>/children/` 沒有 id 的 disassociate：AWX 會刪除父 group。
- 在 `groups/<id>/hosts/` 建立同名的 host 時改為加入既有的 host：回傳名稱重複的錯誤。
- 批次建立、複製、`tree/`、`script/` 的 `subset`、`access_list/`、`object_roles/`、label 與 instance group。

## 影響

- 同一個 inventory 的寫入依序執行，大量建立 host 時無法以並行加速。
- 變數含有日期或 `!vault` 的 inventory 要先修改才能移入。
- `max_hosts` 開始生效：升級之前已經設定的組織，host 數達到上限後不能再新增。
- 刪除很大的 inventory 時，請求要等到全部刪除才回應。

## 參考資料

- [AWX 的 inventory model](https://github.com/ansible/awx/blob/24.6.1/awx/main/models/inventory.py)
- [AWX 的 parse_yaml_or_json](https://github.com/ansible/awx/blob/24.6.1/awx/main/utils/common.py)
- [PyYAML 的 resolver](https://github.com/yaml/pyyaml/blob/6.0.2/lib/yaml/resolver.py)
- [ansible 的 inventory script 格式](https://docs.ansible.com/ansible/latest/dev_guide/developing_inventory.html)
