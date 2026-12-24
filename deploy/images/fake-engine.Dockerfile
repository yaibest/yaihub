# SPDX-License-Identifier: Apache-2.0
# 假引擎镜像。先交叉编译再打包，不在镜像里装工具链：
#   CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-s -w" -o bin/linux-arm64/fake-engine ./test/fake-engine
#   docker build -f deploy/images/fake-engine.Dockerfile -t ghcr.io/yaibest/yaihub-fake-engine:dev bin
FROM scratch
ARG TARGETARCH
COPY linux-${TARGETARCH}/fake-engine /fake-engine
ENTRYPOINT ["/fake-engine"]
