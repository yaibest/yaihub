# SPDX-License-Identifier: Apache-2.0
"""按给定的文件清单下载到目录。只负责下载，校验由节点代理完成。

断点续传：
- Hugging Face 开启 Xet 时，以文件为单位续传（官方 SDK 的临时文件名是随机的，无法接着写）。
- 关闭 Xet 时，由本脚本按字节续传。
- ModelScope 由官方 SDK 按字节续传。
"""

from __future__ import annotations

import os
import shutil
import threading
import time
from concurrent.futures import ThreadPoolExecutor, as_completed
from pathlib import Path

from common import File, Task, emit, run

PART = ".part"


def xet_enabled() -> bool:
    return os.environ.get("HF_HUB_DISABLE_XET", "0").lower() not in ("1", "true", "yes", "on")


def fetch_hf(task: Task, f: File, dst: Path) -> None:
    from huggingface_hub import hf_hub_download, hf_hub_url
    from huggingface_hub.file_download import http_get
    from huggingface_hub.utils import build_hf_headers

    endpoint = task.get("endpoint") or None
    token: str | bool = task.get("token") or False
    if xet_enabled():
        hf_hub_download(
            task["id"], f["path"], revision=task["revision"], local_dir=task["dir"], token=token, endpoint=endpoint
        )
        return
    part = dst.with_name(dst.name + PART)
    part.parent.mkdir(parents=True, exist_ok=True)
    have = part.stat().st_size if part.exists() else 0
    if have > f["size"]:
        part.unlink()
        have = 0
    if have < f["size"] or f["size"] == 0:
        url = hf_hub_url(task["id"], f["path"], revision=task["revision"], endpoint=endpoint)
        with part.open("ab") as w:
            http_get(url, w, resume_size=have, headers=build_hf_headers(token=token), expected_size=f["size"])
    part.replace(dst)


def fetch_ms(task: Task, f: File, dst: Path) -> None:
    from modelscope.hub.file_download import model_file_download

    model_file_download(
        task["id"],
        f["path"],
        revision=task["revision"],
        local_dir=task["dir"],
        token=task.get("token") or None,
        endpoint=task.get("endpoint") or None,
    )
    if not dst.exists():
        raise RuntimeError(f"下载后找不到文件 {f['path']}")


def used_bytes(root: Path) -> int:
    """已写入磁盘的字节数；稀疏文件按实际占用计算。"""
    total = 0
    for base, _, names in os.walk(root):
        for n in names:
            try:
                st = os.stat(os.path.join(base, n))
            except OSError:
                continue
            total += min(st.st_size, st.st_blocks * 512)
    return total


def report(root: Path, stop: threading.Event) -> None:
    while not stop.wait(1):
        emit(type="progress", done=used_bytes(root))


def clean(root: Path) -> None:
    """删除上次中断留下、无法复用的临时文件。"""
    for p in (root / ".cache").rglob("*.incomplete"):
        p.unlink(missing_ok=True)


def main(task: Task) -> None:
    root = Path(task["dir"])
    root.mkdir(parents=True, exist_ok=True)
    clean(root)
    fetch = {"huggingface": fetch_hf, "modelscope": fetch_ms}[task["source"]]
    stop = threading.Event()
    threading.Thread(target=report, args=(root, stop), daemon=True).start()

    def one(f: File) -> str:
        dst = root / f["path"]
        if dst.is_symlink() or not dst.resolve().is_relative_to(root.resolve()):
            raise RuntimeError(f"文件路径不合法：{f['path']}")
        if not (dst.exists() and dst.stat().st_size == f["size"]):
            for attempt in range(3):
                try:
                    fetch(task, f, dst)
                    break
                except (OSError, RuntimeError):
                    if attempt == 2:
                        raise
                    time.sleep(2 << attempt)
            got = dst.stat().st_size
            if got != f["size"]:
                dst.unlink()
                raise RuntimeError(f"{f['path']} 大小不对：应为 {f['size']} 字节，实际 {got} 字节")
        return f["path"]

    # 大文件先开始，尽量让各线程同时结束。
    files = sorted(task["files"], key=lambda f: -f["size"])
    with ThreadPoolExecutor(task.get("workers") or 4) as pool:
        for done in as_completed([pool.submit(one, f) for f in files]):
            emit(type="file", path=done.result())
    stop.set()
    shutil.rmtree(root / ".cache", ignore_errors=True)
    shutil.rmtree(root / "._____temp", ignore_errors=True)
    for name in (".msc", ".mv", ".mdl"):  # ModelScope 留下的元数据
        (root / name).unlink(missing_ok=True)
    emit(type="done")


if __name__ == "__main__":
    run(main)
