#!/bin/sh
# 以 ansible.platform 與 awx.awx collection 對執行中的 playcue 做相容測試（#26）。
#
# 需要：ansible-core 與 Python 的 requests（ansible.platform 使用；版本見 .gitlab-ci.yml 的
# collection-compat job）、git，
# 以及已啟動的 playcue 與一個 superuser：
#   PLAYCUE_COMPAT_URL       playcue 的位址，例如 http://127.0.0.1:8080
#   PLAYCUE_COMPAT_USERNAME  superuser 的帳號
#   PLAYCUE_COMPAT_PASSWORD  superuser 的密碼
#
# collection 安裝到 PLAYCUE_COMPAT_COLLECTIONS（預設為 repo 的 .cache/collections），
# requirements.yml 沒有改變時不重新安裝，刪除該目錄即可重新安裝。
# 參數是要執行的 playbook（platform、awx），預設全部；每個 playbook 以 Basic 與 token 各執行一次。
set -eu

: "${PLAYCUE_COMPAT_URL:?}" "${PLAYCUE_COMPAT_USERNAME:?}" "${PLAYCUE_COMPAT_PASSWORD:?}"

dir=$(cd "$(dirname "$0")" && pwd)
collections=${PLAYCUE_COMPAT_COLLECTIONS:-$dir/../../../.cache/collections}

# 模組會從這些環境變數與 ~/.tower_cli.cfg 讀取連線資訊；playbook 以空字串明確指定不使用的驗證方式，
# 這裡也清除環境變數，避免測到其他的 playcue 或改用其他的帳號。
unset CONTROLLER_HOST CONTROLLER_USERNAME CONTROLLER_PASSWORD CONTROLLER_OAUTH_TOKEN \
	TOWER_HOST TOWER_USERNAME TOWER_PASSWORD TOWER_OAUTH_TOKEN \
	AAP_HOSTNAME AAP_USERNAME AAP_PASSWORD AAP_TOKEN \
	GATEWAY_HOSTNAME GATEWAY_USERNAME GATEWAY_PASSWORD GATEWAY_API_TOKEN

export ANSIBLE_COLLECTIONS_PATH="$collections"
export ANSIBLE_CONFIG="$dir/ansible.cfg"

# 安裝完成後才寫入 $installed，內容是當時的 requirements.yml。相同時不再安裝，也就不需要連線到
# Galaxy 與 GitHub：galaxy.ansible.com 曾經停止服務，讓整個 pipeline 失敗（#89）。
installed=$collections/.installed-requirements.yml
if cmp -s "$dir/requirements.yml" "$installed"; then
	echo "collection 已安裝，略過：$collections"
else
	rm -f "$installed"
	# 共嘗試 5 次，間隔 15、30、60、120 秒。--force：ansible-galaxy 只看版本決定是否略過，
	# 中斷的安裝留下的不完整內容也會被略過。
	delay=15
	until ansible-galaxy collection install --force -r "$dir/requirements.yml" -p "$collections"; do
		if [ "$delay" -gt 120 ]; then
			echo "無法安裝 collection，請確認 galaxy.ansible.com 與 github.com 的狀態" >&2
			exit 1
		fi
		echo "安裝 collection 失敗，$delay 秒後重試" >&2
		sleep "$delay"
		delay=$((delay * 2))
	done
	cp "$dir/requirements.yml" "$installed"
fi

if [ $# -eq 0 ]; then
	set -- platform awx
fi
for playbook in "$@"; do
	for auth in basic token; do
		echo "=== $playbook ($auth)"
		ansible-playbook "$dir/$playbook.yml" -e auth="$auth"
	done
done
