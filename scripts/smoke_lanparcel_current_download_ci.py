#!/usr/bin/env python3
"""Verify current public-share downloads using the real server and browser."""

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
from urllib.error import HTTPError, URLError
from urllib.parse import parse_qs, urlsplit, urlunsplit
from urllib.request import Request, urlopen

from playwright.sync_api import sync_playwright


REPOSITORY_ROOT = Path(__file__).resolve().parent.parent
STARTUP_TIMEOUT_SECONDS = 15
REQUEST_TIMEOUT_SECONDS = 15
ACCESS_URL_PATTERN = re.compile(
    r"访问地址：(http://127\.0\.0\.1:\d+/\?token=[^\s]+)"
)
FIXTURES = {
    "项目甲/单文件/会议记录.txt": "单文件下载内容：中文标题与标点。\n".encode("utf-8"),
    "项目乙/批量/原始数据.bin": b"selected binary data\x00\xff\x10\n",
    "项目乙/批量/说明.txt": "批量 ZIP 内的中文说明。\n".encode("utf-8"),
}
SINGLE_FILE = "项目甲/单文件/会议记录.txt"
ZIP_FILES = tuple(path for path in FIXTURES if path != SINGLE_FILE)
ARCHIVE_NAME = "多选文件-下载验证.zip"


class SmokeCheckError(RuntimeError):
    pass


def check(condition: bool, message: str) -> None:
    if not condition:
        raise SmokeCheckError(message)


def write_fixtures(share_directory: Path) -> None:
    for relative_path, content in FIXTURES.items():
        file_path = share_directory / relative_path
        file_path.parent.mkdir(parents=True, exist_ok=True)
        file_path.write_bytes(content)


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
        details = ((result.stdout or "") + (result.stderr or "")).strip()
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
        details = "".join(output).strip()
        raise SmokeCheckError(f"server failed to start:\n{details}")
    except BaseException:
        stop_server(process)
        raise


def create_share_link(server_url: str) -> tuple[str, int]:
    parsed_server_url = urlsplit(server_url)
    base_url = urlunsplit(
        (parsed_server_url.scheme, parsed_server_url.netloc, "", "", "")
    )
    tokens = parse_qs(parsed_server_url.query).get("token", [])
    check(bool(tokens), "server startup URL omitted its access token")
    request = Request(
        f"{base_url}/api/share-links",
        data=json.dumps({"paths": list(FIXTURES)}, ensure_ascii=False).encode("utf-8"),
        headers={
            "Content-Type": "application/json",
            "X-Lanparcel-Token": tokens[0],
        },
        method="POST",
    )
    try:
        with urlopen(request, timeout=REQUEST_TIMEOUT_SECONDS) as response:
            status = response.status
            body = response.read()
    except HTTPError as error:
        details = error.read().decode("utf-8", errors="replace").strip()
        raise SmokeCheckError(
            f"share-link creation returned HTTP {error.code}: {details}"
        ) from error
    except (OSError, URLError) as error:
        raise SmokeCheckError(f"share-link request failed: {error}") from error

    check(status == 201, f"share-link creation returned HTTP {status}")
    try:
        result = json.loads(body)
    except json.JSONDecodeError as error:
        raise SmokeCheckError("share-link creation returned invalid JSON") from error
    share_url = result.get("shareURL")
    check(isinstance(share_url, str) and bool(share_url), "share-link response omitted shareURL")
    return share_url, status


def verify_zip(archive_path: Path) -> None:
    with zipfile.ZipFile(archive_path) as archive:
        actual_names = archive.namelist()
        check(
            len(actual_names) == len(set(actual_names)),
            "downloaded ZIP contains duplicate entries",
        )
        check(
            set(actual_names) == set(ZIP_FILES),
            f"ZIP entries differ from the selected files: {actual_names}",
        )
        for relative_path in ZIP_FILES:
            actual_bytes = archive.read(relative_path)
            check(
                actual_bytes == FIXTURES[relative_path],
                f"ZIP content differs from its source fixture: {relative_path}",
            )


def run_browser_checks(temporary_directory: Path) -> dict[str, object]:
    share_directory = temporary_directory / "share"
    share_directory.mkdir()
    write_fixtures(share_directory)
    binary_path = temporary_directory / "lanparcel"
    build_server(binary_path)
    server, server_url = start_server(binary_path, share_directory)
    try:
        share_url, share_status = create_share_link(server_url)
        with sync_playwright() as playwright:
            browser_options: dict[str, object] = {"headless": True}
            executable_path = os.environ.get("PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH")
            if executable_path:
                browser_options["executable_path"] = executable_path
            context = playwright.chromium.launch_persistent_context(
                user_data_dir=str(temporary_directory / "p"),
                **browser_options,
                accept_downloads=True,
            )
            try:
                page = context.new_page()
                console_errors: list[str] = []
                page_errors: list[str] = []
                server_errors: list[int] = []
                page.on(
                    "console",
                    lambda message: console_errors.append(message.text)
                    if message.type == "error"
                    else None,
                )
                page.on("pageerror", lambda error: page_errors.append(str(error)))
                page.on(
                    "response",
                    lambda response: server_errors.append(response.status)
                    if response.status >= 500
                    else None,
                )
                page.goto(share_url, wait_until="networkidle")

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

                direct_link = page.get_by_role("link", name=f"下载 {SINGLE_FILE}")
                with page.expect_download() as direct_download_event:
                    direct_link.click()
                direct_download = direct_download_event.value
                expected_name = PurePosixPath(SINGLE_FILE).name
                check(
                    direct_download.suggested_filename == expected_name,
                    f"single-file name differs: {direct_download.suggested_filename}",
                )
                direct_path = temporary_directory / "single-download"
                direct_download.save_as(direct_path)
                check(direct_download.failure() is None, "single-file download failed")
                check(
                    direct_path.read_bytes() == FIXTURES[SINGLE_FILE],
                    "single-file download bytes differ from the source fixture",
                )

                download_button = page.locator("#download-share-queue")
                for relative_path in ZIP_FILES:
                    index = list(FIXTURES).index(relative_path)
                    page.locator(f'[data-share-file-index="{index}"]').check()
                check(not download_button.is_disabled(), "download button stayed disabled for selected files")
                archive_name_input = page.locator("#share-archive-name")
                check(archive_name_input.is_visible(), "archive-name input did not show for multiple files")
                archive_name_input.fill(ARCHIVE_NAME)
                with page.expect_download() as archive_download_event:
                    download_button.click()
                archive_download = archive_download_event.value
                check(
                    archive_download.suggested_filename == ARCHIVE_NAME,
                    f"ZIP filename differs: {archive_download.suggested_filename}",
                )
                archive_path = temporary_directory / "selected-download.zip"
                archive_download.save_as(archive_path)
                check(archive_download.failure() is None, "ZIP download failed")
                verify_zip(archive_path)
                check(
                    not console_errors,
                    f"browser console reported {len(console_errors)} errors",
                )
                check(not page_errors, f"browser raised {len(page_errors)} page errors")
                check(
                    not server_errors,
                    f"browser received {len(server_errors)} HTTP 5xx responses",
                )
                return {
                    "share_creation_http_status": share_status,
                    "single_file": {
                        "name": PurePosixPath(SINGLE_FILE).name,
                        "bytes": len(FIXTURES[SINGLE_FILE]),
                        "sha256": hashlib.sha256(FIXTURES[SINGLE_FILE]).hexdigest(),
                        "content_verified": True,
                    },
                    "zip": {
                        "name": ARCHIVE_NAME,
                        "entries": [
                            {
                                "name": relative_path,
                                "bytes": len(FIXTURES[relative_path]),
                                "sha256": hashlib.sha256(
                                    FIXTURES[relative_path]
                                ).hexdigest(),
                            }
                            for relative_path in ZIP_FILES
                        ],
                        "content_verified": True,
                    },
                    "browser": {
                        "engine": "Chromium",
                        "console_errors": len(console_errors),
                        "page_errors": len(page_errors),
                        "http_5xx_responses": len(server_errors),
                    },
                }
            finally:
                context.close()
    finally:
        stop_server(server)


def main() -> int:
    try:
        with tempfile.TemporaryDirectory(prefix="lp-") as directory:
            evidence = run_browser_checks(Path(directory))
        print(json.dumps(evidence, ensure_ascii=False, sort_keys=True))
        return 0
    except Exception as error:
        print(str(error), file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
