#!/usr/bin/env python3
"""通过真实 HTTP 请求验证分享、下载、重启恢复和过期拒绝流程。"""

from __future__ import annotations

import argparse
import json
import subprocess
import sys
import tempfile
from pathlib import Path
from urllib.parse import parse_qs, urlsplit

from smoke_share_expiry import (
    SmokeCheckError,
    build_server,
    check,
    http_request,
    start_server,
    stop_server,
    verify_active_share,
    verify_expired_share,
)


def multipart_file_body(file_name: str, content: bytes) -> tuple[str, bytes]:
    """构造 UTF-8 multipart 请求体，不依赖本地文件名。"""

    boundary = "----lanparcel-smoke-transfer-recovery"
    header = (
        f"--{boundary}\r\n"
        'Content-Disposition: form-data; name="files"; '
        f'filename="{file_name}"\r\n'
        "Content-Type: application/octet-stream\r\n"
        "\r\n"
    ).encode("utf-8")
    return (
        f"multipart/form-data; boundary={boundary}",
        header + content + f"\r\n--{boundary}--\r\n".encode("ascii"),
    )


def parse_json(body: bytes, context: str) -> dict[str, object]:
    try:
        value = json.loads(body)
    except json.JSONDecodeError as error:
        raise SmokeCheckError(f"{context} 不是有效 JSON：{error}") from error
    check(isinstance(value, dict), f"{context} 不是 JSON 对象")
    return value


def upload_share(
    base_url: str, token: str, file_name: str, content: bytes
) -> dict[str, object]:
    content_type, body = multipart_file_body(file_name, content)
    status, _, response_body = http_request(
        f"{base_url}/api/upload?shareExpiresIn=10m",
        method="POST",
        headers={
            "Content-Type": content_type,
            "Content-Length": str(len(body)),
            "X-Lanparcel-Token": token,
        },
        body=body,
    )
    check(
        status == 201,
        f"multipart 上传返回 HTTP {status}："
        f"{response_body.decode('utf-8', errors='replace').strip()}",
    )
    response = parse_json(response_body, "上传响应")
    share_id = response.get("shareId")
    short_url = response.get("shortURL")
    files = response.get("files")
    check(isinstance(share_id, str) and share_id, "上传响应缺少 shareId")
    check(isinstance(short_url, str) and short_url, "上传响应缺少 shortURL")
    check(isinstance(files, list) and len(files) == 1, "上传响应缺少文件信息")
    file_info = files[0]
    check(isinstance(file_info, dict), "上传响应中的文件元数据无效")
    check(
        file_info.get("name") == file_name and file_info.get("size") == len(content),
        "上传响应中的文件元数据与源文件不一致",
    )
    check(
        urlsplit(short_url).path == f"/s/{share_id}",
        "上传响应中的 shortURL 未指向公开分享页面",
    )
    return response


def expire_manifest(share_directory: Path, share_id: str) -> None:
    manifest_path = share_directory / ".lanparcel" / "qr-shares.json"
    try:
        manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as error:
        raise SmokeCheckError(f"无法读取分享清单：{error}") from error
    check(isinstance(manifest, dict), "分享清单不是 JSON 对象")
    share = manifest.get(share_id)
    check(isinstance(share, dict), "上传的分享未写入清单")
    check(share.get("expiresAt"), "上传的分享未保存过期时间")
    share["expiresAt"] = "2000-01-01T00:00:00Z"
    try:
        manifest_path.write_text(
            json.dumps(manifest, ensure_ascii=False, indent=2) + "\n", encoding="utf-8"
        )
    except OSError as error:
        raise SmokeCheckError(f"无法更新分享清单：{error}") from error


def run_smoke_check(temp_directory: Path) -> dict[str, str]:
    share_directory = temp_directory / "share"
    share_directory.mkdir()
    binary_path = temp_directory / "lanparcel"
    build_server(binary_path)

    process: subprocess.Popen[str] | None = None
    try:
        process, access_url = start_server(binary_path, share_directory)
        access = urlsplit(access_url)
        base_url = f"{access.scheme}://{access.netloc}"
        token = parse_qs(access.query).get("token", [""])[0]
        check(token != "", "服务启动时未提供访问口令")

        status, _, _ = http_request(
            f"{base_url}/", headers={"X-Lanparcel-Token": token}
        )
        check(status == 200, f"带口令的服务检查返回 HTTP {status}")

        file_name = "恢复后文件-重启验证.txt"
        fixture_path = temp_directory / file_name
        fixture_path.write_text("重启后仍应能验证到这份中文文件。\n", encoding="utf-8")
        content = fixture_path.read_bytes()
        share = upload_share(base_url, token, file_name, content)
        share_id = str(share["shareId"])
        verify_active_share(base_url, share, file_name, content)

        stop_server(process)
        process = None
        process, access_url = start_server(binary_path, share_directory)
        access = urlsplit(access_url)
        base_url = f"{access.scheme}://{access.netloc}"
        verify_active_share(base_url, share, file_name, content)

        stop_server(process)
        process = None
        expire_manifest(share_directory, share_id)

        process, access_url = start_server(binary_path, share_directory)
        access = urlsplit(access_url)
        base_url = f"{access.scheme}://{access.netloc}"
        verify_expired_share(base_url, share_id, file_name)
        return {
            "分享下载": f"{file_name}：HTTP 201 创建分享，HTTP 200 下载，{len(content)} 字节逐字节一致",
            "重启恢复": "以相同目录重启后，原分享仍以 HTTP 200 下载且内容一致",
            "过期拒绝": "已隐藏过期分享元数据，并以 HTTP 410 拒绝下载",
        }
    finally:
        if process is not None:
            stop_server(process)


def main() -> int:
    parser = argparse.ArgumentParser(description="验证文件分享下载、重启恢复与过期拒绝")
    parser.add_argument(
        "--keep-temp-directory",
        action="store_true",
        help="保留临时目录和真实编译产物，以便审计",
    )
    arguments = parser.parse_args()

    try:
        if arguments.keep_temp_directory:
            directory = Path(
                tempfile.mkdtemp(
                    prefix="lanparcel-smoke-transfer-recovery-",
                    dir=tempfile.gettempdir(),
                )
            )
            report = run_smoke_check(directory)
            report["临时目录"] = str(directory)
            report["编译产物"] = str(directory / "lanparcel")
        else:
            with tempfile.TemporaryDirectory(
                prefix="lanparcel-smoke-transfer-recovery-", dir=tempfile.gettempdir()
            ) as directory:
                report = run_smoke_check(Path(directory))
        print(json.dumps(report, ensure_ascii=False, indent=2))
        return 0
    except SmokeCheckError as error:
        print(f"冒烟检查失败：{error}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
