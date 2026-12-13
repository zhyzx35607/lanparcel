#!/usr/bin/env python3
import hashlib
import json
import os
import queue
import re
import shutil
import subprocess
import sys
import tempfile
import threading
import time
from pathlib import Path
from urllib.error import HTTPError
from urllib.parse import urlencode, urlsplit
from urllib.request import Request, urlopen


REPOSITORY_ROOT = Path(__file__).resolve().parents[2]
PARTIAL_BYTES = 128 * 1024
FILE_NAME = "断点续传演示.txt"
FILE_CONTENT = ("Lanparcel 断点续传演示：从中断位置继续下载。\n" * 32768).encode("utf-8")


def start_server(binary, share_dir):
    process = subprocess.Popen(
        [str(binary), "serve", "--dir", str(share_dir), "--port", "0"],
        cwd=REPOSITORY_ROOT,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
        bufsize=1,
    )
    output = []
    lines = queue.Queue()

    def collect_output():
        for line in process.stdout:
            output.append(line)
            lines.put(line)

    threading.Thread(target=collect_output, daemon=True).start()
    deadline = time.monotonic() + 20
    while time.monotonic() < deadline:
        if process.poll() is not None:
            raise RuntimeError("服务提前退出：" + "".join(output).strip())
        try:
            line = lines.get(timeout=0.2)
        except queue.Empty:
            continue
        match = re.search(r"访问地址：(http://127\.0\.0\.1:\d+\?token=[^\s]+)", line)
        if match:
            return process, match.group(1)
    stop_server(process)
    raise RuntimeError("等待服务启动超时：" + "".join(output).strip())


def stop_server(process):
    if process.poll() is not None:
        return
    process.terminate()
    try:
        process.wait(timeout=5)
    except subprocess.TimeoutExpired:
        process.kill()
        process.wait()


def create_share(server_url):
    parts = urlsplit(server_url)
    base_url = f"{parts.scheme}://{parts.netloc}"
    api_url = f"{base_url}/api/shares?{urlencode({'token': parts.query.split('=', 1)[1]})}"
    body = json.dumps({"paths": [FILE_NAME], "shareExpiresIn": "10m"}).encode("utf-8")
    request = Request(api_url, data=body, headers={"Content-Type": "application/json"})
    try:
        with urlopen(request, timeout=10) as response:
            if response.status != 201:
                raise RuntimeError(f"创建分享失败：HTTP {response.status}")
            share = json.load(response)
    except HTTPError as error:
        details = error.read(4096).decode("utf-8", errors="replace").strip()
        raise RuntimeError(f"创建分享失败：HTTP {error.code} {details}") from error
    if not share.get("files") or not share["files"][0].get("downloadURL"):
        raise RuntimeError("分享 API 未返回文件下载地址")
    return base_url + share["files"][0]["downloadURL"]


def curl_download(curl, arguments):
    result = subprocess.run(
        [curl, "--silent", "--show-error", *arguments, "--write-out", "%{http_code}\t%{size_download}"],
        capture_output=True,
        text=True,
        check=False,
    )
    if result.returncode:
        raise RuntimeError(f"curl 下载失败（退出码 {result.returncode}）：{result.stderr.strip()}")
    try:
        status, received = result.stdout.strip().split("\t", 1)
        return int(status), int(float(received))
    except (ValueError, TypeError) as error:
        raise RuntimeError(f"无法解析 curl 下载结果：{result.stdout!r}") from error


def sha256(path):
    digest = hashlib.sha256()
    with path.open("rb") as file:
        for block in iter(lambda: file.read(1024 * 1024), b""):
            digest.update(block)
    return digest.hexdigest()


def run_demo():
    go = shutil.which("go")
    curl = shutil.which("curl")
    if not go or not curl:
        raise RuntimeError("请先安装 Go 和 curl，并确保它们位于 PATH 中。")

    with tempfile.TemporaryDirectory(prefix="lanparcel-resume-demo-") as temporary:
        temp_dir = Path(temporary)
        share_dir = temp_dir / "share"
        share_dir.mkdir()
        source = share_dir / FILE_NAME
        source.write_bytes(FILE_CONTENT)
        binary = temp_dir / ("lanparcel.exe" if os.name == "nt" else "lanparcel")
        partial = temp_dir / "下载结果.txt"

        print("正在构建并启动 Lanparcel 服务……")
        subprocess.run([go, "build", "-o", str(binary), "."], cwd=REPOSITORY_ROOT, check=True)
        process, server_url = start_server(binary, share_dir)
        try:
            download_url = create_share(server_url)
            print("已通过真实 API 创建临时文件分享。")

            first_status, first_received = curl_download(
                curl,
                ["--range", f"0-{PARTIAL_BYTES - 1}", "--output", str(partial), download_url],
            )
            current_size = partial.stat().st_size
            if first_status != 206 or first_received != PARTIAL_BYTES or current_size != PARTIAL_BYTES:
                raise RuntimeError(
                    f"首次部分下载结果异常：HTTP {first_status}，接收 {first_received} 字节，文件 {current_size} 字节。"
                )
            print(f"首次下载：HTTP {first_status}，接收 {first_received} 字节，已保存 {current_size} 字节。")

            resume_status, resume_received = curl_download(
                curl,
                ["-C", "-", "--output", str(partial), download_url],
            )
            if resume_status != 206 or resume_received != len(FILE_CONTENT) - PARTIAL_BYTES:
                raise RuntimeError(
                    f"续传结果异常：HTTP {resume_status}，接收 {resume_received} 字节。"
                )
            print(f"续传下载：HTTP {resume_status}，接收 {resume_received} 字节。")

            source_hash = sha256(source)
            downloaded_hash = sha256(partial)
            if partial.stat().st_size != len(FILE_CONTENT) or source_hash != downloaded_hash:
                raise RuntimeError("SHA-256 校验失败：下载文件与源文件不一致。")
            print(f"校验通过：共 {len(FILE_CONTENT)} 字节，源文件 SHA-256 {source_hash}")
            print(f"下载文件 SHA-256：{downloaded_hash}")
        finally:
            stop_server(process)
    print("服务已停止，临时文件已清理。")


if __name__ == "__main__":
    try:
        run_demo()
    except (OSError, subprocess.CalledProcessError, RuntimeError) as error:
        print(f"演示失败：{error}", file=sys.stderr)
        sys.exit(1)
