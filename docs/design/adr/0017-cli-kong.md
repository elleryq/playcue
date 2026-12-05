# 0017. CLI 框架：kong

- 狀態：已採用
- 日期：2026-12-05

## 脈絡

單一執行檔需要子指令（`serve --role api|worker|all`、`migrate`、`version` 等），以及依 [0016](0016-startup-configuration.md) 從旗標、環境變數、設定檔讀取設定。CLI 框架的選擇會決定設定項如何定義。

## 考慮過的選項

| 選項 | 優點 | 缺點 |
| --- | --- | --- |
| [kong](https://github.com/alecthomas/kong) | 以 struct tag 同時定義子指令、旗標、環境變數、預設值與說明；可加 YAML 設定檔；相依少；沒有全域狀態 | 使用者比 cobra 少 |
| cobra + viper | 使用最普遍 | viper 相依多；全域狀態不易測試 |
| cobra + koanf | 比 viper 輕 | 旗標與設定要在兩處定義 |
| 標準函式庫 `flag` | 沒有相依 | 子指令、環境變數、設定檔都要自己做 |

## 決策

採用 kong：

- 每個子指令是一個 struct，設定項以 struct 欄位與 tag 定義（旗標名稱、`PLAYCUE_` 環境變數、預設值、說明）。
- YAML 設定檔以 kong 的設定檔載入機制接入。
- `_FILE` 環境變數的處理由 Playcue 自行實作。

## 後果

- 設定 struct 可以直接在測試中建立，不依賴全域狀態。
- 設定項的說明會出現在 `--help`，也可以用來產生文件。
