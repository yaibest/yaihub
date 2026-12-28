#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
# 发布物的物料清单和签名。由 .github/workflows/release.yml 调用，步骤见 docs/dev/release.md。
#   tools/release.sh sbom 镜像 输出文件          列出镜像里的全部软件（CycloneDX 格式）
#   tools/release.sh sign-images 镜像@摘要...    给镜像签名，每种架构的也签
#   tools/release.sh sign-files 目录             写出 SHA256SUMS 并签名，目录里的文件都在里面
#   tools/release.sh check 身份 目录 镜像...     按安装指南的命令核对，身份是签名的工作流和标签
# 签名用 GitHub Actions 的身份，不用保管私钥；SIGN_ARGS、VERIFY_ARGS 换成 --key 可以在本机试。
set -eu
SYFT=ghcr.io/anchore/syft:v1.58.0@sha256:1be4f32a53fdf0e20751603b88a26853044648089a017cc5cad7f5778a9fda03
ISSUER=https://token.actions.githubusercontent.com
cmd=${1:-}; [ $# -eq 0 ] || shift
case "$cmd" in
sbom)
  # 从镜像里读，和实际发布的一致：Go 程序的依赖、Python 包、系统软件都在里面
  docker run --rm -v /var/run/docker.sock:/var/run/docker.sock -e SYFT_CHECK_FOR_APP_UPDATE=false -e SYFT_FILE_METADATA_SELECTION=none -e SYFT_GOLANG_SEARCH_REMOTE_LICENSES=true \
    "$SYFT" scan -q "docker:$1" -o cyclonedx-json > "$2.tmp"
  grep -q '"components"' "$2.tmp" || { echo "$1 的物料清单是空的" >&2; exit 1; }
  mv "$2.tmp" "$2" ;;
sign-images)
  # shellcheck disable=SC2086 # 每个选项是一个参数
  for i in "$@"; do
    case $i in *@sha256:*) ;; *) echo "要写明摘要，标签以后可能指向别的镜像：$i" >&2; exit 1 ;; esac
    cosign sign --yes --recursive ${SIGN_ARGS:-} "$i"
  done ;;
sign-files)
  cd "$1"; rm -f SHA256SUMS SHA256SUMS.sigstore.json
  sums=$(sha256sum -- *); printf '%s\n' "$sums" > SHA256SUMS
  # shellcheck disable=SC2086
  cosign sign-blob --yes ${SIGN_ARGS:-} --bundle SHA256SUMS.sigstore.json SHA256SUMS ;;
check)
  who="--certificate-identity $1 --certificate-oidc-issuer $ISSUER"; dir=$2; shift 2
  # shellcheck disable=SC2086
  for i in "$@"; do cosign verify ${VERIFY_ARGS:-$who} "$i" >/dev/null; done
  # shellcheck disable=SC2086
  (cd "$dir" && cosign verify-blob ${VERIFY_ARGS:-$who} --bundle SHA256SUMS.sigstore.json SHA256SUMS && sha256sum -c SHA256SUMS) ;;
*) sed -n '3,8p' "$0" | sed 's/^# *//'; exit 2 ;;
esac
