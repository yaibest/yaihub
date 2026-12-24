# SPDX-License-Identifier: Apache-2.0
# 开发和测试用的节点代理镜像：在正式镜像上加假设备插件，并默认使用它。
ARG BASE=ghcr.io/yaibest/yaihub-node:dev
FROM ${BASE}
ARG TARGETARCH
COPY linux-${TARGETARCH}/fake-device-plugin /usr/local/bin/yaihub-plugin-fake
ENV YAIHUB_DEVICE_PLUGIN=/usr/local/bin/yaihub-plugin-fake YAIHUB_PLUGIN_FAKE_CONFIG=/var/lib/yaihub/fake.json
