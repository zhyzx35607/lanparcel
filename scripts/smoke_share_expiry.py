#!/usr/bin/env python3
"""Verify expiring and long-lived file shares over the real HTTP API."""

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
        raise SmokeCheckError(f"could not run Go build: {error}") from error
    if result.returncode != 0:
        details = (result.stdout or "") + (result.stderr or "")
        details = details.strip()
        suffix = f":\n{details}" if details else ""
        raise SmokeCheckError(f"Go build failed{suffix}")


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
        raise SmokeCheckError(f"could not start server: {error}") from error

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
        suffix = f":\n{details}" if details else ""
        raise SmokeCheckError(f"server failed to start{suffix}")
    except BaseException:
        stop_server(process)
        raise


def stop_server(process: subprocess.Popen[str]) -> None:
    if process.poll() is not None:
        return
    process.terminate()
    try:
        process.wait(timeout=5)
    except subprocess.TimeoutExpired:
        process.kill()
        process.wait(timeout=5)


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
        raise SmokeCheckError(f"request failed for {method} {url}: {error}") from error


def multipart_file_body(
    fields: list[tuple[str, str]], file_name: str, content: bytes
) -> tuple[str, bytes]:
    boundary = "----lanparcel-smoke-share-expiry"
    chunks: list[bytes] = []
    for field_name, value in fields:
        chunks.append(
            (
                f"--{boundary}\r\n"
                f'Content-Disposition: form-data; name="{field_name}"\r\n'
                "\r\n"
                f"{value}\r\n"
            ).encode("ascii")
        )
    chunks.extend(
        (
            (
                f"--{boundary}\r\n"
                'Content-Disposition: form-data; name="files"; '
                f'filename="{file_name}"\r\n'
                "Content-Type: application/octet-stream\r\n"
                "\r\n"
            ).encode("ascii"),
            content,
            f"\r\n--{boundary}--\r\n".encode("ascii"),
        )
    )
    return f"multipart/form-data; boundary={boundary}", b"".join(chunks)


def upload_share(
    base_url: str,
    token: str,
    file_name: str,
    content: bytes,
    fields: list[tuple[str, str]],
) -> dict[str, object]:
    content_type, body = multipart_file_body(fields, file_name, content)
    status, _, response_body = http_request(
        f"{base_url}/api/upload",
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
        f"multipart upload returned HTTP {status}: "
        f"{response_body.decode('utf-8', errors='replace').strip()}",
    )
    try:
        response = json.loads(response_body)
    except json.JSONDecodeError as error:
        raise SmokeCheckError(f"upload response was not valid JSON: {error}") from error
    share_id = response.get("shareId")
    short_url = response.get("shortURL")
    files = response.get("files")
    check(isinstance(share_id, str) and bool(share_id), "upload response omitted shareId")
    check(isinstance(short_url, str) and bool(short_url), "upload response omitted shortURL")
    check(isinstance(files, list) and len(files) == 1, "upload response did not include one file")
    check(
        files[0].get("name") == file_name and files[0].get("size") == len(content),
        "upload response file metadata does not match the source",
    )
    check(
        urlsplit(short_url).path == f"/s/{share_id}",
        "uploaded shortURL does not point to the public share page",
    )
    response["shareId"] = share_id
    response["shortURL"] = short_url
    return response


def json_response(url: str, expected_status: int = 200) -> dict[str, object]:
    status, headers, body = http_request(url)
    check(status == expected_status, f"request for {url} returned HTTP {status}")
    check(headers.get_content_type() == "application/json", f"{url} did not return JSON")
    try:
        response = json.loads(body)
    except json.JSONDecodeError as error:
        raise SmokeCheckError(f"response from {url} was not valid JSON: {error}") from error
    check(isinstance(response, dict), f"response from {url} was not a JSON object")
    return response


def verify_active_share(
    base_url: str, share: dict[str, object], expected_name: str, expected_content: bytes
) -> None:
    share_id = str(share["shareId"])
    page_status, page_headers, page_body = http_request(f"{base_url}/s/{share_id}")
    page = page_body.decode("utf-8", errors="replace")
    check(page_status == 200, f"active share page returned HTTP {page_status}")
    check(page_headers.get_content_type() == "text/html", "active share page was not HTML")
    check('id="share-title"' in page and 'src="/share.js"' in page, "active share page HTML shell is incomplete")

    details = json_response(f"{base_url}/api/public-share/{share_id}")
    check(details.get("expired") is not True, "share expired before its deadline")
    files = details.get("files")
    check(isinstance(files, list) and len(files) == 1, "active share omitted its file")
    check(files[0].get("name") == expected_name, "active share returned the wrong file name")
    status, _, downloaded = http_request(
        f"{base_url}/api/public-share/{share_id}/download/0"
    )
    check(status == 200, f"active share download returned HTTP {status}")
    check(downloaded == expected_content, "active share download content differs from upload")


def verify_expired_share(
    base_url: str, share_id: str, expected_name: str
) -> None:
    details = json_response(f"{base_url}/api/public-share/{share_id}")
    check(details.get("expired") is True, "expired share details were not marked expired")
    check(details.get("name") == "", "expired share details still expose the file name")
    check(details.get("itemCount") == 0, "expired share details still expose an item count")
    check(details.get("files") == [], "expired share details still expose downloadable files")
    check(expected_name not in json.dumps(details, ensure_ascii=False), "expired details expose file name")

    status, headers, body = http_request(
        f"{base_url}/api/public-share/{share_id}/download/0"
    )
    expired_page = body.decode("utf-8", errors="replace")
    check(status == 410, f"expired share download returned HTTP {status}, expected 410")
    check(headers.get_content_type() == "text/html", "expired download response was not HTML")
    check("文件已到期" in expired_page, "expired download page omitted its title")
    check(
        "此分享链接已失效，无法下载文件。" in expired_page,
        "expired download page omitted its unavailable-link message",
    )

    page_status, page_headers, page_body = http_request(f"{base_url}/s/{share_id}")
    page = page_body.decode("utf-8", errors="replace")
    check(page_status == 200, f"expired public page returned HTTP {page_status}")
    check(page_headers.get_content_type() == "text/html", "expired public page was not HTML")
    check('id="share-title"' in page and 'src="/share.js"' in page, "share page HTML shell is incomplete")

    script_status, _, script_body = http_request(f"{base_url}/share.js")
    script = script_body.decode("utf-8", errors="replace")
    check(script_status == 200, f"share.js returned HTTP {script_status}")
    for marker in (
        "分享已到期",
        "此分享已到期，当前无法获取内容。",
        "剩余有效时间：已到期",
        "分享已到期，下载入口已关闭。",
    ):
        check(marker in script, f"share.js omitted expired-state text: {marker}")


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
        check(token != "", "server startup did not provide an access token")

        health_status, _, _ = http_request(
            f"{base_url}/", headers={"X-Lanparcel-Token": token}
        )
        check(health_status == 200, f"authenticated server check returned HTTP {health_status}")

        expiry = datetime.now(timezone.utc).replace(microsecond=0) + timedelta(seconds=10)
        short_content = b"Short-lived smoke-test payload.\n"
        short_share = upload_share(
            base_url,
            token,
            "short-lived-smoke.txt",
            short_content,
            [
                ("shareExpiresIn", "custom"),
                ("shareExpiresAt", expiry.isoformat().replace("+00:00", "Z")),
            ],
        )
        long_content = b"Long-lived smoke-test payload.\n"
        long_share = upload_share(
            base_url,
            token,
            "long-lived-smoke.txt",
            long_content,
            [("shareExpiresIn", "24h")],
        )

        verify_active_share(base_url, short_share, "short-lived-smoke.txt", short_content)
        verify_active_share(base_url, long_share, "long-lived-smoke.txt", long_content)

        share_expiry = datetime.fromisoformat(str(short_share["shareExpiresAt"]).replace("Z", "+00:00"))
        wait_seconds = share_expiry.timestamp() - time.time() + 0.15
        if wait_seconds > 0:
            time.sleep(wait_seconds)
        verify_expired_share(base_url, str(short_share["shareId"]), "short-lived-smoke.txt")
        verify_active_share(base_url, long_share, "long-lived-smoke.txt", long_content)
        return {
            "shortExpiry": "naturally expired; metadata redacted; download returned HTTP 410",
            "expiredPage": "HTTP page shell and Chinese expired-state copy verified",
            "longExpiry": "24h share remained accessible and downloadable",
        }
    finally:
        if process is not None:
            stop_server(process)


def main() -> int:
    try:
        with tempfile.TemporaryDirectory(
            prefix="lanparcel-smoke-share-expiry-", dir=tempfile.gettempdir()
        ) as directory:
            report = run_smoke_check(Path(directory))
        print(json.dumps(report, ensure_ascii=False, indent=2))
        return 0
    except SmokeCheckError as error:
        print(f"smoke check failed: {error}", file=__import__("sys").stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
