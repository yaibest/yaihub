# SPDX-License-Identifier: Apache-2.0
from __future__ import annotations

import hashlib
import json
import os
import subprocess
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import pytest

HERE = Path(__file__).parent.parent
SHA = "a" * 40
BIG = os.urandom(300_000)
SMALL = b'{"a":1}'
FILES = {"config.json": SMALL, "sub/model.safetensors": BIG}


class Hub(BaseHTTPRequestHandler):
    """模拟 Hugging Face 和 ModelScope 的接口，只有这里用到的部分。"""

    ranges: list[str | None] = []
    auth: list[str | None] = []
    status = 200

    def log_message(self, *a):
        pass

    def reply(self, body: bytes, code=200, **headers):
        self.send_response(code)
        for k, v in headers.items():
            self.send_header(k.replace("_", "-"), v)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(body)

    def do_HEAD(self):
        self.do_GET()

    def do_GET(self):
        Hub.auth.append(self.headers.get("Authorization"))
        if Hub.status != 200:
            return self.reply(b"{}", Hub.status, X_Error_Code="GatedRepo")
        if self.path.startswith("/api/v1/models/o/m/repo/files"):
            files = [
                {"Path": k, "Size": len(v), "Type": "blob", "Sha256": hashlib.sha256(v).hexdigest()}
                for k, v in FILES.items()
            ]
            files.append({"Path": "sub", "Size": 0, "Type": "tree"})
            body = {"Success": True, "Data": {"Files": files, "LatestCommitter": {"Id": SHA}}}
            return self.reply(json.dumps(body).encode())
        if self.path.startswith("/api/models/o/m"):
            sib = [
                {"rfilename": "config.json", "size": len(SMALL), "blobId": "b" * 40},
                {
                    "rfilename": "sub/model.safetensors",
                    "size": len(BIG),
                    "blobId": "c" * 40,
                    "lfs": {"size": len(BIG), "sha256": hashlib.sha256(BIG).hexdigest(), "pointerSize": 1},
                },
            ]
            return self.reply(json.dumps({"id": "o/m", "sha": SHA, "siblings": sib}).encode())
        for k, v in FILES.items():
            if self.path.split("?")[0].endswith(f"/resolve/{SHA}/{k}"):
                rng = self.headers.get("Range")
                Hub.ranges.append(rng)
                start = int(rng.split("=")[1].split("-")[0]) if rng else 0
                extra = {"Content_Range": f"bytes {start}-{len(v) - 1}/{len(v)}"} if rng else {}
                return self.reply(v[start:], 206 if rng else 200, ETag='"x"', X_Repo_Commit=SHA, **extra)
        self.reply(b"", 404)


@pytest.fixture
def hub():
    Hub.ranges, Hub.auth, Hub.status = [], [], 200
    s = ThreadingHTTPServer(("127.0.0.1", 0), Hub)
    threading.Thread(target=s.serve_forever, daemon=True).start()
    yield f"http://127.0.0.1:{s.server_port}"
    s.shutdown()


def call(script: str, task: dict, **env) -> tuple[int, list[dict], str]:
    e = {"PATH": os.environ["PATH"], "HOME": task.get("dir", "/tmp"), "NO_PROXY": "*", "HF_HUB_DISABLE_XET": "1", **env}
    p = subprocess.run(
        [sys.executable, HERE / script], input=json.dumps(task), capture_output=True, text=True, env=e, timeout=60
    )
    return p.returncode, [json.loads(x) for x in p.stdout.splitlines()], p.stdout + p.stderr


def test_list(hub):
    code, out, _ = call("list_files.py", {"source": "huggingface", "id": "o/m", "revision": "main", "endpoint": hub})
    assert code == 0
    assert out[0]["revision"] == SHA
    assert out[0]["files"][0] == {"path": "config.json", "size": len(SMALL), "gitSha1": "b" * 40}
    assert out[0]["files"][1]["sha256"] == hashlib.sha256(BIG).hexdigest()
    code, out, _ = call("list_files.py", {"source": "modelscope", "id": "o/m", "endpoint": hub})
    assert code == 0
    assert out[0]["revision"] == SHA
    assert [f["path"] for f in out[0]["files"]] == list(FILES)


def test_resume_and_token(hub, tmp_path):
    """没有 Xet 时从中断处按字节续传；令牌只出现在请求头里。"""
    d = tmp_path / "m"
    (d / "sub").mkdir(parents=True)
    (d / "sub/model.safetensors.part").write_bytes(BIG[:100_000])
    files = [{"path": k, "size": len(v)} for k, v in FILES.items()]
    task = {
        "source": "huggingface",
        "id": "o/m",
        "revision": SHA,
        "endpoint": hub,
        "dir": str(d),
        "files": files,
        "token": "hf_secret",
    }
    code, out, raw = call("download.py", task)
    assert code == 0, raw
    assert "bytes=100000-" in Hub.ranges
    assert "Bearer hf_secret" in Hub.auth
    assert "hf_secret" not in raw
    for k, v in FILES.items():
        assert (d / k).read_bytes() == v
    assert out[-1] == {"type": "done"}
    assert sorted(str(p.relative_to(d)) for p in d.rglob("*") if p.is_file()) == sorted(FILES)
    Hub.ranges.clear()
    assert call("download.py", task)[0] == 0
    assert Hub.ranges == []  # 已完整的文件不再下载


def test_auth_error(hub):
    Hub.status = 403
    code, out, raw = call(
        "list_files.py", {"source": "huggingface", "id": "o/m", "endpoint": hub, "token": "hf_secret"}
    )
    assert code == 1
    assert out[-1]["type"] == "error"
    assert out[-1]["auth"] is True
    assert "hf_secret" not in raw


def test_path_escape(hub, tmp_path):
    task = {
        "source": "huggingface",
        "id": "o/m",
        "revision": SHA,
        "endpoint": hub,
        "dir": str(tmp_path / "m"),
        "files": [{"path": "../x", "size": 1}],
    }
    code, out, _ = call("download.py", task)
    assert code == 1
    assert "不合法" in out[-1]["message"]
