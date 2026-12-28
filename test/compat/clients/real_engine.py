# SPDX-License-Identifier: Apache-2.0
# /// script
# requires-python = ">=3.10"
# dependencies = ["openai==3.76.1", "anthropic==2.25.0"]
# ///
"""经网关访问真的 vLLM：对话、Responses、Anthropic Messages 三种接口，各测非流式、流式和工具调用，再测接续对话和 LoRA。

由 test/e2e/real_test.go 运行。最后一行打印每个服务的请求数和 token 数，供它和平台记下的用量核对。
"""

import collections
import json
import os

from anthropic import Anthropic
from openai import OpenAI

url, key, base = os.environ["YAIHUB_URL"], os.environ["YAIHUB_KEY"], os.environ["YAIHUB_MODEL"]
client = OpenAI(base_url=url + "/v1", api_key=key, max_retries=0, timeout=300)
claude = Anthropic(base_url=url, api_key=key, max_retries=0, timeout=300)
totals: dict[str, list[int]] = collections.defaultdict(lambda: [0, 0, 0])  # 服务 → 请求数、输入、输出

HELLO = "用一句话介绍你自己。/no_think"
WEATHER = "上海现在天气怎么样？/no_think"
SCHEMA = {"type": "object", "properties": {"city": {"type": "string", "description": "城市名"}}, "required": ["city"]}
ABOUT = "查询城市现在的天气"


def check(ok: object, what: str, detail: object = "") -> None:
    if not ok:
        raise SystemExit(f"没有通过：{what}：{detail}")
    print("通过：" + what, flush=True)


def count(model: str, prompt: int, output: int) -> None:
    t = totals[model]
    t[0], t[1], t[2] = t[0] + 1, t[1] + prompt, t[2] + output


def count_claude(u) -> None:
    """Anthropic 的 input_tokens 不含命中缓存的部分，平台记的是全部。"""
    count(base, u.input_tokens + (u.cache_read_input_tokens or 0) + (u.cache_creation_input_tokens or 0), u.output_tokens)


def chat(model: str, text: str, **extra: object):
    r = client.chat.completions.create(model=model, messages=[{"role": "user", "content": text}], max_tokens=200, temperature=0, **extra)
    count(model, r.usage.prompt_tokens, r.usage.completion_tokens)
    return r


# ---- 对话 ----
r = chat(base, HELLO)
plain = r.choices[0].message.content
check(plain.strip() and r.model == base, "对话：非流式", r)

chunks = list(client.chat.completions.create(model=base, messages=[{"role": "user", "content": HELLO}], max_tokens=200, temperature=0, stream=True, stream_options={"include_usage": True}))
text = "".join(c.choices[0].delta.content or "" for c in chunks if c.choices)
usage = chunks[-1].usage
count(base, usage.prompt_tokens, usage.completion_tokens)
check(text == plain and len(chunks) > 5, "对话：流式，和非流式的内容一样", (text, plain))

tools = [{"type": "function", "function": {"name": "get_weather", "description": ABOUT, "parameters": SCHEMA}}]
m = chat(base, WEATHER, tools=tools).choices[0].message
check(m.tool_calls and m.tool_calls[0].function.name == "get_weather" and "上海" in json.loads(m.tool_calls[0].function.arguments)["city"], "对话：返回结构化的 tool_calls", m)

# ---- Responses ----
r = client.responses.create(model=base, input=HELLO, max_output_tokens=200, temperature=0)
count(base, r.usage.input_tokens, r.usage.output_tokens)
check(r.output_text.strip() and r.status == "completed" and r.model == base, "Responses：非流式", r)

deltas, done = [], None
for e in client.responses.create(model=base, input=HELLO, max_output_tokens=200, temperature=0, stream=True):
    if e.type == "response.output_text.delta":
        deltas.append(e.delta)
    if e.type == "response.completed":
        done = e.response
count(base, done.usage.input_tokens, done.usage.output_tokens)
check(len(deltas) > 3 and "".join(deltas) == done.output_text, "Responses：流式", (deltas, done))

r = client.responses.create(model=base, input=WEATHER, max_output_tokens=200, temperature=0, tools=[{"type": "function", "name": "get_weather", "description": ABOUT, "parameters": SCHEMA}])
count(base, r.usage.input_tokens, r.usage.output_tokens)
calls = [x for x in r.output if x.type == "function_call"]
check(calls and calls[0].name == "get_weather" and "上海" in json.loads(calls[0].arguments)["city"], "Responses：工具调用", r)

# 历史只在处理上一句的那个副本里。两个副本，去错一次就会报错或答不上来。
for i in range(6):
    number = str(4100 + i * 37)
    a = client.responses.create(model=base, input=f"请记住这个数字：{number}。只回答“好”。/no_think", max_output_tokens=50, temperature=0)
    b = client.responses.create(model=base, input="我刚才让你记住的数字是多少？只回答数字。/no_think", previous_response_id=a.id, max_output_tokens=50, temperature=0)
    for x in (a, b):
        count(base, x.usage.input_tokens, x.usage.output_tokens)
    if number not in b.output_text:
        check(False, "Responses：接续对话", (number, b.output_text))
check(True, "Responses：接续对话 6 次，每次都回到保存历史的副本")

# ---- Anthropic Messages ----
ask = {"model": base, "max_tokens": 200, "extra_body": {"temperature": 0}}  # 这个 SDK 不再有 temperature 参数
r = claude.messages.create(messages=[{"role": "user", "content": HELLO}], **ask)
count_claude(r.usage)
check(any(b.type == "text" and b.text.strip() for b in r.content) and r.model == base, "Messages：非流式", r)

with claude.messages.stream(messages=[{"role": "user", "content": HELLO}], **ask) as s:
    parts = list(s.text_stream)
    final = s.get_final_message()
count_claude(final.usage)
check(len(parts) > 3 and "".join(parts) == "".join(b.text for b in final.content if b.type == "text"), "Messages：流式", (parts, final))

weather = {"name": "get_weather", "description": ABOUT, "input_schema": SCHEMA}
r = claude.messages.create(messages=[{"role": "user", "content": WEATHER}], tools=[weather], **ask)
count_claude(r.usage)
use = [b for b in r.content if b.type == "tool_use"]
check(use and use[0].name == "get_weather" and "上海" in use[0].input["city"] and r.stop_reason == "tool_use", "Messages：工具调用", r)

n = claude.messages.count_tokens(model=base, messages=[{"role": "user", "content": HELLO}]).input_tokens
check(n > 0, "Messages：count_tokens", n)

# ---- LoRA：zero 的权重全是 0，回答应当和原模型一样；loud 的权重很大，回答应当不一样。
# 回答里的 model 是引擎写的，网关不改，正好看得出用的是哪个适配器 ----
zero, loud = base + "-zero", base + "-loud"
check({base, zero, loud} <= {m.id for m in client.models.list()}, "列出每个适配器的服务")
r = chat(zero, HELLO)
check(r.choices[0].message.content == plain and r.model == "zero", "LoRA：全 0 的适配器，回答和原模型一样", (r, plain))
r = chat(loud, HELLO)
check(r.choices[0].message.content != plain and r.model == "loud", "LoRA：另一个适配器，回答不一样", r)

print(json.dumps(totals))
