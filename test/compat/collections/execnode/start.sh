#!/bin/sh
# 在 awx-ee 容器中啟動 collection 相容測試（job.yml）使用的執行節點（#66）。
#
# 參數是與 playcue 共用的目錄（這個容器的使用者要能寫入）。產生 mesh 的憑證與簽章金鑰、以 HTTP 提供測試用的
# project，完成時建立 ready，再執行 receptor。金鑰只在這次測試使用，正式環境的做法見 deploy/compose。
#
# 主機名稱（憑證與 playcue 連線使用）是 PLAYCUE_COMPAT_EXEC_HOST，預設為 exec；project 的網址是
# http://<主機名稱>:8000/cgi-bin/git/project.git。
set -eu

shared=$1
src=$(cd "$(dirname "$0")" && pwd)
host=${PLAYCUE_COMPAT_EXEC_HOST:-exec}
work=$(mktemp -d)
cd "$work"
# 預設的 HOME 是 /runner，worker.py 每次執行前會清空它。
mkdir home
export HOME="$work/home"
# ansible-runner 不一定安裝在 PATH 中的 python3。
python=$(sed -n '1s/^#!//p' "$(command -v ansible-runner)")

receptor --cert-init commonname="Playcue compat CA" bits=2048 outcert=ca.crt outkey=ca.key
receptor --cert-makereq bits=2048 commonname=exec dnsname="$host" nodeid=exec outreq=exec.csr outkey=exec.key
receptor --cert-makereq bits=2048 commonname=playcue dnsname=playcue nodeid=playcue outreq=playcue.csr outkey=playcue.key
for n in exec playcue; do
	receptor --cert-signreq req=$n.csr cacert=ca.crt cakey=ca.key outcert=$n.crt verify=yes
done
openssl genrsa -out work_private.pem 2048 2>/dev/null
openssl rsa -in work_private.pem -pubout -out work_public.pem 2>/dev/null

# 測試用的 project。加密的變數確認 vault 的 credential 有送到 ansible。
mkdir repo www www/cgi-bin
cp "$src"/project/*.yml repo/
echo compat-vault-password >vault-password
printf 'vaulted: from-vault\n' >repo/vault.yml
ansible-vault encrypt --vault-password-file vault-password repo/vault.yml
git -C repo init -q -b main
git -C repo add .
git -C repo -c user.name=compat -c user.email=compat@example.com commit -q -m compat
git clone -q --bare repo www/project.git
ln -s /usr/libexec/git-core/git-http-backend www/cgi-bin/git
(cd www && GIT_PROJECT_ROOT=$PWD GIT_HTTP_EXPORT_ALL=1 exec python3 -m http.server --cgi 8000) &

cat >receptor.yml <<EOF
- node: {id: exec, datadir: $work/receptor}
- log-level: info
- tls-server:
    name: tls_server
    cert: $work/exec.crt
    key: $work/exec.key
    clientcas: $work/ca.crt
    requireclientcert: true
- tcp-listener: {port: 27199, tls: tls_server}
- work-verification: {publickey: $work/work_public.pem}
- control-service: {service: control, filename: $work/receptor.sock, tls: tls_server}
- work-command:
    worktype: ansible-runner
    command: $python
    params: $src/worker.py
    verifysignature: true
EOF

# playcue 以其他使用者執行，所以要能讀取。
install -m 644 ca.crt playcue.crt playcue.key work_private.pem "$shared/"
touch "$shared/ready"
exec receptor --config receptor.yml
