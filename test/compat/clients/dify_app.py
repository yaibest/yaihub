# SPDX-License-Identifier: Apache-2.0
# /// script
# requires-python = ">=3.10"
# dependencies = ["httpx==0.28.1"]
# ///
"""在一套刚启动的 Dify 里走一遍：建管理员、从插件市场装 OpenAI-API-compatible、添加模型、建聊天助手和 Agent 应用、各聊一句。

全程只用 Dify 控制台自己的接口，做的事和手工点一样。DIFY_URL 是它的地址，YAIHUB_URL 是从 Dify 的容器里能访问到的网关地址。
"""

import base64
import json
import os
import secrets
import time

import httpx

MARKET = "https://marketplace.dify.ai/api/v1"
PLUGIN = "langgenius/openai_api_compatible"
PROVIDER = PLUGIN + "/openai_api_compatible"
dify, model = os.environ["DIFY_URL"], os.environ["YAIHUB_MODEL"]
http = httpx.Client(timeout=120)


def check(ok: object, what: str, detail: object = "") -> None:
    if not ok:
        raise SystemExit(f"没有通过：{what}：{detail}")
    print("通过：" + what, flush=True)


def console(method: str, path: str, body: object = None, want: tuple[int, ...] = (200, 201)):
    r = http.request(method, dify + "/console/api" + path, json=body, headers={"X-CSRF-Token": next((c.value for c in http.cookies.jar if "csrf" in c.name), "")})
    if r.status_code not in want:
        raise SystemExit(f"没有通过：{method} {path}：{r.status_code} {r.text[:800]}")
    return r.json() if r.content else None


# ---- 管理员 ----
for _ in range(120):  # 数据库迁移完才能用
    try:
        if http.get(dify + "/console/api/setup").status_code == 200:
            break
    except httpx.HTTPError:
        pass
    time.sleep(2)
email, password = "compat@example.com", secrets.token_urlsafe(12) + "aA1"
console("POST", "/setup", {"email": email, "name": "compat", "password": password})
console("POST", "/login", {"email": email, "password": base64.b64encode(password.encode()).decode()})
check(True, "建管理员并登录，Dify " + http.get(dify + "/console/api/setup").headers.get("X-Version", "版本不明"))

# ---- 插件 ----
found = http.post(MARKET + "/plugins/search/advanced", json={"page": 1, "page_size": 20, "query": "OpenAI-API-compatible", "category": "model"}).json()["data"]["plugins"]
plugin = next(p for p in found if p["plugin_id"] == PLUGIN)
task = console("POST", "/workspaces/current/plugin/install/marketplace", {"plugin_unique_identifiers": [plugin["latest_package_identifier"]]})
if not task.get("all_installed"):
    for _ in range(300):
        t = console("GET", "/workspaces/current/plugin/tasks/" + task["task_id"])["task"]
        if t["status"] != "running":
            break
        time.sleep(2)
    check(t["status"] == "success", "从插件市场安装 " + PLUGIN + " " + plugin["latest_version"], t)

# ---- 模型。保存时 Dify 会真的调用一次；密钥不对时要存不进去 ----
credentials = {
    "endpoint_url": os.environ["YAIHUB_URL"] + "/v1", "api_key": os.environ["YAIHUB_KEY"], "mode": "chat", "context_size": "4096", "max_tokens_to_sample": "4096",
    "function_calling_type": "tool_call", "stream_function_calling": "supported",
}
models = f"/workspaces/current/model-providers/{PROVIDER}/models/credentials"
bad = console("POST", models, {"model": model, "model_type": "llm", "credentials": credentials | {"api_key": "wrong"}}, want=(400,))
check("401" in json.dumps(bad), "密钥不对时不让保存", bad)
console("POST", models, {"model": model, "model_type": "llm", "name": "yaihub", "credentials": credentials})
listed = console("GET", "/workspaces/current/models/model-types/llm")["data"]
check(any(m["model"] == model and m["status"] == "active" for p in listed for m in p["models"]), "添加模型，凭据校验通过", listed)

# ---- 应用 ----
TOOL = {"enabled": True, "provider_id": "time", "provider_name": "time", "provider_type": "builtin", "tool_label": "current_time", "tool_name": "current_time",
        "tool_parameters": {"format": "%Y-%m-%d", "timezone": "Asia/Shanghai"}}


def app(name: str, mode: str, tools: list) -> str:
    """建一个应用，返回它的接口密钥。"""
    x = console("POST", "/apps", {"name": name, "mode": mode, "icon_type": "emoji", "icon": "🤖", "icon_background": "#FFEAD5"})
    config = console("GET", "/apps/" + x["id"])["model_config"]
    config["model"] = {"provider": PROVIDER, "name": model, "mode": "chat", "completion_params": {}}
    config["agent_mode"] = {"enabled": bool(tools), "strategy": "function_call", "max_iteration": 5, "tools": tools}
    console("POST", f"/apps/{x['id']}/model-config", config)
    return console("POST", f"/apps/{x['id']}/api-keys")["token"]


def talk(key: str, text: str) -> tuple[str, list[dict]]:
    """经应用对外的接口聊一句，返回完整的回答和收到的事件。"""
    events = []
    with http.stream("POST", dify + "/v1/chat-messages", headers={"Authorization": "Bearer " + key}, json={"inputs": {}, "query": text, "response_mode": "streaming", "user": "u"}) as r:
        for line in r.iter_lines():
            if line.startswith("data:"):
                events.append(json.loads(line[5:]))
    errors = [e for e in events if e["event"] == "error"]
    if errors or r.status_code != 200:
        raise SystemExit(f"没有通过：聊天：{r.status_code} {errors}")
    return "".join(e.get("answer", "") for e in events if e["event"] in ("message", "agent_message")), events


answer, events = talk(app("聊天助手", "chat", []), "你好")
usage = next(e for e in events if e["event"] == "message_end")["metadata"]["usage"]
check("词0" in answer and sum(e["event"] == "message" for e in events) > 3, "聊天助手：逐步返回", answer)
check(usage["prompt_tokens"] > 0 and usage["completion_tokens"] > 0, "聊天助手：Dify 记下了用量", usage)

answer, events = talk(app("Agent", "agent-chat", [TOOL]), "[[tool:current_time {}]]")
thoughts = [e for e in events if e["event"] == "agent_thought" and e.get("tool") == "current_time" and e.get("observation")]
check(thoughts and answer.lstrip().startswith("工具结果："), "Agent：调用工具，再带着结果回答", (answer, thoughts))
