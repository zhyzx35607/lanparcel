#!/usr/bin/env python3
"""Exercise public-share queue downloads in a real browser."""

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
from pathlib import Path
from pathlib import PurePosixPath
from urllib.error import HTTPError, URLError
from urllib.parse import urlsplit, urlunsplit
from urllib.request import Request, urlopen

from playwright.sync_api import sync_playwright


REPOSITORY_ROOT = Path(__file__).resolve().parent.parent
STARTUP_TIMEOUT_SECONDS = 15
REQUEST_TIMEOUT_SECONDS = 15
ACCESS_URL_PATTERN = re.compile(
    r"访问地址：(http://127\.0\.0\.1:\d+/\?token=[^\s]+)"
)
TOKEN_PATTERN = re.compile(r"([?&]token=)[^\s&#]+", re.IGNORECASE)
ACCESS_CODE_PATTERN = re.compile(r"(访问口令：)[^\s]+")
SHARE_PATH_PATTERN = re.compile(r"(/(?:s|api/public-share)/)[^/?#\s]+")
FIXTURES = {
    "项目甲/资料/说明.txt": "项目甲选中的中文说明文件。\n".encode(),
    "项目乙/资料/说明.txt": b"project B selected binary\x00\xff\x10\n",
    "项目甲/资料/不应下载.bin": b"unselected sibling bytes\x00\xff",
    "未选中目录/机密.txt": "此未选中文件不应进入队列压缩包。\n".encode(),
}
SELECTED_PATHS = ("项目甲/资料/说明.txt", "项目乙/资料/说明.txt")


class SmokeCheckError(RuntimeError):
    pass


def redact(value: str) -> str:
    value = TOKEN_PATTERN.sub(r"\1[redacted]", value)
    value = ACCESS_CODE_PATTERN.sub(r"\1[redacted]", value)
    return SHARE_PATH_PATTERN.sub(r"\1[redacted]", value)


def check(condition: bool, message: str) -> None:
    if not condition:
        raise SmokeCheckError(message)


def write_fixtures(share_directory: Path) -> None:
    for relative_path, content in FIXTURES.items():
        file_path = share_directory / relative_path
        file_path.parent.mkdir(parents=True, exist_ok=True)
        file_path.write_bytes(content)


def snapshot_sources(share_directory: Path) -> dict[str, str]:
    return {
        relative_path: hashlib.sha256((share_directory / relative_path).read_bytes()).hexdigest()
        for relative_path in FIXTURES
    }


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
    if result.returncode:
        details = redact((result.stdout or "") + (result.stderr or "")).strip()
        raise SmokeCheckError(f"Go build failed:\n{details}")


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
        raise SmokeCheckError(f"could not start server: {error}") from error

    lines: queue.Queue[str | None] = queue.Queue()
    output: list[str] = []

    def read_output() -> None:
        assert process.stdout is not None
        for line in process.stdout:
            output.append(line)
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
        details = redact("".join(output)).strip()
        raise SmokeCheckError(f"server failed to start:\n{details}")
    except BaseException:
        stop_server(process)
        raise


def create_share_link(server_url: str, share_paths: tuple[str, ...]) -> str:
    parsed_server_url = urlsplit(server_url)
    base_url = urlunsplit(
        (parsed_server_url.scheme, parsed_server_url.netloc, "", "", "")
    )
    request = Request(
        f"{base_url}/api/share-links",
        data=json.dumps({"paths": list(share_paths)}).encode("utf-8"),
        headers={
            "Content-Type": "application/json",
            "X-Lanparcel-Token": parsed_server_url.query.removeprefix("token="),
        },
        method="POST",
    )
    try:
        with urlopen(request, timeout=REQUEST_TIMEOUT_SECONDS) as response:
            status = response.status
            body = response.read()
    except HTTPError as error:
        body = error.read()
        raise SmokeCheckError(
            redact(
                f"share-link creation returned HTTP {error.code}: "
                f"{body.decode('utf-8', errors='replace').strip()}"
            )
        ) from error
    except (OSError, URLError) as error:
        raise SmokeCheckError(f"share-link request failed: {redact(str(error))}") from error

    check(status == 201, f"share-link creation returned HTTP {status}")
    try:
        result = json.loads(body)
    except json.JSONDecodeError as error:
        raise SmokeCheckError("share-link creation returned invalid JSON") from error
    share_url = result.get("shareURL")
    check(isinstance(share_url, str) and bool(share_url), "share-link response omitted shareURL")
    return share_url


def verify_archive(
    archive_path: Path, expected_paths: tuple[str, ...] = SELECTED_PATHS
) -> dict[str, object]:
    expected_names = set(expected_paths)
    with zipfile.ZipFile(archive_path) as archive:
        actual_names = archive.namelist()
        check(
            len(actual_names) == len(set(actual_names)),
            "downloaded ZIP contains duplicate entries",
        )
        check(
            set(actual_names) == expected_names,
            f"ZIP entries differ from the selected files: {actual_names}",
        )
        contents: dict[str, dict[str, object]] = {}
        for relative_path in expected_paths:
            actual = archive.read(relative_path)
            expected = FIXTURES[relative_path]
            check(actual == expected, f"ZIP content differs byte-for-byte: {relative_path}")
            actual_hash = hashlib.sha256(actual).hexdigest()
            contents[relative_path] = {
                "bytes": len(actual),
                "byteIdenticalToSource": True,
                "sha256": actual_hash,
            }
    return {"entries": sorted(actual_names), "contents": contents}


def run_browser_checks(
    share_directory: Path, binary_path: Path, artifacts_directory: Path
) -> dict[str, object]:
    write_fixtures(share_directory)
    source_hashes_before = snapshot_sources(share_directory)
    build_server(binary_path)
    server, server_url = start_server(binary_path, share_directory)
    try:
        share_url = create_share_link(server_url, tuple(FIXTURES))
        with sync_playwright() as playwright:
            browser_options: dict[str, object] = {"headless": True}
            executable_path = os.environ.get("PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH")
            if executable_path:
                browser_options["executable_path"] = executable_path
            browser = playwright.chromium.launch(**browser_options)
            try:
                context = browser.new_context(accept_downloads=True)
                page = context.new_page()
                page_errors: list[str] = []
                console_errors: list[str] = []
                server_errors: list[str] = []
                unauthorized_responses: list[str] = []
                page.on("pageerror", lambda error: page_errors.append(redact(str(error))))

                def record_console_error(message: object) -> None:
                    if message.type != "error":
                        return
                    location = message.location
                    source = location.get("url", "")
                    detail = f"{message.text} ({source})" if source else message.text
                    console_errors.append(redact(detail))

                page.on("console", record_console_error)
                def record_response(response: object) -> None:
                    if response.status >= 500:
                        server_errors.append(
                            f"HTTP {response.status} {redact(response.url)}"
                        )
                    elif response.status == 401:
                        unauthorized_responses.append(
                            f"{response.request.method} {redact(response.url)}"
                        )

                context.on("response", record_response)

                page.goto(share_url, wait_until="networkidle")
                page.add_style_tag(
                    content=(
                        "#public-share-url, #public-share-qr-link, #download-qr "
                        "{ visibility: hidden !important; } "
                        "#print-card-panel { display: none !important; }"
                    )
                )
                file_rows = page.locator("#public-share-files .public-share-file")
                file_rows.first.wait_for(state="visible")
                check(
                    file_rows.count() == len(FIXTURES),
                    f"public share page showed {file_rows.count()} files, expected {len(FIXTURES)}",
                )
                displayed_names = page.locator(
                    "#public-share-files .public-share-file-info strong"
                ).all_inner_texts()
                check(
                    displayed_names == list(FIXTURES),
                    f"public share file names differ: {displayed_names}",
                )

                empty_prompt = page.locator("#share-queue-empty")
                empty_prompt.wait_for(state="visible")
                empty_text = empty_prompt.inner_text().strip()
                check(bool(empty_text), "empty queue prompt did not contain explanatory text")
                download_button = page.locator("#download-share-queue")
                check(download_button.is_disabled(), "download button should disable for an empty queue")
                queue_summary = page.locator("#share-queue-summary")
                check(queue_summary.inner_text() == "0 个文件 · 0 B", "empty queue count and size differ")

                single_fixture_path = SELECTED_PATHS[0]
                direct_download_link = page.get_by_role(
                    "link", name=f"下载 {single_fixture_path}"
                )
                with page.expect_download() as direct_download_event:
                    direct_download_link.click()
                direct_download = direct_download_event.value
                expected_single_name = PurePosixPath(single_fixture_path).name
                check(
                    direct_download.suggested_filename == expected_single_name,
                    f"original single-file name differs: {direct_download.suggested_filename}",
                )
                direct_download_path = artifacts_directory / "original-single-file-download"
                direct_download.save_as(direct_download_path)
                direct_bytes = direct_download_path.read_bytes()
                check(
                    direct_bytes == FIXTURES[single_fixture_path],
                    "original single-file download bytes differ from the source fixture",
                )
                direct_hash = hashlib.sha256(direct_bytes).hexdigest()
                page.screenshot(
                    path=str(artifacts_directory / "empty-queue.png"), full_page=True
                )

                first_index = list(FIXTURES).index(SELECTED_PATHS[0])
                first_checkbox = page.locator(
                    f'[data-share-file-index="{first_index}"]'
                )
                first_checkbox.check()
                check(not download_button.is_disabled(), "download button should enable for one file")
                with page.expect_download() as single_download_event:
                    download_button.click()
                single_download = single_download_event.value
                check(
                    single_download.suggested_filename == expected_single_name,
                    f"queued single-file name differs: {single_download.suggested_filename}",
                )
                single_download_path = artifacts_directory / "queued-single-file-download"
                single_download.save_as(single_download_path)
                single_bytes = single_download_path.read_bytes()
                check(
                    single_bytes == FIXTURES[single_fixture_path],
                    "queued single-file download bytes differ from the source fixture",
                )
                single_hash = hashlib.sha256(single_bytes).hexdigest()
                page.wait_for_function(
                    "document.querySelector('#share-queue-status')?.textContent === '已开始下载'"
                )
                single_summary = f"1 个文件 · {len(FIXTURES[single_fixture_path])} B"
                check(
                    queue_summary.inner_text() == single_summary,
                    f"single-file queue count or size differs: {queue_summary.inner_text()}",
                )

                select_all = page.locator("#share-select-all")
                select_all.check()
                all_files_size = sum(len(content) for content in FIXTURES.values())
                all_files_summary = f"{len(FIXTURES)} 个文件 · {all_files_size} B"
                check(
                    queue_summary.inner_text() == all_files_summary,
                    f"select-all queue count or size differs: {queue_summary.inner_text()}",
                )
                check(
                    page.locator("#public-share-files input[data-share-file-index]:checked").count()
                    == len(FIXTURES),
                    "select-all did not check every shared file",
                )
                select_all_screenshot = artifacts_directory / "select-all-queue.png"
                page.screenshot(path=str(select_all_screenshot), full_page=True)

                page.locator("#clear-share-queue").click()
                empty_prompt.wait_for(state="visible")
                check(download_button.is_disabled(), "download button should disable after clearing the queue")
                check(not select_all.is_checked(), "cleared queue should uncheck select-all")
                check(queue_summary.inner_text() == "0 个文件 · 0 B", "cleared queue count or size differs")
                cleared_summary = queue_summary.inner_text()
                selected_indices = [list(FIXTURES).index(path) for path in SELECTED_PATHS]
                for index in selected_indices:
                    page.locator(f'[data-share-file-index="{index}"]').check()
                check(not download_button.is_disabled(), "download button should enable for multiple files")
                selected_size = sum(len(FIXTURES[path]) for path in SELECTED_PATHS)
                selected_summary = f"{len(SELECTED_PATHS)} 个文件 · {selected_size} B"
                check(
                    queue_summary.inner_text() == selected_summary,
                    f"selected queue count or size differs: {queue_summary.inner_text()}",
                )
                archive_name = "公开分享-选中文件.zip"
                archive_name_input = page.locator("#share-archive-name")
                check(archive_name_input.is_visible(), "archive-name input should show for multiple files")
                archive_name_input.fill(archive_name)
                with page.expect_download() as archive_download_event:
                    download_button.click()
                archive_download = archive_download_event.value
                check(
                    archive_download.suggested_filename == archive_name,
                    f"ZIP filename differs: {archive_download.suggested_filename}",
                )
                archive_path = artifacts_directory / "selected-public-files.zip"
                archive_download.save_as(archive_path)
                page.wait_for_function(
                    "document.querySelector('#share-queue-status')?.textContent === '压缩包已生成并开始下载'"
                )
                archive_result = verify_archive(archive_path)
                page.screenshot(
                    path=str(artifacts_directory / "selected-queue.png"), full_page=True
                )

                all_download_link = page.locator("#download-all")
                check(all_download_link.is_visible(), "original all-files ZIP link should remain visible")
                with page.expect_download() as all_download_event:
                    all_download_link.click()
                all_download = all_download_event.value
                check(
                    all_download.suggested_filename.lower().endswith(".zip"),
                    f"original all-files ZIP filename is invalid: {all_download.suggested_filename}",
                )
                all_archive_path = artifacts_directory / "original-all-files.zip"
                all_download.save_as(all_archive_path)
                all_archive_result = verify_archive(all_archive_path, tuple(FIXTURES))
                page.screenshot(
                    path=str(artifacts_directory / "all-files-zip.png"), full_page=True
                )

                source_hashes_after = snapshot_sources(share_directory)
                check(
                    source_hashes_after == source_hashes_before,
                    "source files changed during browser downloads",
                )

                missing_path = share_directory / SELECTED_PATHS[1]
                missing_path.unlink()
                console_errors_before_missing_file = len(console_errors)
                with page.expect_response(
                    lambda response: response.request.method == "POST"
                    and "/api/public-share/" in response.url
                    and response.url.endswith("/zip")
                    and response.status == 404
                ) as missing_file_response_event:
                    download_button.click()
                missing_file_response = missing_file_response_event.value
                queue_status = page.locator("#share-queue-status")
                page.wait_for_function(
                    "document.querySelector('#share-queue-status')?.classList.contains('is-error')"
                )
                missing_file_message = queue_status.inner_text().strip()
                check(
                    missing_file_response.status == 404
                    and "404" in missing_file_message,
                    "a selected file disappearing should return HTTP 404 and show a queue error",
                )
                missing_file_console_errors = console_errors[console_errors_before_missing_file:]
                expected_404_console_error = (
                    "Failed to load resource: the server responded with a status of 404 (Not Found)"
                )
                expected_404_console_suffix = "/api/public-share/[redacted]/zip)"
                check(
                    len(missing_file_console_errors) <= 1
                    and all(
                        error.startswith(expected_404_console_error + " (http://127.0.0.1:")
                        and error.endswith(expected_404_console_suffix)
                        for error in missing_file_console_errors
                    ),
                    "unexpected browser console errors while handling the selected-file HTTP 404: "
                    + "; ".join(missing_file_console_errors),
                )
                page.screenshot(
                    path=str(artifacts_directory / "selected-missing-file-error.png"),
                    full_page=True,
                )

                reported_console_errors = console_errors[:console_errors_before_missing_file]
                reported_console_errors.extend(
                    error
                    for error in missing_file_console_errors
                    if not (
                        error.startswith(expected_404_console_error + " (http://127.0.0.1:")
                        and error.endswith(expected_404_console_suffix)
                    )
                )
                check(not page_errors, f"browser page errors: {'; '.join(page_errors)}")
                check(
                    not unauthorized_responses,
                    f"unexpected HTTP 401 responses: {'; '.join(unauthorized_responses)}",
                )
                check(
                    not reported_console_errors,
                    f"browser console errors: {'; '.join(reported_console_errors)}",
                )
                check(not server_errors, f"HTTP 5xx responses: {'; '.join(server_errors)}")
                return {
                    "fixtureFiles": list(FIXTURES),
                    "emptyQueue": {"prompt": empty_text, "downloadDisabled": True},
                    "selectedQueueSummary": selected_summary,
                    "selectAllQueueSummary": all_files_summary,
                    "clearedQueueSummary": cleared_summary,
                    "originalSingleFileDownload": {
                        "filename": direct_download.suggested_filename,
                        "bytes": len(direct_bytes),
                        "byteIdenticalToSource": True,
                        "sha256": direct_hash,
                    },
                    "queuedSingleFileDownload": {
                        "filename": single_download.suggested_filename,
                        "bytes": len(single_bytes),
                        "byteIdenticalToSource": True,
                        "sha256": single_hash,
                    },
                    "selectedFiles": list(SELECTED_PATHS),
                    "sourceFilesUnchanged": True,
                    "sourceSha256": source_hashes_after,
                    "archiveFilename": archive_download.suggested_filename,
                    "archive": archive_result,
                    "originalAllFilesArchiveFilename": all_download.suggested_filename,
                    "originalAllFilesArchive": all_archive_result,
                    "missingSelectedFile": {
                        "httpStatus": missing_file_response.status,
                        "queueError": missing_file_message,
                    },
                    "browserPageErrors": page_errors,
                    "browserConsoleErrors": reported_console_errors,
                    "expectedMissingFileConsoleErrors": missing_file_console_errors,
                    "http5xxResponses": server_errors,
                    "screenshots": [
                        str(artifacts_directory / "empty-queue.png"),
                        str(artifacts_directory / "selected-queue.png"),
                        str(select_all_screenshot),
                        str(artifacts_directory / "all-files-zip.png"),
                        str(artifacts_directory / "selected-missing-file-error.png"),
                    ],
                }
            finally:
                browser.close()
    finally:
        stop_server(server)


def main() -> int:
    artifacts_directory = Path(
        tempfile.mkdtemp(prefix="lanparcel-selected-files-zip-", dir=tempfile.gettempdir())
    )
    try:
        share_directory = artifacts_directory / "share"
        share_directory.mkdir()
        result = run_browser_checks(
            share_directory,
            artifacts_directory / "lanparcel",
            artifacts_directory,
        )
        result["artifactsDirectory"] = str(artifacts_directory)
        evidence_path = artifacts_directory / "evidence.json"
        evidence_path.write_text(
            json.dumps(result, ensure_ascii=False, indent=2) + "\n", encoding="utf-8"
        )
        result["evidence"] = str(evidence_path)
        print(json.dumps(result, ensure_ascii=False, indent=2))
        return 0
    except Exception as error:
        message = redact(str(error))
        (artifacts_directory / "failure.txt").write_text(message + "\n", encoding="utf-8")
        print(message, file=sys.stderr)
        print(f"Artifacts: {artifacts_directory}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
