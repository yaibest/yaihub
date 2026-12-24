# SPDX-License-Identifier: Apache-2.0
"""列出模型仓库的文件、大小和校验值，并把分支名解析成提交哈希。"""

from __future__ import annotations

from typing import Any

from common import Task, emit, run


def huggingface(task: Task) -> dict[str, Any]:
    from huggingface_hub import HfApi

    api = HfApi(endpoint=task.get("endpoint") or None, token=task.get("token") or False)
    info = api.model_info(task["id"], revision=task.get("revision") or None, files_metadata=True, timeout=60)
    files = []
    for s in info.siblings or []:
        f: dict[str, Any] = {"path": s.rfilename, "size": s.size or 0}
        if s.lfs:
            f["sha256"] = s.lfs["sha256"]
        elif s.blob_id:
            f["gitSha1"] = s.blob_id  # 小文件没有 sha256，用 git 的对象哈希核对
        files.append(f)
    return {"revision": info.sha, "files": files}


def modelscope(task: Task) -> dict[str, Any]:
    # SDK 的文件列表不带 Sha256，直接用它背后的接口。
    import requests

    base = (task.get("endpoint") or "https://www.modelscope.cn").rstrip("/")
    headers = {"User-Agent": "yaihub-node"}
    if task.get("token"):
        headers["Authorization"] = f"Bearer {task['token']}"
    r = requests.get(
        f"{base}/api/v1/models/{task['id']}/repo/files",
        params={"Revision": task.get("revision") or "master", "Recursive": "true"},
        headers=headers,
        timeout=60,
    )
    r.raise_for_status()
    body = r.json()
    if not body.get("Success", True):
        raise RuntimeError(body.get("Message") or "ModelScope 返回失败")
    data = body["Data"]
    files = [
        {"path": f["Path"], "size": f["Size"], "sha256": f.get("Sha256") or ""}
        for f in data["Files"]
        if f["Type"] == "blob"
    ]
    commit = (data.get("LatestCommitter") or {}).get("Id") or ""
    if not commit:
        newest: dict[str, Any] = max(data["Files"], key=lambda f: f.get("CommittedDate") or 0, default={})
        commit = newest.get("Revision") or ""
    return {"revision": commit, "files": files}


def main(task: Task) -> None:
    out = {"huggingface": huggingface, "modelscope": modelscope}[task["source"]](task)
    emit(type="result", **out)


if __name__ == "__main__":
    run(main)
