#!/usr/bin/env python3
"""Exercise selected public-share ZIP downloads through the real application.

The check intentionally starts the Go server built from this checkout and drives
the public share page with Chromium.  It leaves its screenshots, log, and JSON
evidence in a temporary directory so a failed run can be inspected afterwards.
"""

from __future__ import annotations

import hashlib
import json
import os
import queue
import re
import subprocess
import sys
import tempfile
import threading
import time
import zipfile
from datetime import datetime, timedelta, timezone
from email.message import Message
from pathlib import Path
from urllib.error import HTTPError, URLError
from urllib.parse import parse_qs, urlencode, urlsplit
from urllib.request import Request, urlopen


REPOSITORY_ROOT = Path(__file__).resolve().parent.parent
BROWSER_CACHE = Path("/root/.cache/ms-playwright")
STARTUP_TIMEOUT_SECONDS = 20
REQUEST_TIMEOUT_SECONDS = 20
MOBILE_VIEWPORT = {"width": 390, "height": 844}
ACCESS_URL_PATTERN = re.compile(
    r"访问地址：(http://127\.0\.0\.1:\d+/\?token=[^\s]+)"
)
TOKEN_PATTERN = re.compile(r"([?&]token=)[^\s&#]+", re.IGNORECASE)
ACCESS_CODE_PATTERN = re.compile(r"(访问口令：)[^\s]+")
SHARE_PATH_PATTERN = re.compile(r"(/(?:s|api/public-share)/)[^/?#\s]+")

# Two files deliberately have the same basename.  Their parent directories are
# part of the share metadata and of the ZIP entries, which catches flattening.
FIXTURES = {
    "项目甲/资料/说明.txt": "项目甲选中的中文说明文件。\n".encode("utf-8"),
    "项目乙/资料/说明.txt": b"project B selected binary\x00\xff\x10\n",
    "空白目录/空文件.txt": b"",
    "项目甲/资料/不应下载.bin": b"unselected sibling bytes\x00\xff",
    "未选中目录/机密.txt": "此未选中文件不应进入队列压缩包。\n".encode("utf-8"),
}
SELECTED_PATHS = (
    "项目甲/资料/说明.txt",
    "项目乙/资料/说明.txt",
    "空白目录/空文件.txt",
)


class SmokeCheckError(RuntimeError):
    """Raised when an end-to-end smoke assertion fails."""


class RunLog:
    """Append redacted progress and server output to the run artifact."""

    def __init__(self, path: Path) -> None:
        self.path = path
        self._lock = threading.Lock()
        self.path.write_text("", encoding="utf-8")

    def write(self, message: str) -> None:
        line = redact(message).rstrip("\n")
        with self._lock:
            with self.path.open("a", encoding="utf-8") as stream:
                stream.write(line + "\n")


def redact(value: str) -> str:
    """Remove access tokens and share IDs from diagnostics."""

    value = TOKEN_PATTERN.sub(r"\1[redacted]", str(value))
    value = ACCESS_CODE_PATTERN.sub(r"\1[redacted]", value)
    return SHARE_PATH_PATTERN.sub(r"\1[redacted]", value)


def check(condition: bool, message: str) -> None:
    if not condition:
        raise SmokeCheckError(message)


def write_fixtures(share_directory: Path) -> None:
    for relative_path, content in FIXTURES.items():
        path = share_directory / relative_path
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(content)


def snapshot_sources(share_directory: Path) -> dict[str, str]:
    return {
        relative_path: hashlib.sha256(
            (share_directory / relative_path).read_bytes()
        ).hexdigest()
        for relative_path in FIXTURES
    }


def build_server(binary_path: Path, log: RunLog) -> None:
    log.write("building the Go server")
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
    details = redact((result.stdout or "") + (result.stderr or "")).strip()
    if details:
        log.write(f"go build output:\n{details}")
    if result.returncode:
        raise SmokeCheckError(f"Go build failed:\n{details}")
    log.write("Go build completed")


def stop_server(process: subprocess.Popen[str], log: RunLog) -> None:
    if process.poll() is not None:
        return
    log.write("stopping LanParcel server")
    process.terminate()
    try:
        process.wait(timeout=5)
    except subprocess.TimeoutExpired:
        log.write("server did not stop gracefully, terminating it")
        process.kill()
        process.wait(timeout=5)


def start_server(
    binary_path: Path, share_directory: Path, log: RunLog
) -> tuple[subprocess.Popen[str], str]:
    log.write("starting LanParcel server")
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
        raise SmokeCheckError(f"could not start LanParcel server: {error}") from error

    lines: queue.Queue[str | None] = queue.Queue()
    output: list[str] = []

    def read_output() -> None:
        stream = process.stdout
        if stream is None:
            lines.put(None)
            return
        try:
            for line in stream:
                output.append(line)
                log.write(f"server: {line.rstrip()}")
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
                log.write("server reported its access URL")
                return process, match.group(1)
        details = redact("".join(output)).strip()
        raise SmokeCheckError(f"server failed to start:\n{details}")
    except BaseException:
        stop_server(process, log)
        raise


def access_details(access_url: str) -> tuple[str, str]:
    parsed = urlsplit(access_url)
    token_values = parse_qs(parsed.query).get("token", [])
    check(bool(token_values), "LanParcel startup URL did not include an access token")
    return f"{parsed.scheme}://{parsed.netloc}", token_values[0]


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
        raise SmokeCheckError(
            f"HTTP request failed ({method} {redact(url)}): {error}"
        ) from error


def create_share(
    base_url: str,
    access_token: str,
    paths: tuple[str, ...],
    *,
    expires_in: str | None = None,
) -> dict[str, object]:
    payload: dict[str, object] = {"paths": list(paths)}
    if expires_in is not None:
        payload["shareExpiresIn"] = expires_in
    status, _, body = http_request(
        f"{base_url}/api/share-links",
        method="POST",
        headers={
            "Content-Type": "application/json",
            "X-Lanparcel-Token": access_token,
        },
        body=json.dumps(payload, ensure_ascii=False).encode("utf-8"),
    )
    check(
        status == 201,
        "share-link creation returned HTTP "
        f"{status}: {redact(body.decode('utf-8', errors='replace').strip())}",
    )
    try:
        result = json.loads(body)
    except json.JSONDecodeError as error:
        raise SmokeCheckError("share-link creation returned invalid JSON") from error
    check(isinstance(result, dict), "share-link creation returned a non-object JSON value")
    share_id = result.get("shareId") or result.get("id")
    owner_token = result.get("ownerToken")
    share_url = result.get("shortURL") or result.get("shareURL")
    check(isinstance(share_id, str) and bool(share_id), "share-link response omitted shareId")
    check(
        isinstance(owner_token, str) and bool(owner_token),
        "share-link response omitted ownerToken",
    )
    check(isinstance(share_url, str) and bool(share_url), "share-link response omitted shareURL")
    check(urlsplit(share_url).path == f"/s/{share_id}", "share URL did not point to its share page")
    result["shareId"] = share_id
    result["ownerToken"] = owner_token
    result["shareURL"] = share_url
    return result


def parse_timestamp(value: object, description: str) -> datetime:
    check(isinstance(value, str) and bool(value), f"{description} was missing")
    try:
        return datetime.fromisoformat(value.replace("Z", "+00:00"))
    except ValueError as error:
        raise SmokeCheckError(f"{description} was not a valid timestamp") from error


def verify_archive(archive_path: Path) -> dict[str, object]:
    expected_names = set(SELECTED_PATHS)
    unselected_names = set(FIXTURES) - expected_names
    with zipfile.ZipFile(archive_path) as archive:
        actual_names = archive.namelist()
        check(
            len(actual_names) == len(set(actual_names)),
            "downloaded ZIP contained duplicate entries",
        )
        check(
            set(actual_names) == expected_names,
            f"ZIP entries differed from selected files: {actual_names}",
        )
        check(
            not (set(actual_names) & unselected_names),
            "ZIP contained an unselected fixture",
        )
        contents: dict[str, dict[str, object]] = {}
        for relative_path in SELECTED_PATHS:
            actual = archive.read(relative_path)
            expected = FIXTURES[relative_path]
            check(actual == expected, f"ZIP content differed byte-for-byte: {relative_path}")
            contents[relative_path] = {
                "bytes": len(actual),
                "byteIdenticalToSource": True,
                "sha256": hashlib.sha256(actual).hexdigest(),
            }
    return {"entries": sorted(actual_names), "contents": contents}


def verify_authenticated_download(
    base_url: str,
    access_token: str,
    relative_path: str,
    expected: bytes,
) -> dict[str, object]:
    url = f"{base_url}/api/download?{urlencode({'path': relative_path})}"
    auth_headers = {"X-Lanparcel-Token": access_token}
    status, headers, full_body = http_request(url, headers=auth_headers)
    check(status == 200, f"authenticated download returned HTTP {status}")
    check(full_body == expected, "authenticated download bytes differed from the source fixture")
    etag = headers.get("ETag", "")
    expected_etag = f'"{hashlib.sha256(expected).hexdigest()}"'
    check(etag == expected_etag, f"authenticated download ETag differed: {etag!r}")
    check(len(full_body) > 1, "range fixture must contain at least two bytes")

    split_at = len(full_body) // 2
    ranges = ((0, split_at - 1), (split_at, len(full_body) - 1))
    chunks: list[bytes] = []
    content_ranges: list[str] = []
    for start, end in ranges:
        range_status, range_headers, range_body = http_request(
            url,
            headers={
                **auth_headers,
                "Range": f"bytes={start}-{end}",
                "If-Range": etag,
            },
        )
        expected_content_range = f"bytes {start}-{end}/{len(full_body)}"
        check(range_status == 206, f"authenticated range request returned HTTP {range_status}")
        check(
            range_headers.get("Content-Range") == expected_content_range,
            "authenticated range Content-Range differed: "
            f"{range_headers.get('Content-Range')!r}",
        )
        check(len(range_body) == end - start + 1, "authenticated range body had an incorrect length")
        chunks.append(range_body)
        content_ranges.append(expected_content_range)

    reconstructed = b"".join(chunks)
    check(reconstructed == full_body, "authenticated range responses did not reconstruct the full file")
    digest = hashlib.sha256(reconstructed).hexdigest()
    check(digest == hashlib.sha256(expected).hexdigest(), "authenticated range SHA-256 differed")
    return {
        "status": status,
        "etag": etag,
        "rangeStatuses": [206, 206],
        "contentRanges": content_ranges,
        "bytes": len(reconstructed),
        "sha256": digest,
    }


def load_playwright():
    try:
        from playwright.sync_api import sync_playwright
    except ImportError as error:
        raise SmokeCheckError(
            "Playwright Python dependency is missing. Install playwright and use "
            f"a Chromium browser from {BROWSER_CACHE}."
        ) from error
    return sync_playwright


def browser_executable() -> Path:
    configured = os.environ.get("PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH")
    if configured:
        candidate = Path(configured).expanduser()
        if candidate.is_file() and os.access(candidate, os.X_OK):
            return candidate
        raise SmokeCheckError(
            "Playwright browser dependency is unavailable: "
            f"PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH={configured!r} is not an executable. "
            f"Expected Chromium under {BROWSER_CACHE}."
        )

    candidates = list(BROWSER_CACHE.glob("chromium-*/chrome-linux64/chrome"))
    candidates = [path for path in candidates if path.is_file() and os.access(path, os.X_OK)]
    candidates.sort(key=lambda path: path.parent.parent.name, reverse=True)
    if not candidates:
        raise SmokeCheckError(
            "Playwright browser dependency is unavailable: no executable Chromium was "
            f"found under {BROWSER_CACHE}. Install the browser or set "
            "PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH."
        )
    return candidates[0]


def verify_denied_share(
    base_url: str,
    share_id: str,
    source_path: str,
    *,
    closed: bool,
    log: RunLog,
) -> dict[str, object]:
    status, _, body = http_request(f"{base_url}/api/public-share/{share_id}")
    check(status == 200, f"denied share metadata returned HTTP {status}")
    try:
        details = json.loads(body)
    except json.JSONDecodeError as error:
        raise SmokeCheckError("denied share metadata returned invalid JSON") from error
    check(isinstance(details, dict), "denied share metadata was not a JSON object")
    check(details.get("expired") is True, "denied share metadata was not marked expired")
    check(
        details.get("closed", False) is closed,
        "denied share metadata had an unexpected closed state",
    )
    expiration = parse_timestamp(details.get("expiresAt"), "denied share expiration")
    if closed:
        check(expiration > datetime.now(timezone.utc), "revoked share expiration was unexpectedly past")
    else:
        check(expiration <= datetime.now(timezone.utc), "expired share expiration was still in the future")
    check(details.get("name") == "", "denied share metadata exposed its name")
    check(details.get("itemCount") == 0, "denied share metadata exposed its item count")
    check(details.get("files") == [], "denied share metadata exposed its files")
    check(
        source_path not in json.dumps(details, ensure_ascii=False),
        "denied share metadata exposed the source filename",
    )

    download_status, download_headers, download_body = http_request(
        f"{base_url}/api/public-share/{share_id}/download/0"
    )
    check(download_status == 410, f"denied single-file download returned HTTP {download_status}")
    check(
        download_headers.get_content_type() == "text/html",
        "denied single-file response was not HTML",
    )
    denial_text = download_body.decode("utf-8", errors="replace")
    check("文件已到期" in denial_text, "denied download lacked its Chinese title")
    check("此分享链接已失效，无法下载文件。" in denial_text, "denied download lacked its Chinese message")
    check(source_path.encode("utf-8") not in download_body, "denied download exposed the filename")

    zip_status, zip_headers, zip_body = http_request(
        f"{base_url}/api/public-share/{share_id}/zip",
        method="POST",
        headers={"Content-Type": "application/json"},
        body=json.dumps({"indices": [0], "name": "失效分享.zip"}, ensure_ascii=False).encode(
            "utf-8"
        ),
    )
    check(zip_status == 410, f"denied ZIP request returned HTTP {zip_status}")
    check(zip_headers.get_content_type() == "text/html", "denied ZIP response was not HTML")
    check("文件已到期" in zip_body.decode("utf-8", errors="replace"), "denied ZIP lacked its Chinese title")
    check(source_path.encode("utf-8") not in zip_body, "denied ZIP response exposed the filename")
    log.write(f"verified {'revoked' if closed else 'expired'} share rejection")
    return {
        "metadataStatus": status,
        "expired": details.get("expired"),
        "closed": details.get("closed", False),
        "downloadStatus": download_status,
        "zipStatus": zip_status,
    }


def force_expiry(
    manifest_path: Path,
    share_id: str,
    expected_expiration: datetime,
    log: RunLog,
) -> None:
    try:
        manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as error:
        raise SmokeCheckError(f"could not read share manifest: {error}") from error
    check(isinstance(manifest, dict), "share manifest was not a JSON object")
    entry = manifest.get(share_id)
    check(isinstance(entry, dict), "expiring share was absent from the share manifest")
    expiration = parse_timestamp(entry.get("expiresAt"), "manifest expiration")
    check(
        expiration == expected_expiration,
        "manifest expiration differed from the ten-minute share API response",
    )
    entry["expiresAt"] = (
        datetime.now(timezone.utc) - timedelta(minutes=1)
    ).isoformat().replace("+00:00", "Z")
    try:
        manifest_path.write_text(
            json.dumps(manifest, ensure_ascii=False, indent=2) + "\n", encoding="utf-8"
        )
    except OSError as error:
        raise SmokeCheckError(f"could not mark share expired in its manifest: {error}") from error
    log.write("set the expiring share manifest timestamp in the past")


def revoke_share(
    base_url: str,
    access_token: str,
    share: dict[str, object],
    log: RunLog,
) -> dict[str, object]:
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
        "share revoke returned HTTP "
        f"{status}: {redact(body.decode('utf-8', errors='replace').strip())}",
    )
    try:
        response = json.loads(body)
    except json.JSONDecodeError as error:
        raise SmokeCheckError("share revoke returned invalid JSON") from error
    check(isinstance(response, dict) and response.get("closed") is True, "share revoke did not confirm closure")
    return response


def run_smoke(
    share_directory: Path, binary_path: Path, artifacts_directory: Path, log: RunLog
) -> dict[str, object]:
    write_fixtures(share_directory)
    source_hashes_before = snapshot_sources(share_directory)
    build_server(binary_path, log)
    server: subprocess.Popen[str] | None = None
    browser_path: Path | None = None
    try:
        server, access_url = start_server(binary_path, share_directory, log)
        base_url, access_token = access_details(access_url)
        main_share = create_share(base_url, access_token, tuple(FIXTURES))
        expiring_share = create_share(
            base_url, access_token, (SELECTED_PATHS[0],), expires_in="10m"
        )
        revoked_share = create_share(
            base_url, access_token, (SELECTED_PATHS[0],), expires_in="24h"
        )
        authenticated_download_result = verify_authenticated_download(
            base_url,
            access_token,
            SELECTED_PATHS[0],
            FIXTURES[SELECTED_PATHS[0]],
        )
        expiring_at = parse_timestamp(expiring_share.get("expiresAt"), "short-lived share expiration")
        remaining = expiring_at - datetime.now(timezone.utc)
        check(
            timedelta(minutes=9) < remaining < timedelta(minutes=11),
            "share API did not return an expiration approximately ten minutes away",
        )
        log.write("created the main, expiring, and revocation-test shares")
        log.write("verified authenticated full-file and ranged downloads")

        sync_playwright = load_playwright()
        browser_path = browser_executable()
        log.write(f"using Chromium executable {browser_path}")
        try:
            with sync_playwright() as playwright:
                try:
                    browser = playwright.chromium.launch(
                        headless=True,
                        executable_path=str(browser_path),
                        args=["--no-sandbox"],
                    )
                except Exception as error:
                    raise SmokeCheckError(
                        "Playwright browser dependencies are unavailable: could not launch "
                        f"Chromium from {browser_path}. Expected a working browser in "
                        f"{BROWSER_CACHE}: {error}"
                    ) from error
                try:
                    context = browser.new_context(
                        accept_downloads=True,
                        viewport=MOBILE_VIEWPORT,
                        is_mobile=True,
                        has_touch=True,
                        device_scale_factor=1,
                        locale="zh-CN",
                    )
                    try:
                        page = context.new_page()
                        page_errors: list[str] = []
                        console_errors: list[str] = []
                        server_errors: list[str] = []
                        unauthorized_responses: list[str] = []
                        page.on("pageerror", lambda error: page_errors.append(redact(str(error))))

                        def record_console(message: object) -> None:
                            if getattr(message, "type", "") != "error":
                                return
                            location = getattr(message, "location", {})
                            if callable(location):
                                location = location()
                            source = location.get("url", "") if isinstance(location, dict) else ""
                            text = str(getattr(message, "text", message))
                            console_errors.append(redact(f"{text} ({source})" if source else text))

                        def record_response(response: object) -> None:
                            status = int(getattr(response, "status", 0))
                            url = redact(str(getattr(response, "url", "")))
                            if status >= 500:
                                server_errors.append(f"HTTP {status} {url}")
                            elif status == 401:
                                request = getattr(response, "request", None)
                                method = getattr(request, "method", "?")
                                unauthorized_responses.append(f"{method} {url}")

                        page.on("console", record_console)
                        context.on("response", record_response)
                        page.goto(str(main_share["shareURL"]), wait_until="networkidle", timeout=REQUEST_TIMEOUT_SECONDS * 1000)
                        page.add_style_tag(
                            content=(
                                "#public-share-url, #public-share-qr-link, #download-qr, "
                                ".public-share-link-row, .public-share-qr-wrap "
                                "{ visibility: hidden !important; }"
                            )
                        )
                        file_rows = page.locator("#public-share-files .public-share-file")
                        file_rows.first.wait_for(state="visible", timeout=REQUEST_TIMEOUT_SECONDS * 1000)
                        check(file_rows.count() == len(FIXTURES), "public share showed an unexpected file count")
                        displayed_names = page.locator(
                            "#public-share-files .public-share-file-info strong"
                        ).all_inner_texts()
                        check(
                            displayed_names == list(FIXTURES),
                            f"public share names differed: {displayed_names}",
                        )
                        check(
                            sum(name.endswith("说明.txt") for name in displayed_names) == 2,
                            "public share did not show two identical basenames in separate directories",
                        )
                        single_file = SELECTED_PATHS[0]
                        single_index = list(FIXTURES).index(single_file)
                        single_row = file_rows.nth(single_index)
                        single_link = single_row.get_by_role(
                            "link", name=f"下载 {single_file}"
                        )
                        with page.expect_download() as single_download_event:
                            single_link.click()
                        single_download = single_download_event.value
                        expected_single_name = single_file.rsplit("/", 1)[-1]
                        check(
                            single_download.suggested_filename == expected_single_name,
                            "single-file download filename differed: "
                            f"{single_download.suggested_filename}",
                        )
                        single_path = artifacts_directory / "single-selected-file.txt"
                        single_download.save_as(single_path)
                        check(single_download.failure() is None, "single-file browser download failed")
                        check(
                            single_path.read_bytes() == FIXTURES[single_file],
                            "single-file browser download bytes differed from the source fixture",
                        )
                        single_download_result = {
                            "filename": single_download.suggested_filename,
                            "bytes": single_path.stat().st_size,
                            "sha256": hashlib.sha256(single_path.read_bytes()).hexdigest(),
                        }
                        queue_empty = page.locator("#share-queue-empty")
                        queue_empty.wait_for(state="visible")
                        page.screenshot(
                            path=str(artifacts_directory / "mobile-before-selection.png"),
                            full_page=True,
                        )

                        download_button = page.locator("#download-share-queue")
                        check(download_button.is_disabled(), "download button was enabled for an empty queue")
                        selected_indices = [list(FIXTURES).index(path) for path in SELECTED_PATHS]
                        for index in selected_indices:
                            page.locator(f'[data-share-file-index="{index}"]').check()
                        check(not download_button.is_disabled(), "download button did not enable after selection")
                        check(
                            page.locator("#share-queue-list .share-queue-item").count() == len(SELECTED_PATHS),
                            "queue did not contain exactly the selected files",
                        )
                        archive_name = "局域网选中文件包.zip"
                        archive_name_input = page.locator("#share-archive-name")
                        check(archive_name_input.is_visible(), "archive name input was not visible for multiple files")
                        archive_name_input.fill(archive_name)
                        page.screenshot(
                            path=str(artifacts_directory / "mobile-selected-files.png"),
                            full_page=True,
                        )
                        with page.expect_download() as download_event:
                            download_button.click()
                        archive_download = download_event.value
                        check(
                            archive_download.suggested_filename == archive_name,
                            "downloaded ZIP filename differed from the Chinese archive name: "
                            f"{archive_download.suggested_filename}",
                        )
                        archive_path = artifacts_directory / "selected-files.zip"
                        archive_download.save_as(archive_path)
                        page.wait_for_function(
                            "document.querySelector('#share-queue-status')?.textContent === '压缩包已生成并开始下载'",
                            timeout=REQUEST_TIMEOUT_SECONDS * 1000,
                        )
                        archive_result = verify_archive(archive_path)
                        page.screenshot(
                            path=str(artifacts_directory / "mobile-selected-download-complete.png"),
                            full_page=True,
                        )
                        check(not page_errors, f"browser page errors: {'; '.join(page_errors)}")
                        check(not console_errors, f"browser console errors: {'; '.join(console_errors)}")
                        check(
                            not unauthorized_responses,
                            f"unexpected HTTP 401 responses: {'; '.join(unauthorized_responses)}",
                        )
                        check(not server_errors, f"HTTP 5xx responses: {'; '.join(server_errors)}")
                    finally:
                        context.close()
                finally:
                    browser.close()
        finally:
            # The server is restarted below to make the persisted expiry take effect.
            stop_server(server, log)
            server = None

        force_expiry(
            share_directory / ".lanparcel" / "qr-shares.json",
            str(expiring_share["shareId"]),
            expiring_at,
            log,
        )
        server, access_url = start_server(binary_path, share_directory, log)
        base_url, access_token = access_details(access_url)
        expired_result = verify_denied_share(
            base_url,
            str(expiring_share["shareId"]),
            SELECTED_PATHS[0],
            closed=False,
            log=log,
        )
        revoke_response = revoke_share(base_url, access_token, revoked_share, log)
        revoked_result = verify_denied_share(
            base_url,
            str(revoked_share["shareId"]),
            SELECTED_PATHS[0],
            closed=True,
            log=log,
        )
        source_hashes_after = snapshot_sources(share_directory)
        check(
            source_hashes_after == source_hashes_before,
            "source file SHA-256 hashes changed during the smoke check",
        )
        log.write("source SHA-256 hashes remained unchanged")
        return {
            "status": "passed",
            "fixtureFiles": list(FIXTURES),
            "selectedFiles": list(SELECTED_PATHS),
            "unselectedFiles": sorted(set(FIXTURES) - set(SELECTED_PATHS)),
            "duplicateBasename": "说明.txt",
            "archiveFilename": archive_download.suggested_filename,
            "archive": archive_result,
            "singleFileDownload": single_download_result,
            "authenticatedDownload": authenticated_download_result,
            "sourceSha256Before": source_hashes_before,
            "sourceSha256After": source_hashes_after,
            "sourceFilesUnchanged": True,
            "mobileViewport": MOBILE_VIEWPORT,
            "browserExecutable": str(browser_path) if browser_path else "",
            "browserPageErrors": page_errors,
            "browserConsoleErrors": console_errors,
            "http5xxResponses": server_errors,
            "unauthorizedResponses": unauthorized_responses,
            "screenshots": [
                str(artifacts_directory / "mobile-before-selection.png"),
                str(artifacts_directory / "mobile-selected-files.png"),
                str(artifacts_directory / "mobile-selected-download-complete.png"),
            ],
            "expiredShare": expired_result,
            "revokedShare": {**revoked_result, "revokeClosed": revoke_response.get("closed") is True},
        }
    finally:
        if server is not None:
            stop_server(server, log)


def write_evidence(path: Path, result: dict[str, object]) -> None:
    path.write_text(json.dumps(result, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")


def main() -> int:
    artifacts_directory = Path(
        tempfile.mkdtemp(prefix="lanparcel-selected-zip-", dir=tempfile.gettempdir())
    )
    log = RunLog(artifacts_directory / "run.log")
    evidence_path = artifacts_directory / "evidence.json"
    share_directory = artifacts_directory / "share"
    share_directory.mkdir()
    result: dict[str, object]
    try:
        log.write(f"artifacts directory: {artifacts_directory}")
        smoke_result = run_smoke(
            share_directory,
            artifacts_directory / "lanparcel",
            artifacts_directory,
            log,
        )
        result = {
            **smoke_result,
            "artifactsDirectory": str(artifacts_directory),
            "runLog": str(log.path),
            "evidence": str(evidence_path),
        }
        write_evidence(evidence_path, result)
        print(json.dumps(result, ensure_ascii=False, indent=2))
        return 0
    except Exception as error:
        message = redact(str(error))
        log.write(f"failure: {message}")
        failure_path = artifacts_directory / "failure.txt"
        failure_path.write_text(message + "\n", encoding="utf-8")
        result = {
            "status": "failed",
            "error": message,
            "artifactsDirectory": str(artifacts_directory),
            "runLog": str(log.path),
            "failure": str(failure_path),
            "evidence": str(evidence_path),
        }
        write_evidence(evidence_path, result)
        print(json.dumps(result, ensure_ascii=False, indent=2))
        print(f"Smoke check failed. Artifacts: {artifacts_directory}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
