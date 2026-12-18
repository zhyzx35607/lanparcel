#!/usr/bin/env python3

import json
import os
import re
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path


REPOSITORY_ROOT = Path(__file__).resolve().parents[1]
SERVER_START_TIMEOUT = 30
HTTP_TIMEOUT = 15
FILENAME = "build-matrix-recovery.bin"


class SmokeFailure(Exception):
    pass


def build_binary(binary_path):
    command = ["go", "build", "-o", str(binary_path), "."]
    try:
        result = subprocess.run(
            command,
            cwd=REPOSITORY_ROOT,
            capture_output=True,
            text=True,
            timeout=180,
            check=False,
        )
    except FileNotFoundError as error:
        raise SmokeFailure("找不到 go 命令") from error
    except subprocess.TimeoutExpired as error:
        raise SmokeFailure("go build 超时") from error

    if result.returncode != 0:
        raise SmokeFailure(f"go build 失败（退出码 {result.returncode}）")


def start_server(binary_path, share_directory, log_path):
    log_file = log_path.open("wb")
    command = [str(binary_path), "serve", "--dir", str(share_directory), "--port", "0"]
    try:
        process = subprocess.Popen(
            command,
            cwd=REPOSITORY_ROOT,
            stdout=log_file,
            stderr=subprocess.STDOUT,
        )
    except OSError:
        log_file.close()
        raise SmokeFailure("无法启动 go build 生成的服务程序") from None

    deadline = time.monotonic() + SERVER_START_TIMEOUT
    address_pattern = re.compile(r"^访问地址：(\S+)$", re.MULTILINE)
    while time.monotonic() < deadline:
        if process.poll() is not None:
            log_file.close()
            raise SmokeFailure("服务在输出本机访问地址前退出")

        log_file.flush()
        log_contents = log_path.read_text(encoding="utf-8", errors="replace")
        match = address_pattern.search(log_contents)
        if match:
            try:
                endpoint = urllib.parse.urlsplit(match.group(1))
                port = endpoint.port
                tokens = urllib.parse.parse_qs(endpoint.query).get("token", [])
            except ValueError:
                stop_server(process, log_file)
                raise SmokeFailure("服务输出的本机访问地址格式无效") from None
            if (
                endpoint.scheme != "http"
                or endpoint.hostname != "127.0.0.1"
                or port is None
                or not tokens
                or not tokens[0]
            ):
                stop_server(process, log_file)
                raise SmokeFailure("服务输出的本机访问地址格式无效")
            base_url = f"http://127.0.0.1:{port}"
            return process, log_file, base_url, tokens[0]

        time.sleep(0.1)

    stop_server(process, log_file)
    raise SmokeFailure("等待服务输出本机访问地址超时")


def stop_server(process, log_file):
    try:
        if process.poll() is None:
            try:
                process.terminate()
            except OSError:
                pass
            try:
                process.wait(timeout=5)
            except subprocess.TimeoutExpired:
                try:
                    process.kill()
                except OSError:
                    pass
                process.wait(timeout=5)
        else:
            process.wait(timeout=0)
    finally:
        if not log_file.closed:
            log_file.close()


def open_response(opener, request, description):
    try:
        return opener.open(request, timeout=HTTP_TIMEOUT)
    except urllib.error.HTTPError as error:
        raise SmokeFailure(f"{description} 返回 HTTP {error.code}") from None
    except (urllib.error.URLError, TimeoutError, OSError):
        raise SmokeFailure(f"{description} 请求失败") from None


def read_json_response(opener, request, description, expected_status):
    with open_response(opener, request, description) as response:
        if response.status != expected_status:
            raise SmokeFailure(f"{description} 返回 HTTP {response.status}，预期 {expected_status}")
        try:
            return json.loads(response.read())
        except (UnicodeDecodeError, json.JSONDecodeError):
            raise SmokeFailure(f"{description} 未返回有效 JSON") from None


def upload_multipart(opener, base_url, token, source_path, payload):
    boundary = "----LanparcelSmoke" + os.urandom(16).hex()
    body = b"".join(
        (
            f"--{boundary}\r\n".encode("ascii"),
            f'Content-Disposition: form-data; name="files"; filename="{FILENAME}"\r\n'.encode("ascii"),
            b"Content-Type: application/octet-stream\r\n\r\n",
            payload,
            f"\r\n--{boundary}--\r\n".encode("ascii"),
        )
    )
    request = urllib.request.Request(
        f"{base_url}/api/upload",
        data=body,
        headers={
            "Content-Type": f"multipart/form-data; boundary={boundary}",
            "X-Lanparcel-Token": token,
        },
        method="POST",
    )
    result = read_json_response(opener, request, "上传", 201)

    if not isinstance(result, dict):
        raise SmokeFailure("上传响应不是 JSON 对象")
    share_id = result.get("shareId")
    files = result.get("files")
    if not isinstance(share_id, str) or not share_id or not isinstance(files, list) or len(files) != 1:
        raise SmokeFailure("上传响应缺少分享编号或唯一文件信息")
    uploaded_file = files[0]
    if not isinstance(uploaded_file, dict):
        raise SmokeFailure("上传响应中的文件信息格式无效")
    if (
        uploaded_file.get("name") != source_path.name
        or uploaded_file.get("size") != len(payload)
        or uploaded_file.get("shareId") != share_id
    ):
        raise SmokeFailure("上传响应中的文件名、大小或分享编号不匹配")
    return share_id


def verify_public_share(opener, base_url, share_id, payload):
    metadata_request = urllib.request.Request(f"{base_url}/api/public-share/{share_id}")
    metadata = read_json_response(opener, metadata_request, "匿名读取分享详情", 200)

    if not isinstance(metadata, dict):
        raise SmokeFailure("公开分享详情不是 JSON 对象")
    files = metadata.get("files")
    if (
        metadata.get("id") != share_id
        or metadata.get("shareId") != share_id
        or metadata.get("itemCount") != 1
        or not isinstance(files, list)
        or len(files) != 1
    ):
        raise SmokeFailure("公开分享详情中的分享编号或文件数不匹配")

    shared_file = files[0]
    if not isinstance(shared_file, dict):
        raise SmokeFailure("公开分享详情中的文件信息格式无效")
    expected_download_url = f"/api/public-share/{share_id}/download/0"
    download_url = shared_file.get("downloadURL")
    if (
        shared_file.get("name") != FILENAME
        or shared_file.get("size") != len(payload)
        or download_url != expected_download_url
    ):
        raise SmokeFailure("公开分享详情中的文件名、大小或下载地址不匹配")

    download_request = urllib.request.Request(urllib.parse.urljoin(base_url, download_url))
    with open_response(opener, download_request, "匿名下载分享文件") as response:
        if response.status != 200:
            raise SmokeFailure(f"匿名下载分享文件返回 HTTP {response.status}，预期 200")
        downloaded = response.read()
    if downloaded != payload:
        raise SmokeFailure("匿名下载内容与上传文件逐字节比较不一致")


def run_smoke():
    with tempfile.TemporaryDirectory(prefix="lanparcel-build-matrix-") as temporary_directory:
        temporary_path = Path(temporary_directory)
        binary_name = "lanparcel.exe" if os.name == "nt" else "lanparcel"
        binary_path = temporary_path / binary_name
        share_directory = temporary_path / "share"
        share_directory.mkdir()
        source_path = temporary_path / FILENAME
        payload = bytes(range(256)) * 4 + b"\x00\x00Lanparcel build-matrix recovery\xff"
        source_path.write_bytes(payload)

        print("构建当前主机的 Lanparcel 可执行程序……", flush=True)
        build_binary(binary_path)

        process = None
        log_file = None
        try:
            print("启动真实构建产物并监听本机端口……", flush=True)
            process, log_file, base_url, token = start_server(
                binary_path,
                share_directory,
                temporary_path / "server.log",
            )
            opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))

            print("通过 HTTP 上传二进制文件……", flush=True)
            share_id = upload_multipart(opener, base_url, token, source_path, payload)

            print("匿名读取分享详情并逐字节验证下载……", flush=True)
            verify_public_share(opener, base_url, share_id, payload)
        finally:
            if process is not None and log_file is not None:
                stop_server(process, log_file)

    print("服务进程已停止，临时文件和服务数据已清理。", flush=True)


def main():
    try:
        run_smoke()
    except SmokeFailure as error:
        print(f"构建矩阵恢复冒烟验证失败：{error}", file=sys.stderr)
        return 1
    except OSError:
        print("构建矩阵恢复冒烟验证失败：文件或进程操作失败", file=sys.stderr)
        return 1

    print("构建矩阵恢复冒烟验证通过。")
    return 0


if __name__ == "__main__":
    sys.exit(main())
