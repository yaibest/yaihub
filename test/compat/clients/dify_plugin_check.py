# SPDX-License-Identifier: Apache-2.0
# /// script
# requires-python = ">=3.12"
# dependencies = ["dify_plugin>=0.9.0,<0.11.0", "openai>=2.38.0", "requests>=2.34.2", "setuptools>=83.0.0", "tiktoken>=0.13.0"]
# ///
"""用 Dify 官方插件 OpenAI-API-compatible 的模型代码访问网关。

Dify 本身不发模型请求，都由这个插件发。这里下载固定版本的插件代码并核对摘要，不需要启动 Dify。
"""

import hashlib
import importlib.util
import os
import pathlib
import tempfile
import urllib.request

COMMIT = "97952301e386d4cc5ce1dd8057b26b1e951ff7f0"  # 插件 0.0.93
SHA256 = "fee10fa723d2885a0152d8c8c7acdab9246e80745d5fb66dfbdb17b867971d1f"
URL = f"https://raw.githubusercontent.com/langgenius/dify-official-plugins/{COMMIT}/models/openai_api_compatible/models/llm/llm.py"

with urllib.request.urlopen(URL, timeout=30) as r:
    code = r.read()
if hashlib.sha256(code).hexdigest() != SHA256:
    raise SystemExit("插件代码的摘要不对，没有运行")
path = pathlib.Path(tempfile.mkdtemp(prefix="dify-plugin-")) / "dify_llm.py"
path.write_bytes(code)
spec = importlib.util.spec_from_file_location("dify_llm", path)
plugin = importlib.util.module_from_spec(spec)
spec.loader.exec_module(plugin)

from dify_plugin.entities.model.message import PromptMessageTool, ToolPromptMessage, UserPromptMessage  # noqa: E402

model = os.environ["YAIHUB_MODEL"]
# 与 Dify 里填写的表单一致。
credentials = {
    "endpoint_url": os.environ["YAIHUB_URL"] + "/v1",
    "api_key": os.environ["YAIHUB_KEY"],
    "mode": "chat",
    "context_size": "4096",
    "function_calling_type": "tool_call",
    "stream_function_calling": "supported",
}
llm = plugin.OpenAILargeLanguageModel([])
weather = PromptMessageTool(name="get_weather", description="查询天气", parameters={"type": "object", "properties": {"city": {"type": "string"}}})


def check(ok: bool, what: str, detail: object = "") -> None:
    if not ok:
        raise SystemExit(f"没有通过：{what}：{detail}")
    print("通过：" + what)


def ask(messages: list, stream: bool, tools: list | None = None):
    return llm._invoke(model=model, credentials=dict(credentials), prompt_messages=messages, model_parameters={}, tools=tools, stream=stream, user="u")


llm.validate_credentials(model, dict(credentials))
check(True, "保存模型时的凭据校验")
try:
    llm.validate_credentials(model, credentials | {"api_key": "wrong"})
    check(False, "错误的密钥应被拒绝")
except Exception as e:
    check("401" in str(e), "错误的密钥被拒绝", e)

r = ask([UserPromptMessage(content="你好")], False)
check("词0" in r.message.content and r.usage.completion_tokens > 0, "非流式", r)

chunks = list(ask([UserPromptMessage(content="你好")], True))
text = "".join(c.delta.message.content or "" for c in chunks)
check("词0" in text and len(chunks) > 3 and chunks[-1].delta.usage.completion_tokens > 0, "流式和用量", text)

for stream in (False, True):
    question = UserPromptMessage(content='[[tool:get_weather {"city":"上海"}]]')
    out = ask([question], stream, [weather])
    if stream:
        made = [t for c in out for t in c.delta.message.tool_calls]
    else:
        made = out.message.tool_calls
    check(len(made) == 1 and made[0].function.name == "get_weather" and "上海" in made[0].function.arguments, "工具调用，流式=%s" % stream, made)
result = ask([question, plugin.AssistantPromptMessage(content="", tool_calls=made), ToolPromptMessage(content="晴，21 度", tool_call_id=made[0].id)], False, [weather])
check("晴，21 度" in result.message.content, "带着工具结果继续", result.message.content)
