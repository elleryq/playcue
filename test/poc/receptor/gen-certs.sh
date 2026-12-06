#!/bin/sh
# 以社群 receptor 映像檔產生 PoC 用的 CA、各節點憑證（含 receptor node ID），
# 以及工作簽章用的 RSA 金鑰。只供 PoC 使用。
set -eu
cd "$(dirname "$0")"
RUNTIME=${RUNTIME:-$(command -v podman || command -v docker)}
mkdir -p certs
chmod 777 certs
"$RUNTIME" run --rm --user "$(id -u)" -v "$PWD/certs:/c" -w /c --entrypoint sh \
  quay.io/ansible/receptor:latest -c '
set -e
receptor --cert-init commonname="Playcue PoC CA" bits=2048 outcert=ca.crt outkey=ca.key
for n in playcue hop exec; do
  receptor --cert-makereq bits=2048 commonname=$n dnsname=$n nodeid=$n outreq=$n.csr outkey=$n.key
  receptor --cert-signreq req=$n.csr cacert=ca.crt cakey=ca.key outcert=$n.crt verify=yes
done
openssl genrsa -out work_private.pem 2048 2>/dev/null
openssl rsa -in work_private.pem -pubout -out work_public.pem 2>/dev/null
openssl genrsa -out wrong_private.pem 2048 2>/dev/null
'
chmod 755 certs
chmod 644 certs/*
