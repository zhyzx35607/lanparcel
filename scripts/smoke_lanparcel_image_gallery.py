#!/usr/bin/env python3
"""使用真实 LanParcel 服务和 Chromium 冒烟验证图片分享图库。"""

from __future__ import annotations

import argparse
import base64
import hashlib
import json
import os
import queue
import re
import subprocess
import tempfile
import threading
import time
from pathlib import Path
from typing import Any, Callable
from urllib.error import HTTPError, URLError
from urllib.parse import parse_qs, urljoin, urlsplit, urlunsplit
from urllib.request import Request, urlopen

from playwright.sync_api import TimeoutError as PlaywrightTimeoutError
from playwright.sync_api import sync_playwright


REPOSITORY_ROOT = Path(__file__).resolve().parent.parent
STARTUP_TIMEOUT_SECONDS = 15
REQUEST_TIMEOUT_SECONDS = 15
MOBILE_VIEWPORT = {"width": 390, "height": 844}
ACCESS_URL_PATTERN = re.compile(
    r"访问地址：(http://127\.0\.0\.1:\d+/?\?token=[^\s]+)"
)
TOKEN_PATTERN = re.compile(r"([?&](?:token|ownerToken)=)[^\s&#]+", re.IGNORECASE)
SHARE_URL_PATTERN = re.compile(r"https?://[^\s\"'<>]+")
PUBLIC_SHARE_PATH_PATTERN = re.compile(
    r"^/api/public-share/[^/]+/(preview|download)/(\d+)$"
)
SHARE_PAGE_PATTERN = re.compile(r"^/s/[^/]+(?:/.*)?$")

JPEG_NAME = "风景照片.jpeg"
PNG_NAME = "城市夜景.png"
WEBP_NAME = "山水画.webp"
IMAGE_NAMES = [JPEG_NAME, PNG_NAME, WEBP_NAME]

# This is a small lossless WebP made from the repository PNG fixture.  Keeping
# it embedded makes the smoke check independent of Pillow at run time.
WEBP_BYTES = base64.b64decode(
    "UklGRq4BAABXRUJQVlA4TKIBAAAvP8EsAB8gJCBOSJY755dYMPmCmb9fAoFEd5xVM5j/+AZCA6RIkhxJY3YAFtKi6Ho0hOJ1KlAMieFx8qdHdVtWnRYW0X8IbiQpkrxMdyE1zLzh+Y/35TAMYy7DfHlI9pjs4WQx5Hqd7OVx7SrRJ2tjqk+SfTBsPLxXjltX75XD1vjz6/3bJ9+/40y642q+436+85J8503pzuvynXfmOy/Od97+z+BlShdT7mepYkp5nMXGtJVFaEyHaRYb07YakNiYpvWAxMa0lUVoTIdpFhvTsB2Q2Jh9OwMSG9NWFqExHaZZbMye3QGJjdmxPyCxMW1lERrTYZrFxmy0BiQ2Zq05ILExbWURGtNhmsXGLDoGJDZm1jMg0hjFZa6TxXTrGRBdTK+eAZHGaC6P0pj8F0zn1EWoOiCCC2EaIEQVwXRwEaoOiOBCmAYIUUUwHVyEqgMiuBDWr3URoopgOrgIVQdEcCFMA4SoIpgOLkLVARFcCGvpvwhRRTAdXISqAyK4EKYBQlQRTAcXoeqACC6EaYAQVQTTwUWoa5kung7kg736F+IC"
)


class SmokeCheckError(RuntimeError):
    """Raised when an expected image-gallery condition is not met."""


def check(condition: bool, message: str) -> None:
    if not condition:
        raise SmokeCheckError(message)


def redact_message(message: str) -> str:
    """Remove credentials and URL values before an evidence file is written."""

    message = TOKEN_PATTERN.sub(r"\1[redacted]", message)
    message = SHARE_URL_PATTERN.sub("[URL]", message)
    return message


def safe_route(value: str) -> str:
    """Return a route suitable for evidence without a share identifier."""

    try:
        parsed = urlsplit(value)
    except ValueError:
        return "[redacted route]"
    path = parsed.path or value
    endpoint = PUBLIC_SHARE_PATH_PATTERN.fullmatch(path)
    if endpoint:
        return f"/api/public-share/[redacted]/{endpoint.group(1)}/{endpoint.group(2)}"
    if SHARE_PAGE_PATTERN.fullmatch(path):
        return "/s/[redacted]"
    return path


def write_text(path: Path, content: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content, encoding="utf-8")


def write_json(path: Path, value: object) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(
        json.dumps(value, ensure_ascii=False, indent=2, sort_keys=True) + "\n",
        encoding="utf-8",
    )


def fixture_bytes() -> dict[str, bytes]:
    media_directory = REPOSITORY_ROOT / "docs/verification/media-preview"
    jpeg = media_directory / "landscape.jpg"
    png = media_directory / "landscape.png"
    check(jpeg.is_file() and png.is_file(), "媒体验证夹具不存在")
    return {
        JPEG_NAME: jpeg.read_bytes(),
        PNG_NAME: png.read_bytes(),
        WEBP_NAME: WEBP_BYTES,
    }


def write_fixtures(share_directory: Path) -> dict[str, bytes]:
    fixtures = fixture_bytes()
    for name, content in fixtures.items():
        (share_directory / name).write_bytes(content)
    return fixtures


def build_server(binary_path: Path, build_log: Path) -> None:
    try:
        result = subprocess.run(
            ["go", "build", "-o", str(binary_path), "."],
            cwd=REPOSITORY_ROOT,
            capture_output=True,
            text=True,
            check=False,
        )
    except OSError as error:
        write_text(build_log, redact_message(f"go build 启动失败：{error}\n"))
        raise SmokeCheckError(f"无法运行 Go 构建：{error}") from error

    details = (result.stdout or "") + (result.stderr or "")
    write_text(
        build_log,
        redact_message(
            f"go build exit={result.returncode}\n{details}"
            if details
            else f"go build exit={result.returncode}\n"
        ),
    )
    if result.returncode:
        raise SmokeCheckError("LanParcel 构建失败")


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
    binary_path: Path, share_directory: Path, server_log: Path
) -> tuple[subprocess.Popen[str], str, list[str]]:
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
        write_text(server_log, redact_message(f"服务启动失败：{error}\n"))
        raise SmokeCheckError(f"无法启动 LanParcel 服务：{error}") from error

    lines: queue.Queue[str | None] = queue.Queue()
    captured: list[str] = []

    def read_output() -> None:
        stream = process.stdout
        if stream is None:
            lines.put(None)
            return
        try:
            for line in stream:
                captured.append(line)
                lines.put(line)
        finally:
            lines.put(None)

    threading.Thread(target=read_output, daemon=True).start()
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
            match = ACCESS_URL_PATTERN.search(line)
            if match:
                write_text(server_log, redact_message("".join(captured)))
                return process, match.group(1), captured
        write_text(server_log, redact_message("".join(captured)))
        raise SmokeCheckError("LanParcel 服务未报告可访问地址")
    except BaseException:
        stop_server(process)
        raise


def http_request(
    url: str,
    *,
    method: str = "GET",
    headers: dict[str, str] | None = None,
    body: bytes | None = None,
) -> tuple[int, Any, bytes]:
    request = Request(url, data=body, headers=headers or {}, method=method)
    try:
        with urlopen(request, timeout=REQUEST_TIMEOUT_SECONDS) as response:
            return response.status, response.headers, response.read()
    except HTTPError as error:
        return error.code, error.headers, error.read()
    except (OSError, URLError) as error:
        raise SmokeCheckError(f"HTTP 请求失败（{method} {safe_route(url)}）：{error}") from error


def json_body(body: bytes, message: str) -> dict[str, Any]:
    try:
        value = json.loads(body)
    except json.JSONDecodeError as error:
        raise SmokeCheckError(f"{message}未返回有效 JSON") from error
    check(isinstance(value, dict), f"{message}未返回 JSON 对象")
    return value


def create_share(base_url: str, access_token: str) -> dict[str, Any]:
    payload = json.dumps(
        {"paths": IMAGE_NAMES, "shareExpiresIn": "10m"}, ensure_ascii=False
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
    check(status == 201, f"创建图片分享接口返回 HTTP {status}")
    response = json_body(body, "创建图片分享接口")
    share_id = response.get("shareId") or response.get("id")
    owner_token = response.get("ownerToken")
    share_url = response.get("shortURL") or response.get("shareURL")
    check(isinstance(share_id, str) and share_id, "创建分享响应缺少分享编号")
    check(isinstance(owner_token, str) and owner_token, "创建分享响应缺少创建者凭据")
    check(isinstance(share_url, str) and share_url, "创建分享响应缺少公开链接")
    check(urlsplit(share_url).path == f"/s/{share_id}", "公开链接路径不正确")
    return {
        "id": share_id,
        "owner_token": owner_token,
        "url": share_url,
        "status": status,
    }


def fetch_metadata(base_url: str, share_id: str) -> dict[str, Any]:
    status, headers, body = http_request(f"{base_url}/api/public-share/{share_id}")
    check(status == 200, f"图片分享详情接口返回 HTTP {status}")
    check(
        str(headers.get_content_type()) == "application/json",
        "图片分享详情接口未返回 JSON",
    )
    return json_body(body, "图片分享详情接口")


def validate_metadata(
    metadata: dict[str, Any], base_url: str
) -> tuple[list[dict[str, str]], dict[str, Any]]:
    check(metadata.get("expired") is False, "新建图片分享已处于失效状态")
    files = metadata.get("files")
    check(isinstance(files, list) and len(files) == len(IMAGE_NAMES), "图片分享文件数量不正确")
    normalized: list[dict[str, str]] = []
    by_name: dict[str, Any] = {}
    for expected_name, file in zip(IMAGE_NAMES, files, strict=True):
        check(isinstance(file, dict), "图片分享详情中的文件项无效")
        check(file.get("name") == expected_name, "图片分享详情中的文件名顺序不正确")
        preview = file.get("previewURL")
        download = file.get("downloadURL")
        check(isinstance(preview, str) and preview, f"{expected_name} 缺少预览地址")
        check(isinstance(download, str) and download, f"{expected_name} 缺少下载地址")
        preview_absolute = urljoin(base_url + "/", preview)
        download_absolute = urljoin(base_url + "/", download)
        check(urlsplit(preview_absolute).path.startswith("/api/public-share/"), "预览地址路径不正确")
        check(urlsplit(download_absolute).path.startswith("/api/public-share/"), "下载地址路径不正确")
        normalized.append(
            {
                "name": expected_name,
                "preview": preview_absolute,
                "download": download_absolute,
            }
        )
        by_name[expected_name] = file
    return normalized, by_name


def gallery_selector(page: Any, selectors: list[str]) -> Any:
    for selector in selectors:
        locator = page.locator(selector)
        if locator.count() > 0:
            return locator
    raise SmokeCheckError(f"图库页面缺少控件：{' / '.join(selectors)}")


def screenshot_masks(page: Any) -> list[Any]:
    masks: list[Any] = []
    for selector in (
        "#public-share-url",
        ".public-share-qr-wrap",
        "#print-card-panel",
        "#print-card-qr",
        ".print-card-qr-box",
    ):
        locator = page.locator(selector)
        if locator.count() > 0:
            masks.append(locator)
    return masks


def wait_gallery_image(page: Any, expected_name: str) -> tuple[Any, Any, Any, Any, Any, Any, Any]:
    dialog = page.locator("#share-image-gallery")
    image = gallery_selector(page, ["#share-image-gallery-image", "#share-image-display"])
    name = gallery_selector(page, ["#share-image-gallery-name", "#share-image-title"])
    counter = gallery_selector(page, ["#share-image-gallery-counter", "#share-image-position"])
    previous = gallery_selector(page, ["#share-image-gallery-prev", "#share-image-previous"])
    next_button = gallery_selector(page, ["#share-image-gallery-next", "#share-image-next"])
    download = gallery_selector(page, ["#share-image-gallery-download", "#share-image-download"])
    dialog.wait_for(state="visible")
    page.wait_for_function(
        "([selector, expected]) => document.querySelector(selector)?.textContent?.trim() === expected",
        arg=[name.first.get_attribute("id") and "#" + name.first.get_attribute("id"), expected_name],
        timeout=10_000,
    )
    return dialog, image, name, counter, previous, next_button, download


def download_current(
    page: Any,
    download_link: Any,
    expected_name: str,
    expected_bytes: bytes,
    temporary_directory: Path,
    index: int,
) -> dict[str, Any]:
    try:
        with page.expect_download(timeout=10_000) as download_event:
            download_link.click()
        download = download_event.value
    except PlaywrightTimeoutError as error:
        raise SmokeCheckError(f"图库下载未开始：{expected_name}") from error
    destination = temporary_directory / f"gallery-download-{index}"
    download.save_as(destination)
    check(download.failure() is None, f"图库下载失败：{expected_name}")
    actual = destination.read_bytes()
    expected_hash = hashlib.sha256(expected_bytes).hexdigest()
    actual_hash = hashlib.sha256(actual).hexdigest()
    check(actual == expected_bytes, f"图库下载字节与源文件不一致：{expected_name}")
    check(download.suggested_filename == expected_name, f"图库下载文件名不一致：{expected_name}")
    return {
        "filename": expected_name,
        "suggested_filename": download.suggested_filename,
        "bytes": len(actual),
        "sha256": actual_hash,
        "expected_sha256": expected_hash,
        "matches": actual_hash == expected_hash,
    }


def revoke_share(base_url: str, share_id: str, access_token: str, owner_token: str) -> int:
    status, _, body = http_request(
        f"{base_url}/api/share-links/{share_id}",
        method="DELETE",
        headers={
            "Authorization": f"Bearer {owner_token}",
            "X-Lanparcel-Token": access_token,
        },
    )
    check(status == 200, f"撤销图片分享接口返回 HTTP {status}")
    response = json_body(body, "撤销图片分享接口")
    check(response.get("closed") is True, "撤销图片分享接口未确认 closed=true")
    return status


def verify_revoked_routes(routes: list[dict[str, str]]) -> dict[str, list[int]]:
    preview_statuses: list[int] = []
    download_statuses: list[int] = []
    for route in routes:
        preview_status, _, preview_body = http_request(route["preview"])
        download_status, _, download_body = http_request(route["download"])
        preview_statuses.append(preview_status)
        download_statuses.append(download_status)
        check(preview_status == 410, f"撤销后预览接口返回 HTTP {preview_status}")
        check(download_status == 410, f"撤销后下载接口返回 HTTP {download_status}")
        check("文件已到期" in preview_body.decode("utf-8", errors="replace"), "撤销后预览拒绝文案不正确")
        check(
            "此分享链接已失效，无法下载文件。" in download_body.decode("utf-8", errors="replace"),
            "撤销后下载拒绝文案不正确",
        )
    return {"preview": preview_statuses, "download": download_statuses}


def run_browser_checks(
    share_url: str,
    routes: list[dict[str, str]],
    fixtures: dict[str, bytes],
    temporary_directory: Path,
    evidence_directory: Path,
    revoke_callback: Callable[[], dict[str, Any]] | None = None,
) -> dict[str, Any]:
    page_errors: list[str] = []
    console_errors: list[str] = []
    http_5xx: list[dict[str, Any]] = []
    preview_requests: list[dict[str, Any]] = []
    browser_events: list[dict[str, Any]] = []
    downloads: list[dict[str, Any]] = []
    expected_preview_by_url = {route["preview"]: route for route in routes}
    preview_request_records: dict[str, list[dict[str, Any]]] = {}
    capture_preview_requests = True
    revocation_started = False

    with sync_playwright() as playwright:
        browser_options: dict[str, Any] = {"headless": True}
        executable_path = os.environ.get("PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH")
        if executable_path:
            browser_options["executable_path"] = executable_path
        browser = playwright.chromium.launch(**browser_options)
        context = browser.new_context(
            viewport=MOBILE_VIEWPORT,
            screen=MOBILE_VIEWPORT,
            device_scale_factor=1,
            accept_downloads=True,
            is_mobile=True,
            has_touch=True,
        )
        page = context.new_page()

        def on_page_error(error: Any) -> None:
            page_errors.append(redact_message(str(error)))

        def on_console(message: Any) -> None:
            if message.type == "error":
                # Chromium reports every intentionally rejected fetch as a
                # console error.  The browser-side revocation requests below
                # must return HTTP 410, so those six resource errors are
                # expected and are covered by the explicit status/body checks.
                normalized_message = message.text.lower()
                if (
                    revocation_started
                    and "failed to load resource" in normalized_message
                    and "410" in normalized_message
                ):
                    return
                console_errors.append(redact_message(message.text))

        def on_request(request: Any) -> None:
            if not capture_preview_requests or request.url not in expected_preview_by_url:
                return
            record = {
                "route": safe_route(request.url),
                "method": request.method,
                "name": expected_preview_by_url[request.url]["name"],
            }
            preview_requests.append(record)
            preview_request_records.setdefault(request.url, []).append(record)

        def on_response(response: Any) -> None:
            if response.status >= 500:
                http_5xx.append({"status": response.status, "route": safe_route(response.url)})
            if not capture_preview_requests or response.url not in expected_preview_by_url:
                return
            records = preview_request_records.get(response.url, [])
            record = next((item for item in records if "status" not in item), None)
            if record is None:
                # Keep diagnostics useful if a response races the request event.
                record = {
                    "route": safe_route(response.url),
                    "method": "GET",
                    "name": expected_preview_by_url[response.url]["name"],
                }
                preview_requests.append(record)
                records.append(record)
                preview_request_records[response.url] = records
            record["status"] = response.status
            record["content_type"] = response.headers.get("content-type", "")

        page.on("pageerror", on_page_error)
        page.on("console", on_console)
        page.on("request", on_request)
        page.on("response", on_response)

        try:
            page.goto(share_url, wait_until="networkidle", timeout=20_000)
            rows = page.locator("#public-share-files .public-share-file")
            rows.first.wait_for(state="visible", timeout=10_000)
            check(rows.count() == len(IMAGE_NAMES), "分享页面图片行数量不正确")
            displayed_names = rows.locator(".public-share-file-info strong").all_inner_texts()
            check(displayed_names == IMAGE_NAMES, "分享页面图片文件名顺序不正确")
            triggers = page.locator(".public-share-image-trigger")
            check(triggers.count() == len(IMAGE_NAMES), "分享页面缺少图片预览按钮")
            for index, name in enumerate(IMAGE_NAMES):
                label = triggers.nth(index).get_attribute("aria-label") or ""
                check(name in label and "预览" in label, f"图片预览按钮缺少文件名：{name}")
            check(not preview_requests, "打开图库前已经请求图片预览地址")
            page.screenshot(
                path=str(evidence_directory / "screenshots" / "01-share-page.png"),
                mask=screenshot_masks(page),
            )

            opened: list[dict[str, Any]] = []
            first_trigger = triggers.nth(0)
            with page.expect_response(
                lambda response: response.url == routes[0]["preview"] and response.status == 200,
                timeout=10_000,
            ) as response_event:
                first_trigger.click()
            first_response = response_event.value
            dialog, image, name, counter, previous, next_button, download = wait_gallery_image(
                page, IMAGE_NAMES[0]
            )
            check(counter.inner_text().strip() == "1 / 3", "图库首张位置文本不正确")
            check(previous.is_disabled(), "图库首张上一张按钮应禁用")
            check(not next_button.is_disabled(), "图库首张下一张按钮不应禁用")
            check(image.get_attribute("src") == routes[0]["preview"], "图库首张未使用返回的 previewURL")
            check(first_response.headers.get("content-type", "").split(";", 1)[0] == "image/jpeg", "JPEG 预览 MIME 不正确")
            opened.append(
                {
                    "filename": IMAGE_NAMES[0],
                    "position": counter.inner_text().strip(),
                    "route": safe_route(routes[0]["preview"]),
                    "content_type": first_response.headers.get("content-type", ""),
                }
            )
            page.screenshot(
                path=str(evidence_directory / "screenshots" / "02-gallery-jpeg.png"),
                mask=screenshot_masks(page),
            )
            downloads.append(
                download_current(
                    page, download, IMAGE_NAMES[0], fixtures[IMAGE_NAMES[0]], temporary_directory, 0
                )
            )

            with page.expect_response(
                lambda response: response.url == routes[1]["preview"] and response.status == 200,
                timeout=10_000,
            ) as response_event:
                next_button.click()
            second_response = response_event.value
            dialog, image, name, counter, previous, next_button, download = wait_gallery_image(
                page, IMAGE_NAMES[1]
            )
            check(counter.inner_text().strip() == "2 / 3", "图库第二张位置文本不正确")
            check(image.get_attribute("src") == routes[1]["preview"], "图库第二张未使用返回的 previewURL")
            check(second_response.headers.get("content-type", "").split(";", 1)[0] == "image/png", "PNG 预览 MIME 不正确")
            opened.append(
                {
                    "filename": IMAGE_NAMES[1],
                    "position": counter.inner_text().strip(),
                    "route": safe_route(routes[1]["preview"]),
                    "content_type": second_response.headers.get("content-type", ""),
                }
            )
            page.screenshot(
                path=str(evidence_directory / "screenshots" / "03-gallery-png.png"),
                mask=screenshot_masks(page),
            )
            downloads.append(
                download_current(
                    page, download, IMAGE_NAMES[1], fixtures[IMAGE_NAMES[1]], temporary_directory, 1
                )
            )

            with page.expect_response(
                lambda response: response.url == routes[2]["preview"] and response.status == 200,
                timeout=10_000,
            ) as response_event:
                next_button.click()
            third_response = response_event.value
            dialog, image, name, counter, previous, next_button, download = wait_gallery_image(
                page, IMAGE_NAMES[2]
            )
            check(counter.inner_text().strip() == "3 / 3", "图库第三张位置文本不正确")
            check(next_button.is_disabled(), "图库末张下一张按钮应禁用")
            check(image.get_attribute("src") == routes[2]["preview"], "图库第三张未使用返回的 previewURL")
            check(third_response.headers.get("content-type", "").split(";", 1)[0] == "image/webp", "WebP 预览 MIME 不正确")
            opened.append(
                {
                    "filename": IMAGE_NAMES[2],
                    "position": counter.inner_text().strip(),
                    "route": safe_route(routes[2]["preview"]),
                    "content_type": third_response.headers.get("content-type", ""),
                }
            )
            page.screenshot(
                path=str(evidence_directory / "screenshots" / "04-gallery-webp.png"),
                mask=screenshot_masks(page),
            )
            downloads.append(
                download_current(
                    page, download, IMAGE_NAMES[2], fixtures[IMAGE_NAMES[2]], temporary_directory, 2
                )
            )

            # The first three opens above verify lazy loading in display order.
            # Back/forward navigation may issue fresh image requests from the
            # browser cache policy, so exclude those navigation requests from
            # the lazy-load accounting.
            capture_preview_requests = False
            previous.click()
            wait_gallery_image(page, IMAGE_NAMES[1])
            check(page.locator("#share-image-gallery-counter, #share-image-position").first.inner_text().strip() == "2 / 3", "图库上一张导航失败")
            previous.click()
            wait_gallery_image(page, IMAGE_NAMES[0])
            check(page.locator("#share-image-gallery-prev, #share-image-previous").first.is_disabled(), "图库回到首张后上一张应禁用")
            page.keyboard.press("Escape")
            dialog.wait_for(state="hidden", timeout=10_000)
            browser_events.append({"action": "navigation", "result": "previous/next and Escape exercised"})

            metadata = fetch_metadata(urlsplit(share_url).scheme + "://" + urlsplit(share_url).netloc, urlsplit(share_url).path.split("/")[-1])
            check(metadata.get("expired") is False, "撤销前图片分享详情已失效")
            page.screenshot(
                path=str(evidence_directory / "screenshots" / "05-gallery-closed.png"),
                mask=screenshot_masks(page),
            )
            browser_revocation: dict[str, list[int]] | None = None
            revoke_result: dict[str, Any] | None = None
            if revoke_callback is not None:
                # The post-revocation fetches are intentionally excluded from
                # the lazy-load request accounting above.
                revocation_started = True
                revoke_result = revoke_callback()
                targets = [
                    {"kind": "preview", "url": route["preview"]}
                    for route in routes
                ] + [
                    {"kind": "download", "url": route["download"]}
                    for route in routes
                ]
                try:
                    browser_responses = page.evaluate(
                        """
                        async (targets) => Promise.all(targets.map(async (target) => {
                          const response = await fetch(target.url, { cache: 'no-store' });
                          return { kind: target.kind, status: response.status, body: await response.text() };
                        }))
                        """,
                        targets,
                    )
                finally:
                    revocation_started = False
                browser_revocation = {"preview": [], "download": []}
                for target, response in zip(targets, browser_responses, strict=True):
                    check(response["status"] == 410, f"浏览器撤销后 {target['kind']} 接口返回 HTTP {response['status']}")
                    expected_message = (
                        "文件已到期"
                        if target["kind"] == "preview"
                        else "此分享链接已失效，无法下载文件。"
                    )
                    check(expected_message in response["body"], f"浏览器撤销后 {target['kind']} 拒绝文案不正确")
                    browser_revocation[target["kind"]].append(response["status"])
                browser_events.append({"action": "revocation-fetch", "result": browser_revocation})
            return {
                "opened": opened,
                "downloads": downloads,
                "preview_requests": preview_requests,
                "browser_events": browser_events,
                "revocation": revoke_result,
                "browser_revocation": browser_revocation,
                "errors": {
                    "page": page_errors,
                    "console": console_errors,
                    "http_5xx": http_5xx,
                },
            }
        finally:
            try:
                context.close()
            finally:
                browser.close()


def parse_arguments() -> argparse.Namespace:
    parser = argparse.ArgumentParser(description="验证 LanParcel 图片分享图库")
    parser.add_argument(
        "--evidence-dir",
        "--output-dir",
        dest="evidence_directory",
        type=Path,
        help="证据输出目录，默认使用 TMPDIR 下的持久化临时目录",
    )
    return parser.parse_args()


def main() -> int:
    arguments = parse_arguments()
    evidence_directory = arguments.evidence_directory
    if evidence_directory is None:
        evidence_directory = Path(tempfile.mkdtemp(prefix="lanparcel-image-gallery-"))
    else:
        evidence_directory.mkdir(parents=True, exist_ok=True)
    (evidence_directory / "screenshots").mkdir(parents=True, exist_ok=True)

    summary: dict[str, Any] = {
        "status": "failed",
        "viewport": MOBILE_VIEWPORT,
        "fixtures": [],
        "downloads": [],
        "errors": {"page": [], "console": [], "http_5xx": []},
    }
    server_process: subprocess.Popen[str] | None = None
    server_output: list[str] = []
    temporary_path: Path | None = None
    failure: str | None = None

    try:
        with tempfile.TemporaryDirectory(prefix="lanparcel-image-gallery-work-") as directory:
            temporary_path = Path(directory)
            share_directory = temporary_path / "share"
            share_directory.mkdir()
            fixtures = write_fixtures(share_directory)
            summary["fixtures"] = [
                {
                    "filename": name,
                    "bytes": len(content),
                    "sha256": hashlib.sha256(content).hexdigest(),
                }
                for name, content in fixtures.items()
            ]
            binary_path = temporary_path / "lanparcel"
            build_server(binary_path, evidence_directory / "build.log")
            server_process, access_url, server_output = start_server(
                binary_path, share_directory, evidence_directory / "server.log"
            )
            access = urlsplit(access_url)
            base_url = urlunsplit((access.scheme, access.netloc, "", "", ""))
            tokens = parse_qs(access.query).get("token", [])
            check(tokens, "LanParcel 启动地址未提供访问凭据")
            access_token = tokens[0]
            share = create_share(base_url, access_token)
            share_id = str(share["id"])
            routes, _ = validate_metadata(fetch_metadata(base_url, share_id), base_url)
            summary["share"] = {
                "file_count": len(routes),
                "filenames": [route["name"] for route in routes],
                "preview_routes": [safe_route(route["preview"]) for route in routes],
                "download_routes": [safe_route(route["download"]) for route in routes],
            }

            def revoke_for_browser() -> dict[str, Any]:
                return {
                    "status": revoke_share(
                        base_url, share_id, access_token, str(share["owner_token"])
                    )
                }

            browser_result = run_browser_checks(
                str(share["url"]),
                routes,
                fixtures,
                temporary_path,
                evidence_directory,
                revoke_callback=revoke_for_browser,
            )
            summary["gallery"] = {
                "opened": browser_result["opened"],
                "preview_requests": browser_result["preview_requests"],
                "browser_events": browser_result["browser_events"],
            }
            summary["downloads"] = browser_result["downloads"]
            summary["errors"] = browser_result["errors"]
            check(not any(summary["errors"].values()), "浏览器捕获到 JavaScript、控制台或 HTTP 5xx 错误")
            check(
                [item["name"] for item in browser_result["preview_requests"]]
                == IMAGE_NAMES,
                "图库预览请求顺序或数量不正确",
            )
            check(
                len(browser_result["preview_requests"]) == len(IMAGE_NAMES),
                "图库未按需请求每张图片",
            )

            revoke_result = browser_result.get("revocation")
            check(isinstance(revoke_result, dict), "浏览器页面内未执行撤销分享操作")
            revoked_status = revoke_result.get("status")
            check(revoked_status == 200, f"浏览器页面内撤销图片分享接口返回 HTTP {revoked_status}")
            browser_revocation = browser_result.get("browser_revocation")
            check(
                isinstance(browser_revocation, dict)
                and browser_revocation.get("preview") == [410] * len(routes)
                and browser_revocation.get("download") == [410] * len(routes),
                "浏览器页面内撤销后预览或下载接口未全部返回 HTTP 410",
            )
            revoked_routes = verify_revoked_routes(routes)
            revoked_metadata = fetch_metadata(base_url, share_id)
            check(revoked_metadata.get("expired") is True, "撤销后详情未标记 expired=true")
            check(revoked_metadata.get("closed") is True, "撤销后详情未标记 closed=true")
            check(revoked_metadata.get("files") == [], "撤销后详情仍暴露图片文件")
            summary["revocation"] = {
                "api_status": revoked_status,
                "preview_statuses": revoked_routes["preview"],
                "download_statuses": revoked_routes["download"],
                "browser_preview_statuses": browser_revocation["preview"],
                "browser_download_statuses": browser_revocation["download"],
                "metadata_cleared": True,
            }
            summary["status"] = "passed"
            write_json(evidence_directory / "downloads.json", summary["downloads"])
            write_json(evidence_directory / "summary.json", summary)
            write_text(
                evidence_directory / "end.log",
                "创建：真实 API 创建了包含中文 JPEG、PNG 和 WebP 的分享。\n"
                "打开：移动端图库按需加载图片，并完成上一张、下一张和文件名校验。\n"
                "下载：图库界面下载的三种图片均与源文件逐字节一致。\n"
                "撤销：真实 API 撤销分享后，原预览和下载地址均返回 HTTP 410。\n"
                "完成：LanParcel 图片图库冒烟检查成功。\n",
            )
            return 0
    except (SmokeCheckError, PlaywrightTimeoutError, OSError, ValueError) as error:
        failure = redact_message(str(error))
        summary["failure"] = failure
        write_json(evidence_directory / "downloads.json", summary.get("downloads", []))
        write_json(evidence_directory / "summary.json", summary)
        write_text(
            evidence_directory / "end.log",
            f"烟测失败：{failure}\n"
            "完成：LanParcel 图片图库冒烟检查未通过。\n",
        )
        return 1
    finally:
        if server_process is not None:
            stop_server(server_process)
        if server_output:
            write_text(evidence_directory / "server.log", redact_message("".join(server_output)))
        if not (evidence_directory / "build.log").exists():
            write_text(evidence_directory / "build.log", "尚未完成构建。\n")
        if not (evidence_directory / "server.log").exists():
            write_text(evidence_directory / "server.log", "尚未启动服务。\n")
        if not (evidence_directory / "browser.log").exists():
            write_json(
                evidence_directory / "browser.log",
                {
                    "errors": summary.get("errors", {}),
                    "gallery": summary.get("gallery", {}),
                    "failure": failure,
                },
            )


if __name__ == "__main__":
    raise SystemExit(main())
