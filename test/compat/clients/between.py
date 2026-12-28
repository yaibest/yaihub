# SPDX-License-Identifier: Apache-2.0
# /// script
# requires-python = ">=3.10"
# dependencies = ["openai==2.38.0"]
# ///
"""LiteLLM 或 new-api 放在前面，yaihub 当上游：对话、流式、工具调用、向量，最终用户传得过来。

上游的设置和指南里写的一样，见 docs/guide/behind-gateway.md。
"""

import json
import os
import secrets

import httpx
from openai import OpenAI

kind, front, upstream = os.environ["BETWEEN"], os.environ["BETWEEN_URL"], os.environ["BETWEEN_UPSTREAM"]
model = os.environ["YAIHUB_MODEL"]


def check(ok: bool, what: str, detail: object = "") -> None:
    if not ok:
        raise SystemExit(f"没有通过：{what}：{detail}")
    print("通过：" + what)


def new_api() -> str:
    """新装的 new-api：建管理员、一个 OpenAI 类型的渠道、一个令牌。返回令牌。"""
    http = httpx.Client(base_url=front, timeout=30)

    def call(method: str, path: str, body: object = None) -> dict:
        r = http.request(method, path, json=body)
        out = r.json()
        if r.status_code != 200 or not out.get("success"):
            raise SystemExit(f"没有通过：设置 new-api：{path} {r.status_code} {r.text}")
        return out.get("data") or {}

    password = secrets.token_urlsafe(12) + "-aA1"
    call("POST", "/api/setup", {"username": "root", "password": password, "confirmPassword": password, "SelfUseModeEnabled": True})
    me = call("POST", "/api/user/login", {"username": "root", "password": password})
    http.headers.update({"Authorization": "Bearer " + me["access_token"], "New-Api-User": str(me["user"]["id"])})
    channel = {
        "name": "yaihub", "type": 1, "base_url": upstream, "key": os.environ["YAIHUB_KEY"], "models": model, "group": "default",
        "header_override": json.dumps({"X-Yaihub-End-User": "{client_header:X-Yaihub-End-User}"}),
    }
    call("POST", "/api/channel/", {"mode": "single", "channel": channel})
    call("POST", "/api/token/", {"name": "app", "unlimited_quota": True, "expired_time": -1})
    token = call("GET", "/api/token/?p=1&size=10")["items"][0]["id"]
    return "sk-" + call("POST", f"/api/token/{token}/key")["key"]


key = new_api() if kind == "newapi" else os.environ["BETWEEN_KEY"]
client = OpenAI(base_url=front + "/v1", api_key=key, max_retries=0, timeout=60)
hello = [{"role": "user", "content": "你好"}]

r = client.chat.completions.create(model=model, messages=hello, user="from-body")
check("词0" in r.choices[0].message.content and r.usage.completion_tokens > 0, "对话", r)

chunks = list(client.chat.completions.create(model=model, messages=hello, user="from-body", stream=True, stream_options={"include_usage": True}))
texts = [c.choices[0].delta.content for c in chunks if c.choices and c.choices[0].delta.content]
check(len(texts) > 3 and "".join(texts) == r.choices[0].message.content, "流式，一块一块地到", texts)
check(any(c.usage and c.usage.completion_tokens > 0 for c in chunks), "流式的用量", chunks[-1])

tools = [{"type": "function", "function": {"name": "get_weather", "description": "查询天气", "parameters": {"type": "object", "properties": {"city": {"type": "string"}}}}}]
ask = [{"role": "user", "content": '[[tool:get_weather {"city":"上海"}]]'}]
for stream in (False, True):
    label = "工具调用" + ("，流式" if stream else "")
    if stream:
        name = args = ident = ""
        for c in client.chat.completions.create(model=model, messages=ask, tools=tools, user="from-body", stream=True):
            for t in (c.choices[0].delta.tool_calls or []) if c.choices else []:
                ident, name, args = ident or t.id, name or t.function.name, args + (t.function.arguments or "")
    else:
        t = client.chat.completions.create(model=model, messages=ask, tools=tools, user="from-body").choices[0].message.tool_calls[0]
        ident, name, args = t.id, t.function.name, t.function.arguments
    check(name == "get_weather" and json.loads(args) == {"city": "上海"}, label, (ident, name, args))
    back = [
        *ask,
        {"role": "assistant", "content": None, "tool_calls": [{"id": ident, "type": "function", "function": {"name": name, "arguments": args}}]},
        {"role": "tool", "tool_call_id": ident, "content": "上海晴，21 度"},
    ]
    r = client.chat.completions.create(model=model, messages=back, tools=tools, user="from-body")
    check("上海晴" in r.choices[0].message.content, label + "，带结果再问", r)

e = client.embeddings.create(model=model, input=["甲", "乙"], user="from-body")
check(len(e.data) == 2 and len(e.data[0].embedding) > 0 and e.usage.prompt_tokens > 0, "向量", e)

client.chat.completions.create(model=model, messages=hello, extra_headers={"X-Yaihub-End-User": "from-header"})
print("通过：用请求头写最终用户")
