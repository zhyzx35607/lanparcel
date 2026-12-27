from __future__ import annotations

import hashlib
import json
import os
import re
import sys
from pathlib import Path
from urllib.parse import urlsplit

try:
    from playwright.sync_api import Error as PlaywrightError
    from playwright.sync_api import sync_playwright
except ModuleNotFoundError:
    print("缺少 Playwright Python 包，请运行：python3 -m pip install 'playwright==1.65.2'")
    raise SystemExit(2)


class SmokeError(RuntimeError):
    pass


def redact(value: str) -> str:
    return re.sub(r"([?&]token=)[^&#\s]+", r"\1[已隐藏]", value)


def check(condition: bool, message: str) -> None:
    if not condition:
        raise SmokeError(message)


def run() -> None:
    access_url = os.environ["LANPARCEL_SMOKE_ACCESS_URL"]
    evidence_dir = Path(os.environ["LANPARCEL_SMOKE_EVIDENCE_DIR"])
    fixture_path = Path(os.environ["LANPARCEL_SMOKE_FIXTURE"])
    head = os.environ["LANPARCEL_SMOKE_HEAD"]
    expected_bytes = fixture_path.read_bytes()
    filename = fixture_path.name
    console_errors: list[str] = []
    page_errors: list[str] = []
    server_errors: list[str] = []
    screenshot_paths: list[str] = []
    page = None

    with sync_playwright() as playwright:
        browser_options: dict[str, object] = {"headless": True}
        executable_path = os.environ.get("PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH")
        if executable_path:
            browser_options["executable_path"] = executable_path
        try:
            browser = playwright.chromium.launch(**browser_options)
        except PlaywrightError as error:
            raise SmokeError(
                "无法启动 Chromium；请安装 Chromium，或设置 PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH "
                "指向现有浏览器。不会跳过浏览器验证。详情：" + redact(str(error))
            ) from error

        try:
            context = browser.new_context(accept_downloads=True)
            page = context.new_page()
            page.on("pageerror", lambda error: page_errors.append(redact(str(error))))

            def record_console(message: object) -> None:
                if message.type == "error":
                    console_errors.append(redact(message.text))

            def record_response(response: object) -> None:
                if response.status >= 500:
                    server_errors.append(f"HTTP {response.status} {redact(response.url)}")

            page.on("console", record_console)
            context.on("response", record_response)
            workbench_response = page.goto(access_url, wait_until="networkidle")
            check(
                workbench_response is not None and workbench_response.status == 200,
                "工作台没有返回 HTTP 200",
            )
            check(page.locator("#file-input").count() == 1, "未加载内嵌工作台上传界面")

            page.locator("#file-input").set_input_files(str(fixture_path))
            file_row = page.locator("#file-rows tr").filter(
                has=page.get_by_role("button", name=filename, exact=True)
            )
            file_row.wait_for(state="visible", timeout=15000)
            share_input = page.locator(".share-result-card .share-link-input").last
            share_input.wait_for(state="visible", timeout=15000)
            share_url = share_input.input_value()
            check(bool(share_url), "上传后没有生成文件接收地址")
            check("token=" not in share_url, "公开分享地址意外包含工作台口令")
            check(urlsplit(share_url).netloc == urlsplit(access_url).netloc, "分享地址未指向隔离启动的服务")
            workbench_screenshot = evidence_dir / "workbench.png"
            page.screenshot(path=str(workbench_screenshot), full_page=True)
            screenshot_paths.append(str(workbench_screenshot))

            response = page.goto(share_url, wait_until="networkidle")
            check(response is not None and response.status == 200, "分享取件页没有返回 HTTP 200")
            file_names = page.locator("#public-share-files .public-share-file-info strong").all_inner_texts()
            check(file_names == [filename], f"分享页文件名不符：{file_names}")
            share_screenshot = evidence_dir / "share-page.png"
            page.screenshot(path=str(share_screenshot), full_page=True)
            screenshot_paths.append(str(share_screenshot))

            with page.expect_download() as download_event:
                page.get_by_role("link", name=f"下载 {filename}", exact=True).click()
            download = download_event.value
            check(download.suggested_filename == filename, f"下载文件名不符：{download.suggested_filename}")
            downloaded_path = evidence_dir / "downloaded-file.bin"
            download.save_as(str(downloaded_path))
            actual_bytes = downloaded_path.read_bytes()
            check(actual_bytes == expected_bytes, "下载字节与浏览器上传的原文件不一致")
            check(not console_errors, f"浏览器 console.error：{console_errors}")
            check(not page_errors, f"浏览器 pageerror：{page_errors}")
            check(not server_errors, f"服务返回 HTTP 5xx：{server_errors}")

            summary = {
                "head": head,
                "binaryStartedOutsideSourceTree": True,
                "workingDirectoryName": "独立 空目录",
                "embeddedWorkbenchHTTP": workbench_response.status,
                "createdShare": True,
                "openedSharePage": True,
                "downloadFilename": download.suggested_filename,
                "downloadBytes": len(actual_bytes),
                "downloadSha256": hashlib.sha256(actual_bytes).hexdigest(),
                "byteIdenticalToUploadedSource": True,
                "consoleErrors": console_errors,
                "pageErrors": page_errors,
                "http5xx": server_errors,
                "screenshots": [Path(item).name for item in screenshot_paths],
            }
            (evidence_dir / "summary.json").write_text(
                json.dumps(summary, ensure_ascii=False, indent=2) + "\n", encoding="utf-8"
            )
            print("真实浏览器完成：上传并创建分享、打开取件页、按原文件名下载且字节一致。")
            print(json.dumps(summary, ensure_ascii=False, indent=2))
        except BaseException:
            if page is not None:
                try:
                    failure_screenshot = evidence_dir / "browser-failure.png"
                    page.screenshot(path=str(failure_screenshot), full_page=True)
                    screenshot_paths.append(str(failure_screenshot))
                except Exception:
                    pass
            raise
        finally:
            browser.close()


try:
    run()
except SmokeError as error:
    print(f"真实浏览器检查失败：{redact(str(error))}", file=sys.stderr)
    raise SystemExit(1)
except Exception as error:
    print(f"真实浏览器检查异常：{redact(str(error))}", file=sys.stderr)
    raise SystemExit(1)
