#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
# 真机上的运行器在每个作业开始之前先运行它，不通过就不开始。装在哪里、怎么装，见 docs/dev/nightly.md。
# 只放行主干上 nightly.yml 的定时任务和手动运行。这几个变量由 GitHub 给，提交代码的人改不了；
# 判断放在这台机器上，工作流怎么改都绕不过去。
set -eu
repo=yaibest/yaihub
no() {
  set +eu # 下面哪一句出错，都要走到最后
  echo "$(date '+%F %T') 不放行：$1（${GITHUB_WORKFLOW_REF:-}，运行编号 ${GITHUB_RUN_ID:-}）" | tee -a "${YAIHUB_RUNNER_LOG:-$HOME/refused.log}"
  # 只返回失败不够：写了 if: always() 的步骤还会跑（对照过 actions/runner v2.339.1 的 StepsRunner.cs）。
  # 直接结束执行这个作业的进程，后面的步骤和容器都不会开始；运行器会接着等下一个作业。
  p=$PPID
  while [ "$p" -gt 1 ]; do
    up=$(ps -o ppid= -p "$p" | tr -d ' ') name=$(ps -o comm= -p "$p")
    case $name in *Runner.Worker*) kill -9 "$p"; exit 1 ;; esac
    p=${up:-1}
  done
  kill -9 "$PPID"
  exit 1
}
[ "${GITHUB_REPOSITORY:-}" = "$repo" ] || no "仓库是 ${GITHUB_REPOSITORY:-空的}"
[ "${GITHUB_REF:-}" = refs/heads/main ] || no "不在主干上，在 ${GITHUB_REF:-空的}"
[ "${GITHUB_WORKFLOW_REF:-}" = "$repo/.github/workflows/nightly.yml@refs/heads/main" ] || no "不是 nightly.yml"
case "${GITHUB_EVENT_NAME:-}" in
schedule | workflow_dispatch) ;;
*) no "不是定时或手动运行，是 ${GITHUB_EVENT_NAME:-空的}" ;;
esac
