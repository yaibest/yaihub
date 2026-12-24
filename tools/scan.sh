#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
# 生成软件物料清单（SBOM，CycloneDX 格式），并扫描依赖漏洞。用法：tools/scan.sh [输出目录，默认 bin/sbom]
# 需要 go、pnpm、uv。发现需要处理的漏洞时退出码不为 0；处理记录写在 docs/dev/vulnerabilities.md。
set -eu
cd "$(dirname "$0")/.."
root=$PWD out=${1:-$PWD/bin/sbom}
mkdir -p "$out"; out=$(cd "$out" && pwd)
export GOBIN="$root/.bin"
[ -x .bin/govulncheck ] || go install golang.org/x/vuln/cmd/govulncheck@v1.11.0
[ -x .bin/cyclonedx-gomod ] || go install github.com/CycloneDX/cyclonedx-gomod/cmd/cyclonedx-gomod@v1.12.0
echo "== 物料清单"
# 从编译好的程序里读依赖，清单与实际发布的一致
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
CGO_ENABLED=0 GOOS=linux go build -o "$tmp/" ./cmd/yaihub ./cmd/yaihub-node
for c in yaihub yaihub-node; do .bin/cyclonedx-gomod bin -json -licenses -version "${VERSION:-dev}" -output "$out/$c.cdx.json" "$tmp/$c" 2>/dev/null; done
(cd web/console && pnpm sbom --sbom-format cyclonedx --prod > "$out/console.cdx.json")
(cd helpers/python && uv export -q --frozen --no-dev --format cyclonedx1.5 -o "$out/downloader.cdx.json" >/dev/null)
ls -1 "$out"
bad=0
echo "== Go"; .bin/govulncheck ./cmd/... ./plugins/... || bad=1
echo "== 控制台"; (cd web/console && pnpm audit --prod --audit-level high --registry https://registry.npmjs.org) || bad=1
echo "== 下载器"; (cd helpers/python && uv export -q --frozen --no-dev --format requirements.txt | uvx pip-audit --disable-pip --require-hashes -r /dev/stdin) || bad=1
exit $bad
