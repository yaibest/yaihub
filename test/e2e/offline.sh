#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
# U10：在完全不能访问外网的机器里，用离线安装包装好整套系统，导入模型，部署、调用、卸载。
# 机器是一个 docker:dind 容器，接在没有出口的网络上；步骤和每晚的真机测试是同一份，见 test/smoke。要先 make images。
set -eu
root=$(cd "$(dirname "$0")/../.." && pwd)
work=$(mktemp -d) name=yaihub-offline-test net=yaihub-offline-test
cleanup() { docker rm -fv $name >/dev/null 2>&1 || true; docker network rm $net >/dev/null 2>&1 || true; rm -rf "$work"; }
trap cleanup EXIT
cleanup; mkdir -p "$work"
start=$(date +%s)
step() { echo "[$(($(date +%s) - start))s] $*"; }

arch=$(docker version -f '{{.Server.Arch}}')
(cd "$root" && CGO_ENABLED=0 GOOS=linux GOARCH=$arch go test -c -tags smoke -o "$work/smoke.test" ./test/smoke)
docker tag ghcr.io/yaibest/yaihub-server:dev ghcr.io/yaibest/yaihub-server:e2e
docker tag ghcr.io/yaibest/yaihub-node-dev:dev ghcr.io/yaibest/yaihub-node:e2e # 带假设备插件的节点镜像
bundle=$("$root/deploy/offline/build.sh" --version e2e --arch "$arch" --engine ghcr.io/yaibest/yaihub-fake-engine:dev --out "$work" | tail -1)
step "安装包 $(($(wc -c < "$bundle") / 1048576)) MB"

docker network create --internal $net >/dev/null
docker run -d --name $name --hostname gpu-01 --privileged --network $net -e DOCKER_TLS_CERTDIR= docker:29-dind --log-level warn >/dev/null
i=0; until docker exec $name docker info >/dev/null 2>&1; do i=$((i + 1)); [ $i -lt 60 ] || exit 1; sleep 1; done
if docker exec $name wget -q -T 3 -O /dev/null http://1.1.1.1 2>/dev/null; then echo "这台机器能访问外网，测试无效" >&2; exit 1; fi
step "确认不能访问外网"
docker exec $name mkdir -p /root/smoke
tar -C "$root/test/fake-engine" -cf - engine.yaml | docker exec -i $name tar xf - -C /root/smoke
docker exec -i $name sh -c 'cat > /root/smoke/offline.tar' < "$bundle"
docker exec -i $name sh -c 'cat > /root/smoke/smoke.test && chmod +x /root/smoke/smoke.test' < "$work/smoke.test"
ip=$(docker inspect -f '{{(index .NetworkSettings.Networks "'$net'").IPAddress}}' $name)
docker exec -w /root/smoke -e YAIHUB_SMOKE_FAKE=1 -e YAIHUB_SMOKE_ADDRESS="$ip" -e YAIHUB_SMOKE_PACKAGE=/root/smoke/offline.tar -e YAIHUB_SMOKE_ENGINE=/root/smoke/engine.yaml \
  $name ./smoke.test -test.v -test.timeout 15m
left=$(docker exec $name sh -c 'docker ps -aq; ls -A /var/lib/yaihub | grep -vxE "models|engine-cache"; ls -A /var/tmp/yaihub-smoke')
[ -z "$left" ] || { echo "没有卸载干净：$left" >&2; exit 1; }
step "装好、调用、卸载都成功"
