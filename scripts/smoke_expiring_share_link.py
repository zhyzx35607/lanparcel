#!/usr/bin/env python3
"""Smoke-test expiring and revoked file shares through a real LanParcel server."""

from __future__ import annotations

import json
import queue
import re
import subprocess
import tempfile
import threading
import time
from datetime import datetime, timedelta, timezone
from email.message import Message
from pathlib import Path
from urllib.error import HTTPError, URLError
from urllib.parse import parse_qs, urlsplit
from urllib.request import Request, urlopen


REPOSITORY_ROOT = Path(__file__).resolve().parent.parent
STARTUP_TIMEOUT_SECONDS = 15
REQUEST_TIMEOUT_SECONDS = 15
ACCESS_URL_PATTERN = re.compile(
    r"访问地址：(http://127\.0\.0\.1:\d+/\?token=[^\s]+)"
)
FILE_NAME = "临时交付.txt"
FILE_CONTENT = "LanParcel 分享有效期与撤销烟测内容。\n".encode("utf-8")


class SmokeCheckError(RuntimeError):
    """Raised when an end-to-end smoke check fails."""


def check(condition: bool, message: str) -> None:
    if not condition:
        raise SmokeCheckError(message)


def build_server(binary_path: Path) -> None:
    try:
        result = subprocess.run(
            ["go", "build", "-o", str(binary_path), "."],
            cwd=REPOSITORY_ROOT,
            capture_output=True,
            text=True,
            check=False,
        )
    except OSError as error:
        raise SmokeCheckError(f"无法运行 Go 构建：{error}") from error
    if result.returncode != 0:
        details = ((result.stdout or "") + (result.stderr or "")).strip()
        suffix = f"：\n{details}" if details else ""
        raise SmokeCheckError(f"LanParcel 构建失败{suffix}")


def _read_server_output(
    process: subprocess.Popen[str], lines: queue.Queue[str | None]
) -> None:
    stream = process.stdout
    if stream is None:
        lines.put(None)
        return
    try:
        for line in stream:
            lines.put(line)
    finally:
        lines.put(None)


def stop_server(process: subprocess.Popen[str]) -> None:
    if process.poll() is not None:
        return
    process.terminate()
    try:
        process.wait(timeout=5)
    except subprocess.TimeoutExpired:
        process.kill()
        process.wait(timeout=5)


def start_server(
    binary_path: Path, share_directory: Path
) -> tuple[subprocess.Popen[str], str]:
    try:
        process = subprocess.Popen(
            [str(binary_path), "serve", "--dir", str(share_directory), "--port", "0"],
            cwd=REPOSITORY_ROOT,
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            text=True,
            bufsize=1,
        )
    except OSError as error:
        raise SmokeCheckError(f"无法启动 LanParcel 服务：{error}") from error

    lines: queue.Queue[str | None] = queue.Queue()
    threading.Thread(
        target=_read_server_output, args=(process, lines), daemon=True
    ).start()
    output: list[str] = []
    deadline = time.monotonic() + STARTUP_TIMEOUT_SECONDS
    try:
        while time.monotonic() < deadline:
            if process.poll() is not None and lines.empty():
                break
            try:
                line = lines.get(timeout=0.1)
            except queue.Empty:
                continue
            if line is None:
                break
            output.append(line)
            match = ACCESS_URL_PATTERN.search(line)
            if match:
                return process, match.group(1)
        details = "".join(output).strip()
        suffix = f"：\n{details}" if details else ""
        raise SmokeCheckError(f"LanParcel 服务未能启动{suffix}")
    except BaseException:
        stop_server(process)
        raise


def http_request(
    url: str,
    *,
    method: str = "GET",
    headers: dict[str, str] | None = None,
    body: bytes | None = None,
) -> tuple[int, Message, bytes]:
    request = Request(url, data=body, headers=headers or {}, method=method)
    try:
        with urlopen(request, timeout=REQUEST_TIMEOUT_SECONDS) as response:
            return response.status, response.headers, response.read()
    except HTTPError as error:
        return error.code, error.headers, error.read()
    except (OSError, URLError) as error:
        raise SmokeCheckError(f"真实 HTTP 请求失败（{method} {url}）：{error}") from error


def create_share(
    base_url: str, access_token: str, *, expiry: str
) -> dict[str, object]:
    payload = json.dumps(
        {"paths": [FILE_NAME], "shareExpiresIn": expiry}, ensure_ascii=False
    ).encode("utf-8")
    status, _, body = http_request(
        f"{base_url}/api/share-links",
        method="POST",
        headers={
            "Content-Type": "application/json",
            "X-Lanparcel-Token": access_token,
        },
        body=payload,
    )
    check(
        status == 201,
        f"创建分享接口返回 HTTP {status}：{body.decode('utf-8', errors='replace').strip()}",
    )
    try:
        share = json.loads(body)
    except json.JSONDecodeError as error:
        raise SmokeCheckError(f"创建分享接口未返回有效 JSON：{error}") from error
    check(isinstance(share, dict), "创建分享接口未返回 JSON 对象")
    share_id = share.get("shareId") or share.get("id")
    owner_token = share.get("ownerToken")
    share_url = share.get("shortURL") or share.get("shareURL")
    check(isinstance(share_id, str) and bool(share_id), "创建分享响应缺少分享编号")
    check(isinstance(owner_token, str) and bool(owner_token), "创建分享响应缺少创建者凭据")
    check(isinstance(share_url, str) and bool(share_url), "创建分享响应缺少公开链接")
    check(urlsplit(share_url).path == f"/s/{share_id}", "公开链接未指向分享页面")
    share["shareId"] = share_id
    share["ownerToken"] = owner_token
    share["shortURL"] = share_url
    return share


def json_response(url: str) -> dict[str, object]:
    status, headers, body = http_request(url)
    check(status == 200, f"分享详情接口返回 HTTP {status}")
    check(headers.get_content_type() == "application/json", "分享详情接口未返回 JSON")
    try:
        response = json.loads(body)
    except json.JSONDecodeError as error:
        raise SmokeCheckError(f"分享详情接口未返回有效 JSON：{error}") from error
    check(isinstance(response, dict), "分享详情接口未返回 JSON 对象")
    return response


def verify_active_share(base_url: str, share: dict[str, object]) -> None:
    share_id = str(share["shareId"])
    page_status, page_headers, page_body = http_request(f"{base_url}/s/{share_id}")
    page = page_body.decode("utf-8", errors="replace")
    check(page_status == 200, f"有效分享页面返回 HTTP {page_status}")
    check(page_headers.get_content_type() == "text/html", "有效分享页面不是 HTML")
    check('id="share-title"' in page and 'src="/share.js"' in page, "分享页面缺少真实产品页面组件")

    details = json_response(f"{base_url}/api/public-share/{share_id}")
    check(details.get("expired") is False, "新建分享并未处于有效状态")
    files = details.get("files")
    check(isinstance(files, list) and len(files) == 1, "有效分享未返回一个文件")
    check(files[0].get("name") == FILE_NAME, "有效分享文件名与源文件不符")
    check(files[0].get("size") == len(FILE_CONTENT), "有效分享文件大小与源文件不符")

    download_status, _, downloaded = http_request(
        f"{base_url}/api/public-share/{share_id}/download/0"
    )
    check(download_status == 200, f"有效分享下载返回 HTTP {download_status}")
    check(downloaded == FILE_CONTENT, "有效分享下载内容与源文件不符")


def verify_denied_share(
    base_url: str, share_id: str, *, revoked: bool = False
) -> None:
    details = json_response(f"{base_url}/api/public-share/{share_id}")
    check(details.get("expired") is True, "失效分享详情未标记为已失效")
    check(
        (details.get("closed") is True) is revoked,
        "分享的到期状态与创建者撤销状态不符",
    )
    expiration_value = details.get("expiresAt")
    check(isinstance(expiration_value, str), "失效分享详情缺少到期时间")
    try:
        expiration = datetime.fromisoformat(expiration_value.replace("Z", "+00:00"))
    except ValueError as error:
        raise SmokeCheckError("失效分享详情中的到期时间无效") from error
    expiration_is_future = expiration > datetime.now(timezone.utc)
    check(
        expiration_is_future is revoked,
        "到期分享与仍未到期但已撤销的分享未能区分",
    )
    check(details.get("name") == "", "失效分享详情仍暴露文件名")
    check(details.get("itemCount") == 0, "失效分享详情仍暴露文件数量")
    check(details.get("files") == [], "失效分享详情仍暴露下载文件")
    check(FILE_NAME not in json.dumps(details, ensure_ascii=False), "失效分享详情泄露源文件名")

    status, headers, body = http_request(
        f"{base_url}/api/public-share/{share_id}/download/0"
    )
    denial = body.decode("utf-8", errors="replace")
    check(status == 410, f"失效分享下载应返回 HTTP 410，实际为 HTTP {status}")
    check(headers.get_content_type() == "text/html", "失效分享拒绝响应不是 HTML")
    check("文件已到期" in denial, "失效分享拒绝响应缺少中文标题")
    check("此分享链接已失效，无法下载文件。" in denial, "失效分享拒绝响应缺少中文说明")
    check(FILE_CONTENT not in body, "失效分享下载响应仍包含源文件内容")


def force_expiry(manifest_path: Path, share_id: str) -> None:
    try:
        manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as error:
        raise SmokeCheckError(f"无法读取分享持久化清单：{error}") from error
    check(isinstance(manifest, dict), "分享持久化清单格式不是对象")
    entry = manifest.get(share_id)
    check(isinstance(entry, dict), "短期分享未写入持久化清单")
    expiration = entry.get("expiresAt")
    check(isinstance(expiration, str), "短期分享持久化清单缺少到期时间")
    try:
        expires_at = datetime.fromisoformat(expiration.replace("Z", "+00:00"))
    except ValueError as error:
        raise SmokeCheckError("短期分享持久化清单中的到期时间无效") from error
    remaining = expires_at - datetime.now(timezone.utc)
    check(
        timedelta(minutes=9) < remaining < timedelta(minutes=11),
        "分享 API 未创建真实的 10 分钟短期链接",
    )

    entry["expiresAt"] = (datetime.now(timezone.utc) - timedelta(minutes=1)).isoformat().replace(
        "+00:00", "Z"
    )
    try:
        manifest_path.write_text(
            json.dumps(manifest, ensure_ascii=False, indent=2) + "\n", encoding="utf-8"
        )
    except OSError as error:
        raise SmokeCheckError(f"无法将短期分享标记为已到期：{error}") from error


def revoke_share(
    base_url: str, access_token: str, share: dict[str, object]
) -> None:
    share_id = str(share["shareId"])
    status, _, body = http_request(
        f"{base_url}/api/share-links/{share_id}",
        method="DELETE",
        headers={
            "Authorization": f"Bearer {share['ownerToken']}",
            "X-Lanparcel-Token": access_token,
        },
    )
    check(
        status == 200,
        f"创建者撤销接口返回 HTTP {status}：{body.decode('utf-8', errors='replace').strip()}",
    )
    try:
        response = json.loads(body)
    except json.JSONDecodeError as error:
        raise SmokeCheckError(f"创建者撤销接口未返回有效 JSON：{error}") from error
    check(isinstance(response, dict) and response.get("closed") is True, "创建者撤销接口未确认分享已结束")
    verify_denied_share(base_url, share_id, revoked=True)


def run_smoke_check(temp_directory: Path) -> None:
    share_directory = temp_directory / "share"
    share_directory.mkdir()
    source_path = share_directory / FILE_NAME
    source_path.write_bytes(FILE_CONTENT)
    original_content = source_path.read_bytes()
    binary_path = temp_directory / "lanparcel"
    build_server(binary_path)

    process: subprocess.Popen[str] | None = None
    try:
        process, access_url = start_server(binary_path, share_directory)
        access = urlsplit(access_url)
        base_url = f"{access.scheme}://{access.netloc}"
        tokens = parse_qs(access.query).get("token", [])
        check(bool(tokens), "LanParcel 启动地址未提供访问凭据")

        expiring_share = create_share(base_url, tokens[0], expiry="10m")
        revoked_share = create_share(base_url, tokens[0], expiry="24h")
        expiration = datetime.fromisoformat(
            str(expiring_share["expiresAt"]).replace("Z", "+00:00")
        )
        remaining = expiration - datetime.now(timezone.utc)
        check(
            timedelta(minutes=9) < remaining < timedelta(minutes=11),
            "创建分享接口没有返回约 10 分钟后的到期时间",
        )
        print("创建：真实 API 创建 10 分钟短期分享和 24 小时撤销测试分享。")

        verify_active_share(base_url, expiring_share)
        verify_active_share(base_url, revoked_share)
        print("访问：两个分享页面均可打开，下载内容与临时源文件一致。")

        stop_server(process)
        process = None
        force_expiry(share_directory / ".lanparcel" / "qr-shares.json", str(expiring_share["shareId"]))
        process, access_url = start_server(binary_path, share_directory)
        access = urlsplit(access_url)
        base_url = f"{access.scheme}://{access.netloc}"
        tokens = parse_qs(access.query).get("token", [])
        check(bool(tokens), "重启后的 LanParcel 地址未提供访问凭据")
        verify_denied_share(base_url, str(expiring_share["shareId"]))
        print("到期：持久化到期时间已置为过去并重启服务；HTTP 410 中文拒绝且无文件内容。")

        revoke_share(base_url, tokens[0], revoked_share)
        print("撤销：创建者管理接口成功撤销另一分享；HTTP 410 中文拒绝且无文件内容。")

        check(source_path.read_bytes() == original_content, "烟测期间临时源文件内容发生变化")
        print("源文件：烟测前后内容一致。")
    finally:
        if process is not None:
            stop_server(process)


def main() -> int:
    try:
        with tempfile.TemporaryDirectory(
            prefix="lanparcel-smoke-expiring-share-", dir=tempfile.gettempdir()
        ) as directory:
            run_smoke_check(Path(directory))
        return 0
    except SmokeCheckError as error:
        print(f"烟测失败：{error}", file=__import__("sys").stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
