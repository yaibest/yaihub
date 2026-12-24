#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
# 起停整套开发环境。用法：env.sh up | down
# 变量：PROJECT 项目名，SERVER_PORT、GATEWAY_PORT 本机端口，GPUS 每个节点模拟几张卡，SUBNET 网段前三段。
set -eu
cd "$(dirname "$0")"
PROJECT=${PROJECT:-yaihub-dev}
PASSWORD=yaihub-dev-1
export SERVER_PORT="${SERVER_PORT:-28080}" GATEWAY_PORT="${GATEWAY_PORT:-28000}"
NODE_IMAGE=${NODE_IMAGE:-ghcr.io/yaibest/yaihub-node-dev:dev}
ENGINE_IMAGE=${ENGINE_IMAGE:-ghcr.io/yaibest/yaihub-fake-engine:dev}
export NODE_IMAGE
dc() { docker compose -p "$PROJECT" "$@"; }
node() { n=$1; shift; dc exec -T "$n" "$@"; }

prepare() { # 节点名：等 Docker 就绪，导入镜像，写假设备配置，放一个测试模型
  i=0; until node "$1" docker info >/dev/null 2>&1; do i=$((i + 1)); [ $i -lt 60 ] || { echo "$1 的 Docker 没有启动" >&2; exit 1; }; sleep 1; done
  docker save "$NODE_IMAGE" "$ENGINE_IMAGE" | node "$1" docker load -q >/dev/null
  node "$1" sh -c "mkdir -p /var/lib/yaihub /data/models/demo && echo '{\"vendor\":\"fake\",\"count\":${GPUS:-4}}' > /var/lib/yaihub/fake.json
    cd /data/models/demo && echo '{\"architectures\":[\"Demo\"],\"model_type\":\"demo\"}' > config.json && head -c 1048576 /dev/zero > model.safetensors"
}

join() { # 节点 令牌 CA指纹：参数与控制台给出的加入命令相同，只是不需要 --gpus
  node "$1" docker run -d --name yaihub-node --restart unless-stopped --network host --pid host --cap-add NET_ADMIN --cpus 4 --memory 4g \
    --log-opt max-size=50m --log-opt max-file=5 \
    -v /var/run/docker.sock:/var/run/docker.sock -v /var/lib/yaihub:/var/lib/yaihub -v /proc:/host/proc:ro -v /sys:/host/sys:ro \
    "$NODE_IMAGE" --server https://server:8080 --token "$2" --ca-sha256 "$3" --name "$1" --min-disk-gb 1 >/dev/null
}

case "${1:-}" in
up)
  dc up -d --wait
  prepare node1 & a=$!; prepare node2 & b=$!; wait $a; wait $b
  # 登录并改掉初始密码，再用命令行给每个节点生成加入令牌
  cli() { dc exec -T -e YAIHUB_CONFIG=/tmp/cli.json server /yaihub "$@"; }
  first=$(dc logs --no-log-prefix server | sed -n 's/.*初始密码.* password=\([^ ]*\).*/\1/p' | tail -1)
  ca=$(dc logs --no-log-prefix server | sed -n 's/.*ca_sha256=\([0-9a-f]*\).*/\1/p' | tail -1)
  printf '%s\n%s\n%s\n' "$first" "$PASSWORD" "$PASSWORD" | cli login https://127.0.0.1:8080 --ca-sha256 "$ca" >/dev/null
  for n in node1 node2; do join "$n" "$(cli node add 2>/dev/null | sed -n 's/.*--token \([^ ]*\).*/\1/p')" "$ca"; done
  echo "控制台 https://127.0.0.1:$SERVER_PORT  网关 http://127.0.0.1:$GATEWAY_PORT"
  echo "用户名 admin  密码 $PASSWORD"
  ;;
down) dc down -v --timeout 3 ;;
*) sed -n '3,5s/^# //p' "$0"; exit 2 ;;
esac
