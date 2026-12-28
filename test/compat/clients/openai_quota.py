# SPDX-License-Identifier: Apache-2.0
# /// script
# requires-python = ">=3.10"
# dependencies = ["openai==2.38.0"]
# ///
"""额度用完时，OpenAI 的 SDK 应当立刻报错，不反复重试。重试次数用 SDK 的默认值。"""

import os
import time

import httpx
from openai import OpenAI, RateLimitError

sent: list[str] = []
client = OpenAI(
    base_url=os.environ["YAIHUB_URL"] + "/v1",
    api_key=os.environ["YAIHUB_QUOTA_KEY"],
    http_client=httpx.Client(event_hooks={"request": [lambda r: sent.append(r.url.path)]}),
)
messages = [{"role": "user", "content": "你好"}]


def check(ok: bool, what: str, detail: object = "") -> None:
    if not ok:
        raise SystemExit(f"没有通过：{what}：{detail}")
    print("通过：" + what)


client.chat.completions.create(model=os.environ["YAIHUB_MODEL"], messages=messages)
check(client.max_retries > 0, "SDK 默认会重试")
for stream in (False, True):
    sent.clear()
    began = time.monotonic()
    try:
        client.chat.completions.create(model=os.environ["YAIHUB_MODEL"], messages=messages, stream=stream)
        raise SystemExit("没有通过：额度用完了还能用")
    except RateLimitError as e:
        check(e.code == "insufficient_quota" and e.type == "insufficient_quota", "错误代码是 insufficient_quota", e.body)
        check("恢复" in e.message, "写明什么时候恢复", e.message)
    check(len(sent) == 1, "只发了一次，没有重试", sent)
    check(time.monotonic() - began < 1, "立刻返回")
