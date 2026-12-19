#!/usr/bin/env python3
"""验证分享页文本预览和原始文件下载。"""

from __future__ import annotations

import hashlib
import json
import os
import queue
import re
import shutil
import subprocess
import tempfile
import threading
import time
from pathlib import Path
from urllib.parse import urlsplit

from playwright.sync_api import sync_playwright


REPOSITORY_ROOT = Path(__file__).resolve().parent.parent
DEFAULT_EVIDENCE_DIRECTORY = REPOSITORY_ROOT / "docs/verification/text-preview"
STARTUP_TIMEOUT_SECONDS = 15
PREVIEW_LIMIT_BYTES = 256 * 1024
ACCESS_URL_PATTERN = re.compile(
    r"访问地址：(http://127\.0\.0\.1:\d+/?\?token=[^\s]+)"
)
TOKEN_PATTERN = re.compile(r"([?&]token=)[^\s&#]+", re.IGNORECASE)
SHARE_PATH_PATTERN = re.compile(r"(/(?:s|api/public-share|api/share)/)[^/?#\s]+")

SMALL_NAME = "格式保留.txt"
MARKDOWN_NAME = "原文标记.md"
LARGE_NAME = "大文件.txt"
HTML_NAME = "标记内容.json"
SMALL_CONTENT = (
    "标题：文本预览验证\n"
    "  两个空格开头\n"
    "\t制表符开头\n"
    "保留空行\n"
    "\n"
    "末尾换行\n"
).encode("utf-8")
LARGE_PREFIX = "文件开头：预览应只显示前缀\n".encode("utf-8")
LARGE_CONTENT = LARGE_PREFIX + b"0123456789abcdef\n" * (
    (PREVIEW_LIMIT_BYTES + 64) // len(b"0123456789abcdef\n") + 1
)
MARKDOWN_CONTENT = "# 中文标题\n\n  - 保留缩进\n  - 保留换行\n".encode("utf-8")
HTML_CONTENT = (
    '<div class="sample">文字保持原样</div>\n'
    "<script>not-run()</script>\n"
).encode("utf-8")
FIXTURES = {
    SMALL_NAME: SMALL_CONTENT,
    MARKDOWN_NAME: MARKDOWN_CONTENT,
    LARGE_NAME: LARGE_CONTENT,
    HTML_NAME: HTML_CONTENT,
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


def wait_for_text(page: object, selector: str, expected: str) -> None:
    page.wait_for_function(
        "([selector, expected]) => document.querySelector(selector)?.textContent === expected",
        arg=[selector, expected],
        timeout=10_000,
    )


def public_share_row(page: object, filename: str) -> object:
    rows = page.locator("#public-share-files .public-share-file")
    for index in range(rows.count()):
        row = rows.nth(index)
        name = row.locator(".public-share-file-info strong").inner_text().strip()
        if name == filename:
            return row
    raise SmokeCheckError("分享文件列表中缺少测试文件")


def read_download_bytes(page: object, filename: str) -> bytes:
    row = public_share_row(page, filename)
    with page.expect_download() as download_event:
        row.get_by_role("link", name=f"下载 {filename}").click()
    download = download_event.value
    check(download.suggested_filename == filename, "下载文件名发生变化")
    download_path = download.path()
    check(download_path is not None, "下载未完成")
    return Path(download_path).read_bytes()


def run_browser_checks(
    owner_url: str, evidence_directory: Path
) -> dict[str, object]:
    page_errors: list[str] = []
    console_errors: list[str] = []
    http_5xx_responses: list[int] = []
    preview_responses: list[dict[str, object]] = []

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
                    lambda message: console_errors.append(redact_message(message.text))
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
            owner_page.locator("#file-rows input[data-path]").first.wait_for(
                state="visible"
            )
            file_checkboxes = owner_page.locator("#file-rows input[data-path]")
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
            check(
                urlsplit(share_url).path.startswith("/s/"),
                "工作台未能创建公开分享链接",
            )

            visitor_page = context.new_page()
            capture_page(visitor_page)
            visitor_page.goto(share_url, wait_until="networkidle")
            rows = visitor_page.locator("#public-share-files .public-share-file")
            rows.first.wait_for(state="visible")
            check(rows.count() == len(FIXTURES), "public share file list is incomplete")

            def capture_preview_response(response: object) -> None:
                if "/preview/" not in urlsplit(response.url).path:
                    return
                headers = response.headers
                preview_responses.append(
                    {
                        "status": response.status,
                        "truncatedHeader": headers.get("x-preview-truncated", ""),
                    }
                )

            visitor_page.on("response", capture_preview_response)

            small_row = public_share_row(visitor_page, SMALL_NAME)
            small_button = small_row.get_by_role("button", name=f"预览 {SMALL_NAME}")
            small_panel = small_row.locator(".public-share-text-file-preview")
            small_status = small_row.locator(".public-share-text-file-preview-status")
            small_content = small_row.locator(".public-share-text-file-preview-content")
            preview_count = len(preview_responses)
            small_button.click()
            wait_for_text(visitor_page, f"#{small_panel.get_attribute('id')} .public-share-text-file-preview-status", "预览已加载。")
            check(small_panel.is_visible(), "small text preview did not open")
            check(small_content.text_content() == SMALL_CONTENT.decode("utf-8"), "small text preview changed whitespace or newlines")
            check(small_button.get_attribute("aria-expanded") == "true", "preview button did not expose its open state")
            check(
                len(preview_responses) == preview_count + 1
                and preview_responses[-1]["status"] == 200
                and preview_responses[-1]["truncatedHeader"] == "",
                "small text preview response headers were unexpected",
            )
            screenshot_path = evidence_directory / "text-preview.png"
            small_panel.screenshot(path=screenshot_path)

            small_row.get_by_role(
                "button", name=f"关闭 {SMALL_NAME} 的文本预览"
            ).click()
            check(small_panel.is_hidden(), "close preview did not hide the panel")
            check(small_button.get_attribute("aria-expanded") == "false", "closing preview did not reset its button")
            small_button.click()
            wait_for_text(visitor_page, f"#{small_panel.get_attribute('id')} .public-share-text-file-preview-status", "预览已加载。")
            check(small_content.text_content() == SMALL_CONTENT.decode("utf-8"), "reopened preview content changed")

            html_row = public_share_row(visitor_page, HTML_NAME)
            html_button = html_row.get_by_role("button", name=f"预览 {HTML_NAME}")
            html_panel = html_row.locator(".public-share-text-file-preview")
            html_button.click()
            wait_for_text(visitor_page, f"#{html_panel.get_attribute('id')} .public-share-text-file-preview-status", "预览已加载。")
            html_content = html_row.locator(".public-share-text-file-preview-content")
            check(html_content.text_content() == HTML_CONTENT.decode("utf-8"), "literal HTML text changed")
            check(html_content.locator("*").count() == 0, "literal HTML was parsed as markup")
            check(small_panel.is_hidden(), "opening another preview left two panels active")
            check(small_button.get_attribute("aria-expanded") == "false", "previous preview button remained expanded")

            markdown_row = public_share_row(visitor_page, MARKDOWN_NAME)
            markdown_button = markdown_row.get_by_role("button", name=f"预览 {MARKDOWN_NAME}")
            markdown_panel = markdown_row.locator(".public-share-text-file-preview")
            markdown_button.click()
            wait_for_text(visitor_page, f"#{markdown_panel.get_attribute('id')} .public-share-text-file-preview-status", "预览已加载。")
            markdown_content = markdown_row.locator(".public-share-text-file-preview-content")
            check(markdown_content.text_content() == MARKDOWN_CONTENT.decode("utf-8"), "Markdown 原文、缩进或换行发生变化")
            check(html_panel.is_hidden(), "切换 Markdown 预览后仍有多个预览面板打开")

            large_row = public_share_row(visitor_page, LARGE_NAME)
            large_button = large_row.get_by_role("button", name=f"预览 {LARGE_NAME}")
            large_panel = large_row.locator(".public-share-text-file-preview")
            large_status = large_row.locator(".public-share-text-file-preview-status")
            large_content = large_row.locator(".public-share-text-file-preview-content")
            large_preview_expected = LARGE_CONTENT[:PREVIEW_LIMIT_BYTES].decode("utf-8")
            preview_count = len(preview_responses)
            large_button.click()
            wait_for_text(
                visitor_page,
                f"#{large_panel.get_attribute('id')} .public-share-text-file-preview-status",
                "仅显示文件开头部分，预览内容已截断。",
            )
            check(large_panel.is_visible(), "large text preview did not open")
            check(large_content.text_content() == large_preview_expected, "large preview did not match the exact source prefix")
            check(len(LARGE_CONTENT) > PREVIEW_LIMIT_BYTES, "large fixture is not larger than the preview limit")
            check(
                len(preview_responses) == preview_count + 1
                and preview_responses[-1]["status"] == 200
                and preview_responses[-1]["truncatedHeader"].lower() == "true",
                "large text preview response did not signal truncation",
            )
            check(html_panel.is_hidden(), "opening the large preview left multiple panels active")
            check(html_button.get_attribute("aria-expanded") == "false", "previous preview button remained expanded")

            download_hashes: dict[str, str] = {}
            for filename, original_bytes in FIXTURES.items():
                downloaded_bytes = read_download_bytes(visitor_page, filename)
                check(downloaded_bytes == original_bytes, "download bytes differ from the source file")
                download_hashes[filename] = hashlib.sha256(downloaded_bytes).hexdigest()

            check(not page_errors, "browser page errors occurred")
            check(not console_errors, "browser console errors occurred")
            check(not http_5xx_responses, "HTTP 5xx responses occurred")
            return {
                "checks": {
                    "shareCreatedThroughOwnerUI": True,
                    "smallTextExact": True,
                    "markdownTextExact": True,
                    "smallPreviewCloseAndReopen": True,
                    "literalHTMLRenderedAsText": True,
                    "onlyOnePreviewPanelActive": True,
                    "largePreviewTruncated": {
                        "limitBytes": PREVIEW_LIMIT_BYTES,
                        "sourceBytes": len(LARGE_CONTENT),
                        "previewBytes": len(large_preview_expected.encode("utf-8")),
                        "prefixMatchesSource": True,
                        "responseHeader": "true",
                    },
                    "sourceDownloadsByteIdentical": True,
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
                    filename: {"bytes": len(FIXTURES[filename]), "sha256": digest}
                    for filename, digest in download_hashes.items()
                },
                "browserPageErrors": page_errors,
                "browserConsoleErrors": console_errors,
                "http5xxResponses": http_5xx_responses,
                "previewResponses": preview_responses,
                "screenshot": "text-preview.png",
            }
        finally:
            browser.close()


def run_checks(evidence_directory: Path) -> dict[str, object]:
    with tempfile.TemporaryDirectory(prefix="lanparcel-text-preview-") as temp_root:
        workspace_directory = Path(temp_root)
        share_directory = workspace_directory / "share"
        share_directory.mkdir()
        for filename, content in FIXTURES.items():
            (share_directory / filename).write_bytes(content)

        binary_path = workspace_directory / "lanparcel"
        build_server(binary_path)
        server, owner_url = start_server(binary_path, share_directory)
        try:
            return run_browser_checks(owner_url, evidence_directory)
        finally:
            stop_server(server)


def main() -> int:
    import argparse

    parser = argparse.ArgumentParser(
        description="构建并启动正式程序，通过真实浏览器验证分享页文本预览与下载。"
    )
    parser.add_argument(
        "--evidence-dir",
        type=Path,
        default=DEFAULT_EVIDENCE_DIRECTORY,
        help="保存脱敏运行记录和页面截图的目录（默认写入仓库验收目录）",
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
        print(f"文本预览冒烟验证失败（{type(error).__name__}）：{run_record['failureMessage']}")

    (evidence_directory / "run.json").write_text(
        json.dumps(run_record, ensure_ascii=False, indent=2) + "\n",
        encoding="utf-8",
    )
    print(f"文本预览冒烟验证{ '通过' if exit_code == 0 else '失败' }；运行记录和截图已保存。")
    return exit_code


if __name__ == "__main__":
    raise SystemExit(main())
