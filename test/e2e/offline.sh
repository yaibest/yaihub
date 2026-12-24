#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
# U10：在完全不能访问外网的机器里，用离线安装包装好整套系统，导入模型，部署并调用。
# 机器是一个 docker:dind 容器，接在没有出口的网络上。要先 make images bin-linux。
set -eu
root=$(cd "$(dirname "$0")/../.." && pwd)
work=$(mktemp -d) name=yaihub-offline-test net=yaihub-offline-test
cleanup() { docker rm -fv $name >/dev/null 2>&1 || true; docker network rm $net >/dev/null 2>&1 || true; rm -rf "$work"; }
trap cleanup EXIT
cleanup; mkdir -p "$work"
step() { echo "[$(($(date +%s) - start))s] $*"; }
start=$(date +%s)
in_host() { docker exec -i -w /root/pkg $name sh -c "$1"; }

arch=$(docker version -f '{{.Server.Arch}}')
docker tag ghcr.io/yaibest/yaihub-server:dev ghcr.io/yaibest/yaihub-server:e2e
docker tag ghcr.io/yaibest/yaihub-node-dev:dev ghcr.io/yaibest/yaihub-node:e2e # 带假设备插件的节点镜像
step "生成安装包"
bundle=$("$root/deploy/offline/build.sh" --version e2e --arch "$arch" --engine ghcr.io/yaibest/yaihub-fake-engine:dev --out "$work" | tail -1)
step "安装包 $(($(wc -c < "$bundle") / 1048576)) MB"

docker network create --internal $net >/dev/null
docker run -d --name $name --hostname gpu-01 --privileged --network $net -e DOCKER_TLS_CERTDIR= docker:29-dind --log-level warn >/dev/null
i=0; until docker exec $name docker info >/dev/null 2>&1; do i=$((i + 1)); [ $i -lt 60 ] || exit 1; sleep 1; done
if docker exec $name wget -q -T 3 -O /dev/null http://1.1.1.1 2>/dev/null; then echo "这台机器能访问外网，测试无效" >&2; exit 1; fi
step "确认不能访问外网"
docker exec -i $name sh -c 'mkdir -p /root/pkg && tar x -C /root/pkg --strip-components 1' < "$bundle"
in_host 'sha256sum -c SHA256SUMS >/dev/null'
ip=$(docker inspect -f '{{(index .NetworkSettings.Networks "'$net'").IPAddress}}' $name)
in_host "./install.sh --offline images/control.tar --address $ip" > "$work/install.log" 2>&1 || { cat "$work/install.log"; exit 1; }
step "控制节点装好"
pw=$(sed -n 's/^初始密码：\([^（]*\).*/\1/p' "$work/install.log"); ca=$(sed -n 's/^CA 指纹：//p' "$work/install.log")
in_host 'docker load -q -i images/node.tar && docker load -q -i images/engines.tar' >/dev/null
printf '%s\nyaihub-e2e-1\nyaihub-e2e-1\n' "$pw" | in_host "./yaihub login https://$ip:8080 --ca-sha256 $ca" >/dev/null
# 假设备配置；加入命令原样执行，只去掉显卡参数
in_host 'mkdir -p /var/lib/yaihub /data/import && echo "{\"vendor\":\"fake\",\"count\":2}" > /var/lib/yaihub/fake.json
  echo "{\"architectures\":[\"Demo\"],\"model_type\":\"demo\"}" > /data/import/config.json; head -c 1048576 /dev/zero > /data/import/model.safetensors'
join=$(in_host './yaihub node add 2>/dev/null' | sed 's/--gpus [^ ]* //; s/docker run -it/docker run -i/; s/docker run -ti/docker run -i/')
in_host "$join --name gpu-01 --min-disk-gb 1" > "$work/join.log" 2>&1 || { cat "$work/join.log"; exit 1; }
i=0; until in_host './yaihub node ls' | grep -q 在线; do i=$((i + 1)); [ $i -lt 60 ] || { in_host 'docker logs yaihub-node'; exit 1; }; sleep 1; done
step "节点上线"
docker exec -i $name sh -c 'cat > /root/pkg/fake.yaml' < "$root/test/fake-engine/engine.yaml"
in_host './yaihub apply -f fake.yaml --yes' >/dev/null 2>&1 || in_host './yaihub apply -f fake.yaml'
in_host './yaihub model import /data/import --node gpu-01 --name org/demo --revision v1'
step "模型已导入"
docker exec -i $name sh -c 'cat > /root/pkg/app.yaml' <<'Y'
kind: Deployment
name: demo
model: { source: imported, id: org/demo, revision: v1 }
engine: fake
engineVersion: v1
replicas: 1
resources: { devices: 1 }
---
kind: Service
name: demo
targets: [{ deployment: demo, weight: 100 }]
Y
in_host './yaihub apply -f app.yaml --yes' 2>/dev/null || in_host './yaihub apply -f app.yaml'
key=$(in_host './yaihub key create test 2>/dev/null' | grep -o 'yk-[A-Za-z0-9_-]*' | head -1)
i=0; until in_host "wget -q -T 10 -O - --header 'Authorization: Bearer $key' --header 'Content-Type: application/json' --post-data '{\"model\":\"demo\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}' http://$ip:8000/v1/chat/completions" > "$work/answer.json" 2>/dev/null; do
  i=$((i + 1)); [ $i -lt 60 ] || { in_host './yaihub deploy get demo; docker logs --tail 30 yaihub-node'; exit 1; }; sleep 1
done
step "调用成功：$(cut -c1-160 "$work/answer.json")"
