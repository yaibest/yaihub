#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
# 真机上的运行器在每个作业开始之前先运行它，不通过就不开始。装在哪里、怎么装，见 docs/dev/nightly.md。
# 只放行主干上 nightly.yml 的定时任务和手动运行。这几个变量由 GitHub 给，提交代码的人改不了；
# 判断放在这台机器上，工作流怎么改都绕不过去。
set -eu
repo=${YAIHUB_RUNNER_REPO:-yaibest/yaihub}
no() { echo "::error::这台机器只跑主干上的每晚测试，不跑这个作业：$1"; exit 1; }
[ "${GITHUB_REPOSITORY:-}" = "$repo" ] || no "仓库是 ${GITHUB_REPOSITORY:-空的}"
[ "${GITHUB_REF:-}" = refs/heads/main ] || no "不在主干上"
[ "${GITHUB_WORKFLOW_REF:-}" = "$repo/.github/workflows/nightly.yml@refs/heads/main" ] || no "不是 nightly.yml"
case "${GITHUB_EVENT_NAME:-}" in
schedule | workflow_dispatch) ;;
*) no "不是定时或手动运行，是 ${GITHUB_EVENT_NAME:-空的}" ;;
esac
