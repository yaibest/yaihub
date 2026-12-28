# SPDX-License-Identifier: Apache-2.0
# 长稳测试用的镜像：把主程序换成会报告内存、句柄、协程数的构建（-tags soak），其余和正式镜像相同。
ARG BASE
FROM ${BASE}
ARG TARGETARCH PROGRAM TO=/usr/local/bin/
COPY linux-${TARGETARCH}/soak/${PROGRAM} ${TO}
ENV YAIHUB_SOAK_LISTEN=:6061
