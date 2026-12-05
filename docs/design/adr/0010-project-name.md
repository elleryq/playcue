# 0010. 專案名稱：Playcue

- 狀態：已採用
- 日期：2026-12-05

## 脈絡

專案名稱同時是執行檔、CLI、容器映像檔與 Go module 路徑的一部分。Ansible、AWX、Tower、Red Hat 都是商標，名稱中帶有這些字容易讓人誤以為是官方產品。

命名條件：

- 不含上述商標。
- 短、好打。
- 和 Ansible 或自動化有聯想。
- 在開源與自動化領域沒有明顯撞名。
- 不綁實作語言（不以「go」結尾）。

## 考慮過的選項

以網路搜尋初步檢查撞名（GitHub、套件 registry、app、第三方收錄的美國商標資料；不是正式的商標檢索）：

| 名稱 | 意象 | 結論 |
| --- | --- | --- |
| Callboard | 劇場後台公告板 | 乾淨，但和 Ansible、自動化的聯想弱 |
| Playcall | 美式足球的 play calling | 有同名的開源自架專案，混淆風險高 |
| Playmesh | play + mesh | 易被誤認為網路產品 |
| Playbridge | play + bridge | 有活躍中的同名開源專案 |
| Playloft | 劇場吊景空間 | 意思冷門 |
| ango、autogo | Ansible／auto + Go | 已有同名產品或專案，且綁實作語言 |
| autocue | auto + cue | 已有註冊商標 |
| **Playcue** | play + cue | 沒有找到同名專案、app 或商標 |

## 決策

採用 **Playcue**：

- play 對應 Ansible 的 play／playbook。
- cue 是劇場中「下達開始動作的訊號」，對應控制平面的排程、派送與觸發；cue 與 queue 同音，也暗示工作佇列。

## 後果

- 與 Ansible 的關係以說明文字表達，例如「an AWX API–compatible automation controller for Ansible」，並在 README 與 `NOTICE` 註明與 Red Hat 無隸屬關係。
- 正式對外發佈前，對照 Red Hat 的商標使用規範確認說明文字的寫法；若要商業使用，建議做一次正式的商標檢索。
