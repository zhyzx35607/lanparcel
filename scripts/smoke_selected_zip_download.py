#!/usr/bin/env python3
"""Exercise selected-file ZIP downloads and single-file downloads in a browser."""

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
from pathlib import Path, PurePosixPath

from playwright.sync_api import sync_playwright


REPOSITORY_ROOT = Path(__file__).resolve().parent.parent
TOKEN_PATTERN = re.compile(r"([?&]token=)[^\s&#]+", re.IGNORECASE)
ACCESS_CODE_PATTERN = re.compile(r"(访问口令：)[^\s]+")
FIXTURES = {
    "根目录保留.txt": "保留的根目录文件。\n".encode(),
    "项目资料/2026/需求说明.txt": "选中的嵌套项目说明。\n".encode(),
    "项目资料/2026/不应打包.bin": b"unselected sibling\x00\xff",
    "仅未选目录/私密资料.md": "此文件不应进入压缩包。\n".encode(),
}
SELECTED_PATHS = ("根目录保留.txt", "项目资料/2026/需求说明.txt")


def redact(value: str) -> str:
    value = TOKEN_PATTERN.sub(r"\1[redacted]", value)
    return ACCESS_CODE_PATTERN.sub(r"\1[redacted]", value)


def write_fixtures(share_directory: Path) -> None:
    for relative_path, content in FIXTURES.items():
        file_path = share_directory / relative_path
        file_path.parent.mkdir(parents=True, exist_ok=True)
        file_path.write_bytes(content)


def start_server(binary_path: Path, share_directory: Path) -> tuple[subprocess.Popen[str], str]:
    process = subprocess.Popen(
        [str(binary_path), "serve", "--dir", str(share_directory), "--port", "0"],
        cwd=REPOSITORY_ROOT,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
        bufsize=1,
    )
    lines: queue.Queue[str | None] = queue.Queue()
    output: list[str] = []

    def read_output() -> None:
        assert process.stdout is not None
        for line in process.stdout:
            lines.put(line)
        lines.put(None)

    threading.Thread(target=read_output, daemon=True).start()
    deadline = time.monotonic() + 15
    url_pattern = re.compile(r"访问地址：(http://127\.0\.0\.1:\d+/\?token=[^\s]+)")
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
            match = url_pattern.search(line)
            if match:
                return process, match.group(1)
        raise RuntimeError(
            "server failed to start: " + redact("".join(output))
        )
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


def build_server(binary_path: Path) -> None:
    result = subprocess.run(
        ["go", "build", "-o", str(binary_path), "."],
        cwd=REPOSITORY_ROOT,
        capture_output=True,
        text=True,
        check=False,
    )
    if result.returncode:
        details = redact((result.stdout or "") + (result.stderr or ""))
        raise RuntimeError(f"Go build failed:\n{details}")


def verify_archive(archive_path: Path) -> dict[str, object]:
    expected_names = set(SELECTED_PATHS)
    with zipfile.ZipFile(archive_path) as archive:
        actual_names = archive.namelist()
        assert len(actual_names) == len(set(actual_names)), "ZIP contains duplicate entries"
        assert set(actual_names) == expected_names, (
            f"ZIP entries differ from selected files: {actual_names}"
        )

        directories = {
            "/".join(PurePosixPath(name).parts[:index])
            for name in actual_names
            for index in range(1, len(PurePosixPath(name).parts))
        }
        assert directories == {"项目资料", "项目资料/2026"}, (
            f"ZIP relative directories are incorrect: {sorted(directories)}"
        )

        hashes: dict[str, str] = {}
        for relative_path in SELECTED_PATHS:
            actual = archive.read(relative_path)
            expected = FIXTURES[relative_path]
            expected_hash = hashlib.sha256(expected).hexdigest()
            actual_hash = hashlib.sha256(actual).hexdigest()
            assert actual_hash == expected_hash, f"ZIP content hash mismatch: {relative_path}"
            hashes[relative_path] = actual_hash

        return {"entries": sorted(actual_names), "directories": sorted(directories), "sha256": hashes}


def run_browser_checks(share_directory: Path, binary_path: Path, artifacts_directory: Path) -> dict[str, object]:
    write_fixtures(share_directory)
    build_server(binary_path)
    server, server_url = start_server(binary_path, share_directory)
    try:
        with sync_playwright() as playwright:
            browser_options = {"headless": True}
            executable_path = os.environ.get("PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH")
            if executable_path:
                browser_options["executable_path"] = executable_path
            browser = playwright.chromium.launch(**browser_options)
            context = browser.new_context(accept_downloads=True)
            page = context.new_page()
            page_errors: list[str] = []
            page.on("pageerror", lambda error: page_errors.append(redact(str(error))))
            with page.expect_response(
                lambda response: response.url.split("?", 1)[0].endswith("/api/list")
            ) as listing_response:
                page.goto(server_url, wait_until="networkidle")
            assert listing_response.value.status == 200, (
                f"file listing should return HTTP 200, got {listing_response.value.status}"
            )
            page.wait_for_function(
                "document.querySelector('#file-count')?.textContent !== '正在读取文件…'"
            )
            assert page.locator("#load-error").is_hidden(), (
                f"file listing failed: {page.locator('#load-error').inner_text()}"
            )
            root_file = page.locator('#file-rows input[data-path="根目录保留.txt"]')
            assert page.locator("#file-count").inner_text() == "3 个项目", (
                f"unexpected root listing: {page.locator('#file-count').inner_text()}"
            )
            assert root_file.count() == 1, (
                "root file missing after listing completed"
            )
            operation_log = ["Opened the authenticated file browser."]

            download_notice = page.locator("#selection-download-notice")
            assert download_notice.is_visible(), "ZIP download notice should be visible"
            download_notice_text = download_notice.inner_text()
            assert "不继承单文件下载的断点进度" in download_notice_text, (
                "ZIP download notice should explain that single-file resume progress is not reused"
            )
            empty_selection_prompt = page.locator("#selection-empty-hint")
            assert empty_selection_prompt.is_visible(), "empty-selection prompt should be visible initially"

            root_file.check()
            assert download_notice.is_visible(), "ZIP download notice should stay visible after selecting a file"
            assert empty_selection_prompt.is_hidden(), "empty-selection prompt should hide after selecting a file"
            assert page.locator("#zip-hint").is_visible(), "minimum-selection hint should show for one file"
            assert "至少两个文件" in page.locator("#zip-hint").inner_text(), (
                "minimum-selection hint text is incorrect"
            )
            assert page.locator("#download-zip").is_disabled(), "ZIP button should disable for one file"
            operation_log.append("Selected one file; minimum-two-files hint appeared and ZIP stayed disabled.")
            page.screenshot(path=str(artifacts_directory / "minimum-selection-hint.png"), full_page=True)

            page.get_by_role("button", name="项目资料", exact=True).click()
            page.get_by_role("button", name="2026", exact=True).click()
            page.locator('#file-rows input[data-path="项目资料/2026/需求说明.txt"]').check()

            assert page.locator("#selected-count").inner_text() == "2", "selected count is incorrect"
            assert not page.locator("#download-zip").is_disabled(), "ZIP button should enable for two files"
            assert page.locator("#zip-hint").is_hidden(), "minimum-selection hint should hide for two files"
            operation_log.append("Selected a root file and nested file; count and ZIP-enabled state matched.")

            archive_name = "已选项目资料.zip"
            page.locator("#archive-name").fill(archive_name)
            with page.expect_download() as archive_event:
                page.locator("#download-zip").click()
            archive_download = archive_event.value
            assert archive_download.suggested_filename == archive_name, (
                f"unexpected ZIP filename: {archive_download.suggested_filename}"
            )
            archive_path = artifacts_directory / "selected-files.zip"
            archive_download.save_as(archive_path)
            page.wait_for_function(
                "document.querySelector('#archive-progress-label')?.textContent?.includes('已就绪')"
            )
            assert page.locator("#archive-error").is_hidden(), "successful ZIP displayed an error"
            archive_result = verify_archive(archive_path)
            operation_log.append("Downloaded ZIP; verified selected paths, directory prefixes, exclusions, and SHA-256 hashes.")

            page.locator("#clear-selection").click()
            assert download_notice.is_visible(), "ZIP download notice should stay visible after clearing selection"
            assert empty_selection_prompt.is_visible(), "empty-selection prompt should return after clearing selection"
            assert page.locator("#download-zip").is_disabled(), "ZIP button should disable with no selection"
            empty_selection_text = empty_selection_prompt.inner_text().strip()
            assert empty_selection_text, "empty-selection prompt should have explanatory text"
            operation_log.append("Cleared selection; empty-selection prompt returned and ZIP remained unavailable.")

            page.locator("#breadcrumbs button").first.click()
            page.locator('#file-rows input[data-path="根目录保留.txt"]').wait_for()
            page.locator('#file-rows input[data-path="根目录保留.txt"]').check()
            page.get_by_role("button", name="项目资料", exact=True).click()
            page.get_by_role("button", name="2026", exact=True).click()
            page.locator('#file-rows input[data-path="项目资料/2026/需求说明.txt"]').check()
            assert page.locator("#selected-count").inner_text() == "2", (
                "two files must remain selected for the invalid-file check"
            )
            with page.expect_download() as single_event:
                page.locator(
                    '#file-rows tr:has(input[data-path="项目资料/2026/需求说明.txt"]) a.row-download'
                ).click()
            single_download = single_event.value
            assert single_download.suggested_filename == "需求说明.txt", (
                f"unexpected single-file filename: {single_download.suggested_filename}"
            )
            single_path = artifacts_directory / "single-file.txt"
            single_download.save_as(single_path)
            single_content = single_path.read_bytes()
            expected_single = FIXTURES["项目资料/2026/需求说明.txt"]
            assert single_content == expected_single, "single-file download content differs"
            single_hash = hashlib.sha256(single_content).hexdigest()
            assert single_hash == hashlib.sha256(expected_single).hexdigest(), (
                "single-file download hash differs"
            )
            operation_log.append("Downloaded the nested file individually; filename, bytes, and SHA-256 matched.")

            (share_directory / "项目资料/2026/需求说明.txt").unlink()
            with page.expect_response(
                lambda response: response.url.split("?", 1)[0].endswith("/api/zip")
            ) as invalid_archive_response:
                page.locator("#download-zip").click()
            assert invalid_archive_response.value.status == 404, (
                f"missing selected file should return HTTP 404, got {invalid_archive_response.value.status}"
            )
            invalid_file_prompt = page.locator("#archive-error")
            invalid_file_prompt.wait_for(state="visible")
            invalid_file_text = invalid_file_prompt.inner_text().strip()
            assert "所选文件不存在" in invalid_file_text, (
                f"missing selected file prompt is incorrect: {invalid_file_text}"
            )
            operation_log.append("Removed a selected source file; ZIP download showed the missing-file prompt.")

            assert page_errors == [], f"browser page errors: {'; '.join(page_errors)}"
            page.screenshot(path=str(artifacts_directory / "final-browser-state.png"), full_page=True)

            return {
                "selectedFiles": list(SELECTED_PATHS),
                "archive": archive_result,
                "selectionDownloadNotice": {
                    "visible": download_notice.is_visible(),
                    "text": download_notice_text,
                },
                "emptySelectionPrompt": {
                    "visible": empty_selection_prompt.is_visible(),
                    "text": empty_selection_text,
                },
                "minimumSelectionHint": {
                    "text": "请选择至少两个文件",
                    "screenshot": str(artifacts_directory / "minimum-selection-hint.png"),
                },
                "singleFileDownload": {
                    "filename": single_download.suggested_filename,
                    "sha256": single_hash,
                },
                "invalidFilePrompt": invalid_file_text,
                "operationLog": operation_log,
                "screenshots": [str(artifacts_directory / "minimum-selection-hint.png"),
                                str(artifacts_directory / "final-browser-state.png")],
            }
    finally:
        stop_server(server)


def main() -> int:
    try:
        artifacts_directory = Path(tempfile.mkdtemp(prefix="lanparcel-selected-zip-", dir=tempfile.gettempdir()))
        share_directory = artifacts_directory / "share"
        share_directory.mkdir()
        result = run_browser_checks(
            share_directory,
            artifacts_directory / "lanparcel",
            artifacts_directory,
        )
        result["artifactsDirectory"] = str(artifacts_directory)
        evidence_path = artifacts_directory / "evidence.json"
        evidence_path.write_text(json.dumps(result, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
        result["evidence"] = str(evidence_path)
        print(json.dumps(result, ensure_ascii=False, indent=2))
        return 0
    except Exception as error:
        print(redact(str(error)), file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
