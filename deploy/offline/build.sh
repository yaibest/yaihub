#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
# 生成离线安装包。在能访问外网、并且已经 make images 的机器上运行：
#   deploy/offline/build.sh --version 0.1.0 [--arch amd64] [--engine vllm/vllm-openai:v0.35.0]... [--out dist]
# 不写 --engine 时不带引擎镜像（每个十几 GB），可以之后用 docker save / docker load 单独搬运。
set -eu
root=$(cd "$(dirname "$0")/../.." && pwd)
version=dev arch=$(go env GOARCH 2>/dev/null || uname -m) out=$root/bin engines=""
while [ $# -gt 0 ]; do
  case "$1" in
    --version) version=$2; shift 2 ;;
    --arch) arch=$2; shift 2 ;;
    --engine) engines="$engines $2"; shift 2 ;;
    --out) out=$2; shift 2 ;;
    *) sed -n '3,5s/^# *//p' "$0"; exit 1 ;;
  esac
done
postgres=postgres:18
name=yaihub-offline-$version-$arch
mkdir -p "$out"; out=$(cd "$out" && pwd)
work=$(mktemp -d); trap 'rm -rf "$work"' EXIT
d=$work/$name; mkdir -p "$d/images"
# 缺少的公共镜像先拉取；平台自己的镜像必须已经构建好
for i in $postgres $engines; do docker image inspect "$i" >/dev/null 2>&1 || docker pull --platform "linux/$arch" "$i"; done
for i in "ghcr.io/yaibest/yaihub-server:$version" "ghcr.io/yaibest/yaihub-node:$version" $postgres $engines; do
  got=$(docker image inspect -f '{{.Architecture}}' "$i") || { echo "没有镜像 $i，请先 make images" >&2; exit 1; }
  [ "$got" = "$arch" ] || { echo "镜像 $i 是 $got，需要 $arch" >&2; exit 1; }
done
docker save -o "$d/images/control.tar" "ghcr.io/yaibest/yaihub-server:$version" $postgres
docker save -o "$d/images/node.tar" "ghcr.io/yaibest/yaihub-node:$version"
gzip "$d/images/control.tar" "$d/images/node.tar" # docker load 直接认；引擎镜像太大，压缩要很久，不压
# shellcheck disable=SC2086 # 每个引擎镜像是一个参数
[ -z "$engines" ] || docker save -o "$d/images/engines.tar" $engines
cp "$root/deploy/compose/compose.yaml" "$root/deploy/compose/install.sh" "$root/deploy/offline/README.md" "$d/"
cp -R "$root/deploy/monitoring" "$d/"
cp "$root/bin/linux-$arch/yaihub" "$d/yaihub"
printf 'YAIHUB_IMAGE=ghcr.io/yaibest/yaihub-server:%s\nYAIHUB_NODE_IMAGE=ghcr.io/yaibest/yaihub-node:%s\n' "$version" "$version" > "$d/versions.env"
# shellcheck disable=SC2094 # 找文件时已经排除了它自己
(cd "$d" && find . -type f ! -name SHA256SUMS -exec sha256sum {} + > SHA256SUMS)
tar -C "$work" -cf "$out/$name.tar" "$name"
echo "$out/$name.tar"
