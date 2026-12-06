#!/bin/sh
# 以社群 receptor 映像檔產生 PoC 用的 CA、各節點憑證（含 receptor node ID），
# 以及工作簽章用的 RSA 金鑰。只供 PoC 使用。
#
# 容器內以目前使用者的 UID 執行，產生的檔案屬於目前使用者：docker 用
# --user，rootless podman 用 --userns=keep-id。
set -eu
cd "$(dirname "$0")"
RUNTIME=${RUNTIME:-$(command -v podman || command -v docker)}
IMAGE=quay.io/ansible/receptor:v1.6.11

case "$(basename "$RUNTIME")" in
podman) USEROPT="--userns=keep-id" ;;
*) USEROPT="--user=$(id -u):$(id -g)" ;;
esac

mkdir -p certs
"$RUNTIME" run --rm "$USEROPT" -v "$PWD/certs:/c:z" -w /c --entrypoint sh "$IMAGE" -c '
set -e
umask 077
receptor --cert-init commonname="Playcue PoC CA" bits=2048 outcert=ca.crt outkey=ca.key
for n in playcue hop exec; do
  receptor --cert-makereq bits=2048 commonname=$n dnsname=$n nodeid=$n outreq=$n.csr outkey=$n.key
  receptor --cert-signreq req=$n.csr cacert=ca.crt cakey=ca.key outcert=$n.crt verify=yes
done
openssl genrsa -out work_private.pem 2048 2>/dev/null
openssl rsa -in work_private.pem -pubout -out work_public.pem 2>/dev/null
openssl genrsa -out wrong_private.pem 2048 2>/dev/null
'
# 容器內的 receptor（UID 998）要讀得到憑證、節點的私鑰與驗證用的公鑰。
# CA 與簽章用的私鑰只有控制平面（PoC 程式）需要，維持 0600。
chmod 755 certs
chmod 644 certs/*.crt certs/hop.key certs/exec.key certs/work_public.pem
