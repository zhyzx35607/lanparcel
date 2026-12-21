#!/usr/bin/env python3
"""通过真实浏览器验证分享页文本预览、文件下载和 ZIP 下载。"""

from __future__ import annotations

import hashlib
import io
import json
import os
import queue
import re
import subprocess
import tempfile
import threading
import time
import zipfile
from pathlib import Path
from urllib.parse import urlsplit

from playwright.sync_api import sync_playwright


REPOSITORY_ROOT = Path(__file__).resolve().parent.parent
EVIDENCE_DIRECTORY = Path(tempfile.gettempdir()) / "lanparcel-text-file-preview"
STARTUP_TIMEOUT_SECONDS = 15
ACCESS_URL_PATTERN = re.compile(
    r"访问地址：(http://127\.0\.0\.1:\d+/?\?token=[^\s]+)"
)
TOKEN_PATTERN = re.compile(r"([?&]token=)[^\s&#]+", re.IGNORECASE)
SHARE_PATH_PATTERN = re.compile(r"(/(?:s|api/public-share|api/share)/)[^/?#\s]+")
PUBLIC_SHARE_ENDPOINT_PATTERN = re.compile(
    r"^/api/public-share/[^/]+/(preview|download)/(\d+)$"
)
SMALL_NAME = "中文 文本.txt"
MARKDOWN_NAME = "原文 标记.md"
HTML_NAME = "标签 内容.json"
LOG_NAME = "访问记录.log"
CSV_NAME = "表格 数据.csv"
LARGE_NAME = "大型 文件.txt"
BINARY_TEXT_NAME = "含空字节 文本.txt"
BINARY_NAME = "二进制 文件.dat"
INVALID_UTF8_NAME = "无效编码 文本.txt"
SMALL_CONTENT = (
    "标题：文本预览验证\n"
    "  两个空格开头\n"
    "\t制表符开头\n"
    "保留空行\n"
    "\n"
    "末尾换行\n"
).encode("utf-8")
MARKDOWN_CONTENT = "# 中文标题\n\n  - 保留缩进\n  - 保留换行\n".encode("utf-8")
HTML_CONTENT = (
    '<div class="sample">文字保持原样</div>\n'
    "<script>not-run()</script>\n"
).encode("utf-8")
LOG_CONTENT = "2026-12-21 09:30:00 INFO 文件已接收\n2026-12-21 09:30:01 INFO 校验完成\n".encode(
    "utf-8"
)
CSV_CONTENT = "姓名,备注\n小明,含空格 的字段\n小红,第二行\n".encode("utf-8")
LARGE_CONTENT = (
    "大型文本文件开头：预览应保留源文件前缀\n".encode("utf-8")
    + b"0123456789abcdef\n" * 20_000
)
BINARY_TEXT_CONTENT = b"UTF-8 text before binary data\n\x00\xff\n"
BINARY_CONTENT = bytes(range(256)) + b"\x00\xffLanParcel binary fixture\n"
INVALID_UTF8_CONTENT = b"UTF-8 text prefix\n\xff\xfe\x80\n"
FIXTURES = {
    SMALL_NAME: SMALL_CONTENT,
    MARKDOWN_NAME: MARKDOWN_CONTENT,
    HTML_NAME: HTML_CONTENT,
    LOG_NAME: LOG_CONTENT,
    CSV_NAME: CSV_CONTENT,
    LARGE_NAME: LARGE_CONTENT,
    BINARY_TEXT_NAME: BINARY_TEXT_CONTENT,
    BINARY_NAME: BINARY_CONTENT,
    INVALID_UTF8_NAME: INVALID_UTF8_CONTENT,
}


class SmokeCheckError(RuntimeError):
    """Raised when an expected smoke-check condition is not met."""


def check(condition: bool, message: str) -> None:
    if not condition:
        raise SmokeCheckError(message)


def redact_message(message: str) -> str:
    message = TOKEN_PATTERN.sub(r"\1[redacted]", message)
    message = SHARE_PATH_PATTERN.sub(r"\1[redacted]", message)
    message = re.sub(r"https?://[^\s\"'<>]+", "[URL]", message)
    message = re.sub(r"(?<![A-Za-z0-9])/(?:[^\s:]+)", "[path]", message)
    message = re.sub(r"\b[A-Za-z]:\\[^\s]+", "[path]", message)
    return message


def public_share_endpoint_template(path: str) -> str:
    match = PUBLIC_SHARE_ENDPOINT_PATTERN.fullmatch(path)
    if not match:
        return "[redacted endpoint]"
    return f"/api/public-share/[redacted]/{match.group(1)}/{match.group(2)}"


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
        raise SmokeCheckError("could not run Go build") from error
    if result.returncode:
        raise SmokeCheckError("Go build failed")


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
        raise SmokeCheckError("could not start the local server") from error

    lines: queue.Queue[str | None] = queue.Queue()

    def read_output() -> None:
        assert process.stdout is not None
        for line in process.stdout:
            lines.put(line)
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
                return process, match.group(1)
        raise SmokeCheckError("local server did not report a ready address")
    except BaseException:
        stop_server(process)
        raise


def public_share_row(page: object, filename: str) -> object:
    rows = page.locator("#public-share-files .public-share-file")
    for index in range(rows.count()):
        row = rows.nth(index)
        name = row.locator(".public-share-file-info strong").inner_text().strip()
        if name == filename:
            return row
    raise SmokeCheckError("share file list is missing a fixture")


def original_download_path(row: object, share_id: str, filename: str) -> str:
    download_url = row.get_by_role("link", name=f"下载 {filename}").get_attribute("href")
    check(download_url is not None, "share file is missing its original download URL")
    match = re.fullmatch(
        r"/api/public-share/([^/]+)/download/(\d+)",
        urlsplit(download_url).path,
    )
    check(
        match is not None and match.group(1) == share_id,
        "original download URL did not use the current public share",
    )
    assert match is not None
    return urlsplit(download_url).path


def preview_path_for_row(row: object, share_id: str, filename: str) -> str:
    download_path = original_download_path(row, share_id, filename)
    match = re.fullmatch(r"/api/public-share/[^/]+/download/(\d+)", download_path)
    assert match is not None
    return f"/api/public-share/{share_id}/preview/{match.group(1)}"


def wait_for_preview(page: object, panel: object, status: str) -> None:
    panel_id = panel.get_attribute("id")
    page.wait_for_function(
        "([selector, expected]) => document.querySelector(selector)?.textContent === expected",
        arg=[f"#{panel_id} .public-share-text-file-preview-status", status],
        timeout=10_000,
    )


def save_original_download(
    page: object, evidence_directory: Path, filename: str, share_id: str
) -> tuple[bytes, int, str]:
    row = public_share_row(page, filename)
    link = row.get_by_role("link", name=f"下载 {filename}")
    endpoint = original_download_path(row, share_id, filename)
    match = re.fullmatch(r"/api/public-share/[^/]+/download/(\d+)", endpoint)
    check(match is not None, "原文件下载地址格式不正确")
    assert match is not None
    with page.expect_download() as download_event:
        link.click()
    download = download_event.value
    check(download.suggested_filename == filename, "下载文件名发生变化")
    destination = evidence_directory / "downloads" / filename
    destination.parent.mkdir(parents=True, exist_ok=True)
    download.save_as(destination)
    return destination.read_bytes(), int(match.group(1)), endpoint


def run_browser_checks(
    owner_url: str, evidence_directory: Path, share_directory: Path
) -> dict[str, object]:
    page_errors: list[str] = []
    console_errors: list[str] = []
    http_5xx_responses: list[int] = []
    preview_responses: list[dict[str, object]] = []
    observed_preview_routes: list[tuple[str, int]] = []
    expected_preview_routes: list[tuple[str, int]] = []
    browser_steps: list[dict[str, object]] = []
    expected_preview_path = [""]

    with sync_playwright() as playwright:
        browser_options: dict[str, object] = {"headless": True}
        executable_path = os.environ.get("PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH")
        if executable_path:
            browser_options["executable_path"] = executable_path
        browser = playwright.chromium.launch(**browser_options)
        try:
            context = browser.new_context(accept_downloads=True)
            owner_page = context.new_page()

            def capture_page(page: object) -> None:
                page.on(
                    "pageerror",
                    lambda error: page_errors.append(redact_message(str(error))),
                )
                page.on(
                    "console",
                    lambda message: console_errors.append(
                        redact_message(message.text)
                    )
                    if message.type == "error"
                    else None,
                )
                page.on(
                    "response",
                    lambda response: http_5xx_responses.append(response.status)
                    if response.status >= 500
                    else None,
                )

            capture_page(owner_page)
            owner_page.goto(owner_url, wait_until="networkidle")
            file_checkboxes = owner_page.locator("#file-rows input[data-path]")
            file_checkboxes.first.wait_for(state="visible")
            check(file_checkboxes.count() == len(FIXTURES), "owner file list is incomplete")
            for index in range(file_checkboxes.count()):
                checkbox = file_checkboxes.nth(index)
                if checkbox.get_attribute("data-path") in FIXTURES:
                    checkbox.check()
            check(
                owner_page.locator("#file-rows input[data-path]:checked").count()
                == len(FIXTURES),
                "not all preview fixtures were selected",
            )
            owner_page.locator("#create-share").click()
            share_card = owner_page.locator("#share-result-list .share-result-card").last
            share_card.wait_for(state="visible", timeout=10_000)
            share_url = share_card.locator(".share-link-input").input_value()
            share_match = re.fullmatch(r"/s/([^/]+)", urlsplit(share_url).path)
            check(share_match is not None, "工作台未能创建公开分享链接")
            assert share_match is not None
            share_id = share_match.group(1)
            browser_steps.append(
                {
                    "action": "通过工作台选择六个测试文件并创建公开分享",
                    "route": "/s/[redacted]",
                    "result": "成功；分享 ID 已脱敏",
                }
            )

            visitor_page = context.new_page()
            capture_page(visitor_page)

            def capture_preview_response(response: object) -> None:
                path = urlsplit(response.url).path
                if "/preview/" not in path:
                    return
                headers = response.headers
                observed_preview_routes.append((path, response.status))
                preview_responses.append(
                    {
                        "endpoint": public_share_endpoint_template(path),
                        "matchesOriginalShareAndFile": path == expected_preview_path[0],
                        "status": response.status,
                        "contentType": headers.get("content-type", ""),
                        "nosniff": headers.get("x-content-type-options", ""),
                        "previewError": headers.get("x-preview-error", ""),
                        "truncatedHeader": headers.get("x-preview-truncated", ""),
                    }
                )

            visitor_page.on("response", capture_preview_response)
            visitor_page.goto(share_url, wait_until="networkidle")
            rows = visitor_page.locator("#public-share-files .public-share-file")
            rows.first.wait_for(state="visible")
            check(rows.count() == len(FIXTURES), "public share file list is incomplete")
            check(
                not preview_responses,
                "public share page issued text preview requests before user interaction",
            )
            browser_steps.append(
                {
                    "action": "打开公开分享页但不点击预览",
                    "result": "页面加载期间未批量请求文本预览内容",
                }
            )

            def expect_preview(row: object, filename: str, status: int = 200) -> str:
                path = preview_path_for_row(row, share_id, filename)
                expected_preview_path[0] = path
                expected_preview_routes.append((path, status))
                return path

            small_row = public_share_row(visitor_page, SMALL_NAME)
            small_button = small_row.get_by_role("button", name=f"预览 {SMALL_NAME}")
            small_panel = small_row.locator(".public-share-text-file-preview")
            small_content = small_row.locator(".public-share-text-file-preview-content")
            small_preview_path = expect_preview(small_row, SMALL_NAME)
            small_button.click()
            wait_for_preview(visitor_page, small_panel, "预览已加载。")
            check(small_panel.is_visible(), "small text preview did not open")
            check(
                small_content.text_content() == SMALL_CONTENT.decode("utf-8"),
                "small text preview changed whitespace or newlines",
            )
            check(small_button.get_attribute("aria-expanded") == "true", "preview button did not expose its open state")
            browser_steps.append(
                {
                    "action": "预览含中文文件名的 UTF-8 文本并核对空白字符",
                    "result": "中文、缩进、空行与末尾换行均逐字符一致",
                }
            )
            small_panel.screenshot(path=evidence_directory / "text-preview.png")
            small_row.get_by_role(
                "button", name=f"关闭 {SMALL_NAME} 的文本预览"
            ).click()
            check(small_panel.is_hidden(), "close preview did not hide the panel")
            check(small_button.get_attribute("aria-expanded") == "false", "closing preview did not reset its button")
            expect_preview(small_row, SMALL_NAME)
            small_button.click()
            wait_for_preview(visitor_page, small_panel, "预览已加载。")
            check(small_content.text_content() == SMALL_CONTENT.decode("utf-8"), "reopened preview content changed")

            html_row = public_share_row(visitor_page, HTML_NAME)
            html_button = html_row.get_by_role("button", name=f"预览 {HTML_NAME}")
            html_panel = html_row.locator(".public-share-text-file-preview")
            expect_preview(html_row, HTML_NAME)
            html_button.click()
            wait_for_preview(visitor_page, html_panel, "预览已加载。")
            html_content = html_row.locator(".public-share-text-file-preview-content")
            check(html_content.text_content() == HTML_CONTENT.decode("utf-8"), "literal HTML text changed")
            check(html_content.locator("*").count() == 0, "literal HTML was parsed as markup")
            check(small_panel.is_hidden(), "opening another preview left two panels active")

            markdown_row = public_share_row(visitor_page, MARKDOWN_NAME)
            markdown_button = markdown_row.get_by_role("button", name=f"预览 {MARKDOWN_NAME}")
            markdown_panel = markdown_row.locator(".public-share-text-file-preview")
            expect_preview(markdown_row, MARKDOWN_NAME)
            markdown_button.click()
            wait_for_preview(visitor_page, markdown_panel, "预览已加载。")
            markdown_content = markdown_row.locator(
                ".public-share-text-file-preview-content"
            )
            check(markdown_content.text_content() == MARKDOWN_CONTENT.decode("utf-8"), "Markdown source changed")
            check(html_panel.is_hidden(), "switching preview left multiple panels open")

            large_row = public_share_row(visitor_page, LARGE_NAME)
            large_button = large_row.get_by_role("button", name=f"预览 {LARGE_NAME}")
            large_panel = large_row.locator(".public-share-text-file-preview")
            large_content = large_row.locator(".public-share-text-file-preview-content")
            large_preview_path = expect_preview(large_row, LARGE_NAME)
            large_button.click()
            wait_for_preview(
                visitor_page,
                large_panel,
                "仅显示文件开头部分，预览内容已截断。",
            )
            preview_text = large_content.text_content()
            preview_bytes = preview_text.encode("utf-8")
            check(len(LARGE_CONTENT) > 128 * 1024, "large fixture is not over 128 KiB")
            check(
                len(preview_bytes) < len(LARGE_CONTENT)
                and len(preview_bytes) <= 128 * 1024
                and LARGE_CONTENT.startswith(preview_bytes),
                "large preview exceeded 128 KiB or was not an exact source prefix",
            )
            browser_steps.append(
                {
                    "action": "预览超过 128 KiB 的大型文本",
                    "result": "预览已截断，显示内容与源文件前缀完全一致",
                    "sourceBytes": len(LARGE_CONTENT),
                    "previewBytes": len(preview_bytes),
                }
            )

            for filename, original_bytes in (
                (LOG_NAME, LOG_CONTENT),
                (CSV_NAME, CSV_CONTENT),
            ):
                text_row = public_share_row(visitor_page, filename)
                text_button = text_row.get_by_role(
                    "button", name=f"预览 {filename}"
                )
                text_panel = text_row.locator(".public-share-text-file-preview")
                text_content = text_row.locator(
                    ".public-share-text-file-preview-content"
                )
                expect_preview(text_row, filename)
                text_button.click()
                wait_for_preview(visitor_page, text_panel, "预览已加载。")
                check(text_panel.is_visible(), f"{filename} preview did not open")
                check(
                    text_content.text_content() == original_bytes.decode("utf-8"),
                    f"{filename} preview changed its source text",
                )
                browser_steps.append(
                    {
                        "action": f"预览 {filename}",
                        "result": "UTF-8 文本与源文件逐字符一致",
                    }
                )

            binary_text_row = public_share_row(visitor_page, BINARY_TEXT_NAME)
            binary_text_button = binary_text_row.get_by_role(
                "button", name=f"预览 {BINARY_TEXT_NAME}"
            )
            binary_text_panel = binary_text_row.locator(
                ".public-share-text-file-preview"
            )
            binary_text_status = binary_text_row.locator(
                ".public-share-text-file-preview-status"
            )
            binary_text_path = expect_preview(
                binary_text_row, BINARY_TEXT_NAME, status=204
            )
            binary_text_button.click()
            visitor_page.wait_for_function(
                "selector => { const status = document.querySelector(selector); "
                "return status?.textContent.includes('二进制文件不支持文本预览') "
                "&& status.classList.contains('is-error'); }",
                arg=f"#{binary_text_panel.get_attribute('id')} .public-share-text-file-preview-status",
                timeout=10_000,
            )
            check(binary_text_panel.is_visible(), "binary text preview did not open")
            check(
                "二进制文件不支持文本预览" in binary_text_status.text_content(),
                "NUL-containing text file did not show the Chinese binary error",
            )
            browser_steps.append(
                {
                    "action": "点击预览含 NUL 字节的 .txt 文件",
                    "result": "服务返回无正文预览状态并显示中文二进制说明；原文件仍可下载",
                }
            )

            invalid_utf8_row = public_share_row(visitor_page, INVALID_UTF8_NAME)
            invalid_utf8_button = invalid_utf8_row.get_by_role(
                "button", name=f"预览 {INVALID_UTF8_NAME}"
            )
            invalid_utf8_panel = invalid_utf8_row.locator(
                ".public-share-text-file-preview"
            )
            invalid_utf8_path = expect_preview(
                invalid_utf8_row, INVALID_UTF8_NAME, status=204
            )
            invalid_utf8_button.click()
            visitor_page.wait_for_function(
                "selector => { const status = document.querySelector(selector); "
                "return status?.textContent.includes('文本预览仅支持 UTF-8 编码') "
                "&& status.classList.contains('is-error'); }",
                arg=f"#{invalid_utf8_panel.get_attribute('id')} .public-share-text-file-preview-status",
                timeout=10_000,
            )
            check(invalid_utf8_panel.is_visible(), "invalid UTF-8 preview did not open")
            check(
                invalid_utf8_row.locator(
                    ".public-share-text-file-preview-status"
                ).get_attribute("class").find("is-error") >= 0,
                "invalid UTF-8 preview did not show an error state",
            )
            browser_steps.append(
                {
                    "action": "尝试预览无效 UTF-8 文本",
                    "result": "服务返回无正文预览状态并显示 UTF-8 编码说明；原文件仍可下载",
                }
            )

            binary_row = public_share_row(visitor_page, BINARY_NAME)
            check(
                binary_row.get_by_role("button", name=f"预览 {BINARY_NAME}").count()
                == 0,
                "binary file unexpectedly exposes a text preview control",
            )
            check(
                binary_row.locator(".public-share-text-file-preview").count() == 0,
                "binary file unexpectedly contains a text preview panel",
            )
            browser_steps.append(
                {
                    "action": "检查二进制文件行",
                    "result": "未显示文本预览按钮或预览面板",
                }
            )

            download_hashes: dict[str, str] = {}
            share_files_by_index: dict[int, tuple[str, bytes]] = {}
            for filename, original_bytes in FIXTURES.items():
                downloaded_bytes, file_index, endpoint = save_original_download(
                    visitor_page, evidence_directory, filename, share_id
                )
                check(downloaded_bytes == original_bytes, "download bytes differ from source file")
                digest = hashlib.sha256(downloaded_bytes).hexdigest()
                download_hashes[filename] = digest
                share_files_by_index[file_index] = (filename, original_bytes)
                browser_steps.append(
                    {
                        "action": f"下载原文件 {filename}",
                        "endpoint": public_share_endpoint_template(endpoint),
                        "result": "下载字节与源文件完全一致",
                        "bytes": len(downloaded_bytes),
                        "sha256": digest,
                    }
                )

            zip_link = visitor_page.locator("#download-all")
            check(not zip_link.is_hidden(), "public share ZIP download is hidden")
            zip_url = urlsplit(zip_link.get_attribute("href") or "")
            check(
                zip_url.path == f"/s/{share_id}/zip",
                "ZIP download did not use the current public share",
            )
            with visitor_page.expect_download() as zip_event:
                zip_link.click()
            zip_download = zip_event.value
            check(zip_download.suggested_filename.lower().endswith(".zip"), "ZIP filename is unexpected")
            zip_path = evidence_directory / "downloads" / zip_download.suggested_filename
            zip_download.save_as(zip_path)
            zip_bytes = zip_path.read_bytes()
            with zipfile.ZipFile(io.BytesIO(zip_bytes)) as archive:
                archive_entries = archive.namelist()
                check(
                    len(archive_entries) == len(FIXTURES)
                    and set(archive_entries) == set(FIXTURES),
                    "ZIP entries do not match the shared fixture filenames",
                )
                for filename, original_bytes in FIXTURES.items():
                    check(
                        archive.read(filename) == original_bytes,
                        "ZIP entry bytes differ from source file",
                    )
            zip_hash = hashlib.sha256(zip_bytes).hexdigest()
            browser_steps.append(
                {
                    "action": "通过公开分享页下载 ZIP 并检查全部条目",
                    "endpoint": "/s/[redacted]/zip",
                    "result": "全部文件名和每个条目的原始字节均与源文件一致",
                    "bytes": len(zip_bytes),
                    "sha256": zip_hash,
                }
            )

            (share_directory / LOG_NAME).unlink()
            removed_row = public_share_row(visitor_page, LOG_NAME)
            removed_button = removed_row.get_by_role(
                "button", name=f"预览 {LOG_NAME}"
            )
            removed_panel = removed_row.locator(".public-share-text-file-preview")
            removed_status = removed_row.locator(
                ".public-share-text-file-preview-status"
            )
            removed_preview_path = expect_preview(removed_row, LOG_NAME, status=204)
            removed_button.click()
            visitor_page.wait_for_function(
                "selector => { const status = document.querySelector(selector); "
                "return status?.textContent.includes('文件不存在或已被移除，无法预览。') "
                "&& status.classList.contains('is-error'); }",
                arg=f"#{removed_panel.get_attribute('id')} .public-share-text-file-preview-status",
                timeout=10_000,
            )
            check(removed_panel.is_visible(), "removed file preview did not open")
            check(
                "文件不存在或已被移除，无法预览。" in removed_status.text_content(),
                "removed file did not show its Chinese missing-file error",
            )
            browser_steps.append(
                {
                    "action": "从分享目录移除文件后点击其预览",
                    "result": "服务返回无正文预览状态，页面显示文件已移除的中文说明",
                }
            )

            check(
                len(preview_responses) == len(expected_preview_routes)
                and sorted(observed_preview_routes)
                == sorted(expected_preview_routes)
                and all(
                    response["matchesOriginalShareAndFile"] is True
                    for response in preview_responses
                ),
                "preview requests did not match their original share/file authorization",
            )
            check(
                all(
                    response["status"] == 200
                    and response["contentType"] == "text/plain; charset=utf-8"
                    and response["nosniff"] == "nosniff"
                    and not response["previewError"]
                    for response in preview_responses
                    if response["status"] == 200
                )
                and all(
                    response["status"] == 204
                    and response["previewError"] in {"binary", "encoding", "unavailable"}
                    and not response["truncatedHeader"]
                    for response in preview_responses
                    if response["status"] == 204
                ),
                "preview responses did not use safe UTF-8 text or no-content error headers",
            )
            check(
                {
                    response["previewError"]
                    for response in preview_responses
                    if response["status"] == 204
                }
                == {"binary", "encoding", "unavailable"},
                "binary, invalid UTF-8, or removed preview state was not reported",
            )
            check(
                any(
                    response["endpoint"]
                    == public_share_endpoint_template(large_preview_path)
                    and response["truncatedHeader"].lower() == "true"
                    for response in preview_responses
                ),
                "large preview response did not signal truncation",
            )
            check(not page_errors, "browser page errors occurred")
            check(not console_errors, f"browser console errors occurred: {console_errors[:5]}")
            check(not http_5xx_responses, "HTTP 5xx responses occurred")
            return {
                "checks": {
                    "shareCreatedThroughOwnerUI": True,
                    "textPreviewExact": True,
                    "previewCloseAndReopen": True,
                    "literalHTMLRenderedAsText": True,
                    "largePreviewTruncatedAtSourcePrefix": True,
                    "logAndCsvPreviewExact": True,
                    "binaryHasNoTextPreview": True,
                    "nulTextPreviewRejectedAndDownloadable": True,
                    "allOriginalDownloadsByteIdentical": True,
                    "zipEntriesByteIdentical": True,
                    "previewResponseCount": len(preview_responses),
                    "invalidUtf8PreviewRejected": True,
                    "removedFilePreviewRejected": True,
                    "noAutomaticPreviewRequests": True,
                },
                "fixtures": [
                    {
                        "name": filename,
                        "bytes": len(content),
                        "sha256": hashlib.sha256(content).hexdigest(),
                    }
                    for filename, content in FIXTURES.items()
                ],
                "downloads": {
                    filename: {
                        "bytes": len(FIXTURES[filename]),
                        "sha256": digest,
                    }
                    for filename, digest in download_hashes.items()
                },
                "zip": {
                    "name": zip_download.suggested_filename,
                    "bytes": len(zip_bytes),
                    "sha256": zip_hash,
                    "entries": list(FIXTURES),
                },
                "largePreview": {
                    "sourceBytes": len(LARGE_CONTENT),
                    "previewBytes": len(preview_bytes),
                    "prefixMatchesSource": True,
                },
                "browserPageErrors": page_errors,
                "browserConsoleErrors": console_errors,
                "http5xxResponses": http_5xx_responses,
                "previewResponses": preview_responses,
                "browserExecution": {
                    "engine": "Chromium",
                    "version": browser.version,
                    "headless": True,
                },
                "browserSteps": browser_steps,
                "screenshot": "text-preview.png",
            }
        finally:
            browser.close()


def run_checks(evidence_directory: Path) -> dict[str, object]:
    with tempfile.TemporaryDirectory(prefix="lanparcel-text-file-preview-") as temp_root:
        workspace_directory = Path(temp_root)
        share_directory = workspace_directory / "share"
        share_directory.mkdir()
        for filename, content in FIXTURES.items():
            (share_directory / filename).write_bytes(content)

        binary_path = workspace_directory / "lanparcel"
        build_server(binary_path)
        server, owner_url = start_server(binary_path, share_directory)
        try:
            return run_browser_checks(owner_url, evidence_directory, share_directory)
        finally:
            stop_server(server)


def main() -> int:
    import argparse

    parser = argparse.ArgumentParser(
        description="验证文本文件预览、二进制文件行为、原文件下载与公开 ZIP。"
    )
    parser.add_argument(
        "--evidence-dir",
        type=Path,
        default=EVIDENCE_DIRECTORY,
        help="保存下载产物、脱敏运行记录和截图的目录（默认写入系统临时目录）",
    )
    arguments = parser.parse_args()
    evidence_directory = arguments.evidence_dir
    evidence_directory.mkdir(parents=True, exist_ok=True)

    try:
        result = run_checks(evidence_directory)
        run_record: dict[str, object] = {"exitCode": 0, "status": "passed", **result}
        exit_code = 0
    except Exception as error:
        run_record = {
            "exitCode": 1,
            "status": "failed",
            "failureType": type(error).__name__,
            "failureMessage": redact_message(str(error))[:2000],
        }
        exit_code = 1
        print(f"文本文件预览冒烟验证失败（{type(error).__name__}）：{run_record['failureMessage']}")

    (evidence_directory / "run.json").write_text(
        json.dumps(run_record, ensure_ascii=False, indent=2) + "\n",
        encoding="utf-8",
    )
    print(
        f"文本文件预览冒烟验证{'通过' if exit_code == 0 else '失败'}；"
        "运行记录和下载产物已保存。"
    )
    return exit_code


if __name__ == "__main__":
    raise SystemExit(main())
