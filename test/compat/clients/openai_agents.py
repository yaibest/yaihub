# SPDX-License-Identifier: Apache-2.0
# /// script
# requires-python = ">=3.10"
# dependencies = ["openai-agents==0.29.0"]
# ///
"""用 OpenAI Agents SDK 访问网关：Responses 和对话两种接口，各测非流式、流式和工具调用。"""

import asyncio
import os

from agents import (
    Agent,
    ModelSettings,
    OpenAIChatCompletionsModel,
    OpenAIResponsesModel,
    Runner,
    function_tool,
)
from openai import AsyncOpenAI

client = AsyncOpenAI(base_url=os.environ["YAIHUB_URL"] + "/v1", api_key=os.environ["YAIHUB_KEY"], max_retries=0)
name = os.environ["YAIHUB_MODEL"]
calls: list[str] = []


@function_tool
def get_weather(city: str) -> str:
    """查询城市的天气。"""
    calls.append(city)
    return f"{city}晴，21 度"


def check(ok: bool, what: str, detail: object = "") -> None:
    if not ok:
        raise SystemExit(f"没有通过：{what}：{detail}")
    print("通过：" + what)


async def main() -> None:
    for label, model in (
        ("Responses", OpenAIResponsesModel(model=name, openai_client=client)),
        ("对话", OpenAIChatCompletionsModel(model=name, openai_client=client)),
    ):
        agent = Agent(name="t", instructions="你是助手", model=model, tools=[get_weather], model_settings=ModelSettings(include_usage=True))
        r = await Runner.run(agent, "你好")
        check("词0" in r.final_output, label + " 非流式", r.final_output)
        check(r.context_wrapper.usage.output_tokens > 0, label + " 用量", r.context_wrapper.usage)

        s = Runner.run_streamed(agent, "你好")
        deltas = [e.data.delta async for e in s.stream_events() if e.type == "raw_response_event" and e.data.type == "response.output_text.delta"]
        check(len(deltas) > 3 and "".join(deltas) == s.final_output, label + " 流式", deltas)

        calls.clear()
        r = await Runner.run(agent, '[[tool:get_weather {"city":"上海"}]]')
        check(calls == ["上海"] and "上海晴" in r.final_output, label + " 工具调用", r.final_output)

    # 接续对话：两个副本，每次都要回到保存历史的那一个。
    agent = Agent(name="t", model=OpenAIResponsesModel(model=name, openai_client=client))
    for _ in range(6):
        a = await Runner.run(agent, "第一句")
        b = await Runner.run(agent, "第二句", previous_response_id=a.last_response_id)
        if "接着前面 2 条" not in b.final_output:
            check(False, "previous_response_id", b.final_output)
    check(True, "previous_response_id 回到原来的副本")


asyncio.run(main())
