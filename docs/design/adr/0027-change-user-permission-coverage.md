# 0027. 修改使用者：actor 要擁有 target 的每個 permission

- 狀態：已採用
- 日期：2026-12-10

## 脈絡

[ADR 0026](0026-gateway-identity-endpoints.md) 規定：

- 誰能修改、重設密碼、刪除使用者，以 `CanChangeUser` 判斷。
- 規則比 django-ansible-base（DAB）的 `can_change_user` 嚴格：actor 的管理範圍要涵蓋 target 所有的權限。

具體條件有兩項：

- target 有全域指派時，只有 superuser 能修改。
- target 的每個有效指派（自己的與所屬團隊的）都要在 actor 有 `change_<type>` 的物件上。

第二項只看「actor 能不能修改那個物件」，不看 target 在那個物件上實際有哪些 permission。只有內建角色時，兩者的結果相同：唯一含 `change_organization` 的內建角色是 Organization Admin，它擁有組織與組織內物件的所有 permission。

但 role definition 可以自訂（[ADR 0025](0025-rbac-evaluation-in-sql.md)），RBAC API（#23）也會開放建立自訂角色。舉例來說：

- 自訂角色 Org Editor 只有組織的 `view`、`change`、`member`，alice 以這個角色管理組織 A。
- bob 是組織 A 的 Organization Admin。
- 依 ADR 0026 的條件，alice 對 A 有 `change_organization`，可以重設 bob 的密碼。
- alice 再以 bob 的身分登入，就取得了自己沒有的 `delete_organization`、`add_team`，以及 A 內所有團隊的管理權限。

ADR 0026 要防的就是「重設別人的密碼來取得對方的權限」，但這個條件在有自訂角色時擋不住。

修改使用者的時機也有另一個問題：權限檢查與寫入之間，target 可能被升為 superuser 或取得新的角色。

## 考慮過的選項

| 選項 | 做法 | 優點 | 缺點 |
| --- | --- | --- | --- |
| A | 維持 ADR 0026：每個指派的物件上有 `change_<type>` 即可 | 簡單 | 擁有 `change` 的自訂角色可以藉由重設密碼取得 target 更大的權限 |
| B | 逐一比對 permission：target 每個指派的物件上，actor 要有 `change_<type>`，也要有角色中的每個 permission | 不論角色怎麼組合，修改使用者都不會讓 actor 取得自己沒有的權限 | 查詢較複雜；部分自訂角色能修改的使用者比 A 少 |
| C | 比對角色：actor 在同一物件上要有相同或包含它的角色 | 好理解 | 角色不同但 permission 相同時誤判；繼承自父物件的角色要另外處理 |
| D | 限制自訂角色：含 `change_*` 的自訂角色不能修改使用者，只有內建角色可以 | 不必改計算方式 | 把內建角色寫死在權限判斷中，與 ADR 0025「權限只由 permission 決定」不一致 |

## 決策

採用 B。actor 能修改 target 的條件依序如下：

1. actor 是 superuser：可以。
2. target 是 superuser：不可以。
3. `MANAGE_ORGANIZATION_AUTH` 為 false：不可以（同 DAB）。
4. 修改自己：可以（`CanAdministerUser` 除外，同 ADR 0026）。
5. target 至少屬於一個組織（同 DAB）。
6. target 的每個有效指派 e（自己的與所屬團隊的）：
   - e 是全域指派：不可以，只有 superuser 能修改。
   - 否則令 e 所在的物件為 o。e 的角色中的每個 permission，加上 o 的類型的 `change_<type>`，actor 都要在 o 上擁有。

「actor 在 o 上擁有 p」的意思是：actor 有一個有效指派，其角色包含 p，且該指派是全域的、在 o 上，或在 o 的父物件上。這與 `Has` 的父物件規則相同（ADR 0025）。

理由：

- **修改使用者相當於取得他的權限**：可以重設密碼，就能以對方的身分登入。所以 actor 只能修改權限都在自己權限之內的使用者。
- **另外要求 `change_<type>`**：只要求持有相同的 permission 還不夠。否則兩個 Organization Member 擁有相同的 permission，就可以互相修改。修改使用者是管理行為，actor 要能管理 target 所在的每個物件。
- **以 permission 為單位比對，不看角色名稱**：與 ADR 0025 一致，自訂角色與內建角色同樣處理。

計算在一個 SQL 查詢中完成，延續 ADR 0025「在查詢時以 SQL 計算」的做法，不預先展開權限。

修改與刪除使用者時：

- 先以讀到的內容檢查一次。沒有權限時直接回 403，不計算密碼雜湊。
- 之後在交易中以 `SELECT ... FOR UPDATE` 鎖住使用者，以最新的內容重新檢查，再寫入。
- 鎖住期間，其他交易對這個使用者的修改（例如升為 superuser），以及新增指派給他的角色（外鍵檢查要取得 KEY SHARE 鎖）都要等待。

## 後果

- 只有內建角色時，結果與 ADR 0026 相同：
  - Organization Admin 能修改權限都在所管理組織內的使用者。
  - Platform Auditor 與跨組織的使用者仍然只有 superuser 能修改。
- 擁有自訂角色時，能修改的使用者比 ADR 0026 少。例如前述的 Org Editor 不能修改 Organization Member，因為它沒有 `view_team`。要讓自訂角色能修改某類使用者，該角色要包含那類使用者的所有 permission。
- 與 DAB 的差異比 ADR 0026 更大。在平台閘道上做得到的部分操作，在 Playcue 會回 403，要由 superuser 或權限更大的管理者處理。
- 沒有 `change` 動作的資源類型，任何非 superuser 都無法涵蓋它上面的指派：在這種物件上有指派的使用者只有 superuser 能修改。這是安全的預設，新增資源類型時不必修改 `CanChangeUser`。
- 「父物件」只看一層，目前只有團隊的父物件是組織。資源的階層變深時（例如 project 屬於 organization、再有下一層），要一起修改判斷 `holds` 的條件。
- 交易中的鎖只鎖住使用者本身。target 所屬團隊的角色指派（`role_team_assignments`）在檢查之後才新增的話，不會被擋下。這個時間窗口很小，而且新增團隊角色本身需要管理權限。需要完全排除時，再讓團隊角色的指派也鎖住團隊的成員。
- ADR 0026「修改使用者的範圍比 DAB 嚴格」一節的第二項條件，由本 ADR 第 6 條取代。ADR 0026 其餘的內容不變，狀態仍是已採用。
