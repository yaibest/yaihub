# SPDX-License-Identifier: Apache-2.0
# 节点代理镜像：节点代理、设备插件、模型下载器。在仓库根目录构建：
#   docker build -f deploy/images/node.Dockerfile -t ghcr.io/yaibest/yaihub-node:dev .
# nvidia 设备插件通过 cgo 加载驱动库，所以 Go 程序在 Linux 阶段里编译；目标架构不同时用交叉编译器，不走模拟。
ARG GO_IMAGE=golang:1.27.5-bookworm
ARG PYTHON_IMAGE=python:3.12-slim-bookworm

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
ARG VERSION=0.1.0
ARG BUILDARCH TARGETARCH
ARG GOPROXY=https://proxy.golang.org,direct
WORKDIR /src
RUN set -e; [ "$BUILDARCH" = "$TARGETARCH" ] || { case $TARGETARCH in amd64) c=x86-64;; arm64) c=aarch64;; esac; apt-get update; apt-get install -y --no-install-recommends gcc-$c-linux-gnu libc6-dev-$TARGETARCH-cross; }
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    set -e; f="-s -w -X github.com/yaibest/yaihub/internal/version.Version=${VERSION}"; export GOARCH=$TARGETARCH; \
    if [ "$BUILDARCH" != "$TARGETARCH" ]; then case $TARGETARCH in amd64) export CC=x86_64-linux-gnu-gcc;; arm64) export CC=aarch64-linux-gnu-gcc;; esac; fi; \
    CGO_ENABLED=0 go build -trimpath -ldflags "$f" -o /out/yaihub-node ./cmd/yaihub-node; \
    CGO_ENABLED=1 CGO_CFLAGS=-Wno-deprecated-declarations go build -trimpath -ldflags "$f" -o /out/yaihub-plugin-nvidia ./plugins/nvidia

# 依赖版本和哈希都由 uv.lock 锁定：先在构建机的平台上导出清单，再在目标平台按哈希安装。uv 在 QEMU 里会崩溃，所以不在目标平台运行它。
FROM --platform=$BUILDPLATFORM ${PYTHON_IMAGE} AS lock
ARG PIP_INDEX=https://pypi.org/simple
RUN pip install --no-cache-dir --index-url ${PIP_INDEX} uv==0.9.18
COPY helpers/python/pyproject.toml helpers/python/uv.lock /src/
RUN cd /src && uv export --frozen --no-dev --no-emit-project -o /requirements.txt >/dev/null

FROM ${PYTHON_IMAGE} AS python
ARG PIP_INDEX=https://pypi.org/simple
COPY --from=lock /requirements.txt /
RUN v=/opt/yaihub/venvs/downloader; python3 -m venv --without-pip $v \
    && pip --python $v/bin/python install --no-cache-dir --no-deps --require-hashes --index-url ${PIP_INDEX} -r /requirements.txt \
    && find $v -name tests -type d -prune -exec rm -rf {} +

FROM ${PYTHON_IMAGE}
LABEL org.opencontainers.image.source="https://github.com/yaibest/yaihub" org.opencontainers.image.licenses="Apache-2.0"
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates && rm -rf /var/lib/apt/lists/*
COPY --from=python /opt/yaihub/venvs /opt/yaihub/venvs
COPY helpers/python/common.py helpers/python/list_files.py helpers/python/download.py /opt/yaihub/helpers/
COPY --from=build /out/ /usr/local/bin/
# 必须是 root：要访问 Docker 接口、设置主机防火墙
ENTRYPOINT ["yaihub-node"]
