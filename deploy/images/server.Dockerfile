# SPDX-License-Identifier: Apache-2.0
# 控制节点镜像：控制面、网关、命令行是同一个静态程序。先交叉编译（make bin-linux）再打包。
FROM scratch
LABEL org.opencontainers.image.source="https://github.com/yaibest/yaihub" org.opencontainers.image.licenses="Apache-2.0"
ARG TARGETARCH
COPY linux-${TARGETARCH}/yaihub /yaihub
# 镜像里没有别的目录，留一个临时目录给标准库用
WORKDIR /tmp
WORKDIR /
ENTRYPOINT ["/yaihub"]
CMD ["server"]
