# SPDX-License-Identifier: Apache-2.0
"""辅助脚本的公共部分：从标准输入读任务，向标准输出逐行写 JSON。"""

from __future__ import annotations

import json
import os
import sys
import threading
from collections.abc import Callable
from typing import Any, TypedDict

_lock = threading.Lock()


class File(TypedDict):
    path: str
    size: int


class Task(TypedDict, total=False):
    source: str  # huggingface 或 modelscope
    id: str
    revision: str
    token: str
    endpoint: str
    dir: str
    files: list[File]
    workers: int


def emit(**msg: Any) -> None:  # noqa: ANN401
    with _lock:
        sys.stdout.write(json.dumps(msg, ensure_ascii=False) + "\n")
        sys.stdout.flush()


def describe(e: BaseException) -> tuple[str, bool]:
    """返回错误说明，以及是否是授权问题（重试没有意义）。"""
    name = type(e).__name__
    status = getattr(getattr(e, "response", None), "status_code", None)
    auth = status in (401, 403) or name == "GatedRepoError"
    text = " ".join(str(e).split())[:500]
    prefix = f"{status} " if status else ""
    if name == "GatedRepoError":
        prefix += "gated repo "
    return f"{prefix}{name}: {text}", auth


def run(main: Callable[[Task], None]) -> None:
    task: Task = json.load(sys.stdin)
    token = task.get("token") or ""
    try:
        main(task)
    except BaseException as e:
        msg, auth = describe(e)
        if token:
            msg = msg.replace(token, "***")
        emit(type="error", message=msg, auth=auth)
        sys.stdout.flush()
        os._exit(1)  # 不等待仍在下载的线程
