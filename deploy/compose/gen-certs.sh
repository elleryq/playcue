#!/bin/sh
# 以社群 receptor 映像檔產生 compose 範例用的 CA、節點憑證（含 receptor
# node ID）與工作簽章用的 RSA 金鑰，放在 certs/；另外把加密機密欄位的金鑰與執行
# playcue 的 UID 寫到 .env。
#
#   exec     執行節點；dnsname 含 localhost，讓主機上的整合測試可以連線
#   playcue  控制平面
#   playcue-test  internal/executor/receptor 的整合測試；node ID 不能與執行中的 playcue 相同
#
# 容器內以目前使用者的 UID 執行，產生的檔案屬於目前使用者：docker 用
# --user，rootless podman 用 --userns=keep-id。
set -eu
cd "$(dirname "$0")"
RUNTIME=${RUNTIME:-$(command -v podman || command -v docker)}
IMAGE=quay.io/ansible/receptor:v1.6.11

# 寫入 .env 中還沒有的變數。已有的不覆寫：換掉金鑰就無法解密資料庫中的機密。
set_env() {
	if grep -qs "^$1=." .env; then return; fi
	umask_old=$(umask)
	umask 077
	# 既有的 .env 結尾可能沒有換行；重複的變數以最後一個為準。
	if [ -s .env ] && [ -n "$(tail -c 1 .env)" ]; then echo >>.env; fi
	printf '%s=%s\n' "$1" "$2" >>.env
	chmod 600 .env
	umask "$umask_old"
	echo "wrote $1 to .env"
}
# 加密機密欄位的金鑰（ADR 0043）。
set_env PLAYCUE_ENCRYPTION_KEYS "$(head -c 32 /dev/urandom | base64)"
# playcue 以目前的使用者執行，才能讀取 certs/ 中 0600 的私鑰。
set_env PLAYCUE_UID "$(id -u)"
set_env PLAYCUE_GID "$(id -g)"

if [ -e certs/ca.crt ]; then
	echo "certs/ already exists; remove it to generate new certificates" >&2
	exit 1
fi

case "$(basename "$RUNTIME")" in
podman) USEROPT="--userns=keep-id" ;;
*) USEROPT="--user=$(id -u):$(id -g)" ;;
esac

mkdir -p certs
"$RUNTIME" run --rm "$USEROPT" -v "$PWD/certs:/c:z" -w /c --entrypoint sh "$IMAGE" -c '
set -e
umask 077
receptor --cert-init commonname="Playcue compose CA" bits=2048 outcert=ca.crt outkey=ca.key
receptor --cert-makereq bits=2048 commonname=exec dnsname=exec dnsname=localhost nodeid=exec outreq=exec.csr outkey=exec.key
receptor --cert-makereq bits=2048 commonname=playcue dnsname=playcue nodeid=playcue outreq=playcue.csr outkey=playcue.key
receptor --cert-makereq bits=2048 commonname=playcue-test dnsname=playcue-test nodeid=playcue-test outreq=playcue-test.csr outkey=playcue-test.key
for n in exec playcue playcue-test; do
  receptor --cert-signreq req=$n.csr cacert=ca.crt cakey=ca.key outcert=$n.crt verify=yes
done
rm -f ./*.csr
openssl genrsa -out work_private.pem 2048 2>/dev/null
openssl rsa -in work_private.pem -pubout -out work_public.pem 2>/dev/null
'
# 執行節點的 receptor（UID 998）要讀得到憑證、自己的私鑰與驗證簽章的公鑰。
# exec.key 因此是 0644，主機上的其他使用者也讀得到，只適合開發機。
# CA 的私鑰、playcue 的私鑰與簽章用的私鑰只有控制平面需要，維持 0600，
# 也不會掛進執行節點（見 compose.yml）。
chmod 755 certs
chmod 644 certs/*.crt certs/exec.key certs/work_public.pem
ls -l certs
