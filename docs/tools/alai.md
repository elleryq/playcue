**Ansible Galaxy 故障 → 改用 alai 於 GitLab CI 的處理筆記**

### 背景
- `galaxy.ansible.com` 因安全事件下線（調查中，無 ETA）。
- 導致依賴 `ansible-galaxy` 拉取 collection 的 GitLab CI 停擺。
- 論壇討論中提到 [alai](https://docs.alai.sh/)，可作為替代方案。

### alai 是什麼
- 受 **uv** 啟發的 Ansible collections 管理工具（作者 Jordan Borean）。
- 使用自己的靜態 index（預設 `https://index.alai.sh/`，Cloudflare 提供，為 Galaxy 鏡像）。
- **不依賴 Galaxy API**。
- 具備 lock file（`alai.toml` + `alai.lock`）、本地快取、離線模式（`--offline`）。
- 安裝後 collections 放在專案本地 `collections/` 目錄。
- 推薦用 `alai run ansible-playbook ...` 執行，確保只載入專案的 collections。

### 為何可以解決目前問題
- 即使 Galaxy 掛掉，只要 alai 的 index 正常即可安裝 collection。
- 第一次下載後會進入本地快取，之後可用 `--offline` 或直接從快取安裝。
- 速度明顯快於 `ansible-galaxy`。

### GitLab CI 處理建議

#### 1. 基本流程
```yaml
variables:
  # GitLab 只能 cache 專案目錄內的檔案；alai 預設寫到 ~/.cache/alai/，要改到專案內。
  ALAI_CACHE_DIR: $CI_PROJECT_DIR/.cache/alai

cache:
  key: alai-cache-$CI_COMMIT_REF_SLUG
  paths:
    - .cache/alai/          # 與 ALAI_CACHE_DIR 相同

before_script:
  # 安裝 alai（推薦用 uv）
  - pip install uv
  - uv tool install alai-sh

script:
  - alai sync --locked      # 有快取時幾乎瞬間完成
  - alai run ansible-playbook site.yml -i inventory
```

#### 2. 關鍵點
- **commit** `alai.toml` 與 `alai.lock` 到 repo（不要 commit `collections/`）。
- CI 使用 `alai sync --locked`，避免在 CI 重新解析版本。
- 用 `alai run` 執行 Ansible 指令，讓環境變數正確指向專案 collections。
- 第一次仍需能連到 alai index；之後有快取可加 `--offline`。

#### 3. Cache 機制
- alai 快取預設在 `~/.cache/alai/`，不在專案目錄內，GitLab CI 的 `cache:` 無法保存。
- 以環境變數 `ALAI_CACHE_DIR`（或 `--cache-dir`）改到專案內的 `.cache/alai/`，再用 `cache:` 保存，即可避免每次 job 都重新下載。
- 不同 branch 可用 `$CI_COMMIT_REF_SLUG` 分開快取。

#### 4. 其他注意事項
- alai 目前為 preview（0.x），介面可能變動。
- 支援 Linux / macOS（無官方 Windows 支援）。
- 若需要完全自控，可自建 index（`alai-index`）。
- 也可搭配 git 來源直接裝 collection（作為備案）。

### 參考連結
- 官方文件：https://docs.alai.sh/
- 論壇介紹：https://forum.ansible.com/t/introducing-alai-collection-manager-for-ansible/46625
- 目前 Galaxy 狀態討論：https://forum.ansible.com/t/galaxy-ansible-com-currently-down/47041

