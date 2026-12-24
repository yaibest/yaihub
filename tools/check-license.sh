#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
# 检查所有源文件都带 Apache-2.0 的 SPDX 标识。
cd "$(dirname "$0")/.." || exit 1
bad=$(find . \( -name node_modules -o -name dist -o -name .git -o -name .bin -o -name bin -o -name .venv -o -path ./research -o -path ./docs \) -prune -o -type f \
  \( -name '*.go' -o -name '*.ts' -o -name '*.tsx' -o -name '*.css' -o -name '*.js' -o -name '*.mjs' -o -name '*.py' -o -name '*.sh' -o -name '*.sql' -o -name '*.proto' -o -name '*.yaml' -o -name '*.yml' -o -name '*.Dockerfile' -o -name 'Makefile' \) \
  ! -name pnpm-lock.yaml ! -name '*.gen.go' ! -name '*.pb.go' -print | while read -r f; do head -5 "$f" | grep -q 'SPDX-License-Identifier: Apache-2.0' || echo "$f"; done)
[ -z "$bad" ] || { echo "缺少 SPDX 标识：" >&2; echo "$bad" >&2; exit 1; }
