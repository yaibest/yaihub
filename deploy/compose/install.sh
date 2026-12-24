#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
# 安装或升级控制节点。重复运行是安全的：已有的 .env 和数据都保留。
#   ./install.sh --address 10.0.0.1 [--dir /var/lib/yaihub-control] [--port 8080] [--gateway-port 8000] [--cert 证书 --key 私钥]
#   ./install.sh --offline images/control.tar --address 10.0.0.1    离线安装：先导入安装包里的镜像
set -eu
cd "$(dirname "$0")"
address="" dir="" cert="" key="" offline="" port=8080 gwport=8000
while [ $# -gt 0 ]; do
  case "$1" in
    --address) address=$2; shift 2 ;;
    --dir) dir=$2; shift 2 ;;
    --cert) cert=$2; shift 2 ;;
    --key) key=$2; shift 2 ;;
    --port) port=$2; shift 2 ;;
    --gateway-port) gwport=$2; shift 2 ;;
    --offline) offline=$2; shift 2 ;;
    *) sed -n '3,6p' "$0" | sed 's/^# *//'; exit 1 ;;
  esac
done
die() { echo "错误：$1" >&2; exit 1; }
command -v docker >/dev/null || die "没有找到 docker。请先安装 Docker 25 或更新的版本"
docker info >/dev/null 2>&1 || die "连不上 Docker。请确认服务已启动，并且当前用户有权限"
docker compose version >/dev/null 2>&1 || die "没有 docker compose 插件。请安装 docker-compose-plugin"
[ -z "$offline" ] || docker load -i "$offline"

if [ ! -f .env ]; then
  if [ -z "$address" ]; then
    address=$(ip -4 route get 1.1.1.1 2>/dev/null | sed -n 's/.* src \([0-9.]*\).*/\1/p' || true)
    [ -n "$address" ] || die "请用 --address 指定节点和浏览器能访问到的本机地址"
    echo "使用本机地址 $address；不对的话删掉 .env，用 --address 重新运行"
  fi
  umask 077
  {
    echo "YAIHUB_DB_PASSWORD=$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')"
    echo "YAIHUB_PUBLIC_URL=https://$address:$port"
    echo "YAIHUB_PORT=$port"
    echo "YAIHUB_GATEWAY_PORT=$gwport"
    echo "YAIHUB_GATEWAY_PUBLIC_URL=http://$address:$gwport"
    echo "YAIHUB_DIR=${dir:-$PWD/data}"
    [ ! -f versions.env ] || cat versions.env # 离线安装包里写明了镜像版本
  } > .env
fi
value() { sed -n "s/^$1=//p" .env | tail -1; }
set_value() { grep -v "^$1=" .env > .env.new || true; echo "$1=$2" >> .env.new; mv .env.new .env; }
data=$(value YAIHUB_DIR)
mkdir -p "$data/tls"
if [ -n "$cert$key" ]; then
  [ -f "$cert" ] && [ -f "$key" ] || die "--cert 和 --key 要同时指定，并且文件存在"
  cp "$cert" "$data/tls/tls.crt"; cp "$key" "$data/tls/tls.key"; chmod 600 "$data/tls/tls.key"
  for p in YAIHUB YAIHUB_GATEWAY; do
    set_value ${p}_TLS_CERT /etc/yaihub/tls/tls.crt; set_value ${p}_TLS_KEY /etc/yaihub/tls/tls.key
  done
  set_value YAIHUB_GATEWAY_SCHEME https
  set_value YAIHUB_GATEWAY_PUBLIC_URL "$(value YAIHUB_GATEWAY_PUBLIC_URL | sed "s/^http:/https:/")"
fi

docker compose up -d --wait || { docker compose logs --tail 30 server gateway; die "没有启动成功，日志见上"; }
echo
echo "控制台：$(value YAIHUB_PUBLIC_URL)"
password=$(docker compose logs --no-log-prefix server 2>/dev/null | sed -n 's/.*初始密码.* password=\([^ ]*\).*/\1/p' | tail -1)
if [ -n "$password" ]; then
  echo "用户名：admin"
  echo "初始密码：${password}（首次登录后必须修改；改过之后就不再有效）"
fi
echo "CA 指纹：$(docker compose logs --no-log-prefix server 2>/dev/null | sed -n 's/.*ca_sha256=\([0-9a-f]*\).*/\1/p' | tail -1)"
echo "忘记密码时运行：docker compose exec server /yaihub reset-password"
