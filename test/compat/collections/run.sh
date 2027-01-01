#!/bin/sh
# 以 ansible.platform 與 awx.awx collection 對執行中的 playcue 做相容測試（#26）。
#
# 需要：ansible-core、alai（PyPI 的 alai-sh）與 Python 的 requests（ansible.platform 使用；
# 版本見 .gitlab-ci.yml 的 collection-compat job）、git，
# 以及已啟動的 playcue 與一個 superuser：
#   PLAYCUE_COMPAT_URL       playcue 的位址，例如 http://127.0.0.1:8080
#   PLAYCUE_COMPAT_USERNAME  superuser 的帳號
#   PLAYCUE_COMPAT_PASSWORD  superuser 的密碼
#   PLAYCUE_COMPAT_SCM_URL   只有 job 需要：測試用的 project（execnode/project）的網址
#
# collection 安裝到 PLAYCUE_COMPAT_COLLECTIONS（預設為 repo 的 .cache/collections），
# 該目錄中不在 alai.lock 的 collection 會被移除。下載的內容 cache 在 PLAYCUE_COMPAT_ALAI_CACHE
# （預設為 repo 的 .cache/alai）。
# 參數是要執行的 playbook（platform、awx、job），預設為 platform 與 awx；job 另外需要 worker 與執行節點（見 README）。
# 每個 playbook 以 Basic 與 token 各執行一次。
set -eu

: "${PLAYCUE_COMPAT_URL:?}" "${PLAYCUE_COMPAT_USERNAME:?}" "${PLAYCUE_COMPAT_PASSWORD:?}"

dir=$(cd "$(dirname "$0")" && pwd)
collections=${PLAYCUE_COMPAT_COLLECTIONS:-$dir/../../../.cache/collections}
cache=${PLAYCUE_COMPAT_ALAI_CACHE:-$dir/../../../.cache/alai}

# 模組會從這些環境變數與 ~/.tower_cli.cfg 讀取連線資訊；playbook 以空字串明確指定不使用的驗證方式，
# 這裡也清除環境變數，避免測到其他的 playcue 或改用其他的帳號。
unset CONTROLLER_HOST CONTROLLER_USERNAME CONTROLLER_PASSWORD CONTROLLER_OAUTH_TOKEN \
	TOWER_HOST TOWER_USERNAME TOWER_PASSWORD TOWER_OAUTH_TOKEN \
	AAP_HOSTNAME AAP_USERNAME AAP_PASSWORD AAP_TOKEN \
	GATEWAY_HOSTNAME GATEWAY_USERNAME GATEWAY_PASSWORD GATEWAY_API_TOKEN

export ANSIBLE_COLLECTIONS_PATH="$collections"
export ANSIBLE_CONFIG="$dir/ansible.cfg"

# 版本與 awx.awx 的 SHA-256 固定在 alai.lock。alai 使用自己的 index，不需要連線到 galaxy.ansible.com：
# 它曾經停止服務，讓整個 pipeline 失敗（#89）。先只用 cache 安裝，cache 沒有需要的內容時才連線。
# --reinstall：alai 只看版本決定是否略過，中斷的安裝或其他工具留下的不完整內容也會被略過。
install_collections() {
	alai sync --locked --reinstall --no-progress --project "$dir" --cache-dir "$cache" --collections-dir "$collections" "$@"
}
install_collections --offline 2>/dev/null || install_collections

if [ $# -eq 0 ]; then
	set -- platform awx
fi
for playbook in "$@"; do
	for auth in basic token; do
		echo "=== $playbook ($auth)"
		ansible-playbook "$dir/$playbook.yml" -e auth="$auth"
	done
done
