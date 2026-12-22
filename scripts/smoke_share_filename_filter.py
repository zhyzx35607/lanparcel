#!/usr/bin/env python3
"""Exercise public-share filename filtering and filtered downloads."""

from __future__ import annotations

import hashlib
import json
import os
import queue
import re
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import zipfile
from email.message import Message
from pathlib import Path
from urllib.error import HTTPError, URLError
from urllib.parse import parse_qs, urlsplit, urlunsplit
from urllib.request import Request, urlopen

from playwright.sync_api import sync_playwright


REPOSITORY_ROOT = Path(__file__).resolve().parent.parent
STARTUP_TIMEOUT_SECONDS = 15
REQUEST_TIMEOUT_SECONDS = 15
ACCESS_URL_PATTERN = re.compile(
    r"访问地址：(http://127\.0\.0\.1:\d+/?\?token=[^\s]+)"
)
TOKEN_PATTERN = re.compile(r"([?&]token=)[^\s&#]+", re.IGNORECASE)
ACCESS_CODE_PATTERN = re.compile(r"(访问口令：)[^\s]+")
SHARE_PATH_PATTERN = re.compile(r"(/(?:s|api/public-share|api/share)/)[^/?#\s]+")
FIXTURES = {
    "旅行 照片-北京.md": "旅行照片筛选与下载验证。\n".encode(),
    "Project Notes.TXT": "Case-insensitive extension match.\n".encode(),
    "预算 表.csv": "项目,预算\n分享页,100\n".encode(),
    "归档 说明.bin": b"unselected binary fixture\x00\xff\n",
}


class SmokeCheckError(RuntimeError):
    """Raised when an end-to-end smoke check fails."""


def redact(value: str) -> str:
    value = TOKEN_PATTERN.sub(r"\1[redacted]", value)
    value = ACCESS_CODE_PATTERN.sub(r"\1[redacted]", value)
    return SHARE_PATH_PATTERN.sub(r"\1[redacted]", value)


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
            f"request failed for {method} {redact(url)}: {redact(str(error))}"
        ) from error


def create_share_link(server_url: str) -> dict[str, str]:
    parsed_server_url = urlsplit(server_url)
    base_url = urlunsplit(
        (parsed_server_url.scheme, parsed_server_url.netloc, "", "", "")
    )
    token = parse_qs(parsed_server_url.query).get("token", [""])[0]
    check(bool(token), "server startup URL omitted its access token")
    status, _, body = http_request(
        f"{base_url}/api/share-links",
        method="POST",
        headers={
            "Content-Type": "application/json",
            "X-Lanparcel-Token": token,
        },
        body=json.dumps({"paths": list(FIXTURES)}, ensure_ascii=False).encode("utf-8"),
    )
    if status != 201:
        details = redact(body.decode("utf-8", errors="replace")).strip()
        suffix = f": {details}" if details else ""
        raise SmokeCheckError(f"share-link creation returned HTTP {status}{suffix}")
    try:
        result = json.loads(body)
    except json.JSONDecodeError as error:
        raise SmokeCheckError("share-link creation returned invalid JSON") from error
    share_id = result.get("shareID") or result.get("shareId")
    share_url = result.get("shareURL") or result.get("shortURL")
    check(isinstance(share_id, str) and bool(share_id), "share-link response omitted shareID")
    check(isinstance(share_url, str) and bool(share_url), "share-link response omitted shareURL")
    return {"id": share_id, "url": share_url, "baseURL": base_url}


def parse_manifest(manifest: str) -> dict[str, str]:
    entries: dict[str, str] = {}
    for line in manifest.splitlines():
        check(len(line) >= 67, "checksum manifest contains a malformed line")
        digest, separator, filename = line[:64], line[64:66], line[66:]
        check(
            re.fullmatch(r"[0-9a-f]{64}", digest) is not None,
            "checksum manifest contains an invalid SHA-256 digest",
        )
        check(separator in {"  ", " *"}, "checksum manifest has an invalid separator")
        check(bool(filename), "checksum manifest contains an empty filename")
        check(filename not in entries, "checksum manifest contains duplicate filenames")
        entries[filename] = digest
    return entries


def verify_archive(archive_path: Path, expected_paths: list[str]) -> dict[str, str]:
    with zipfile.ZipFile(archive_path) as archive:
        actual_paths = archive.namelist()
        check(
            len(actual_paths) == len(set(actual_paths)),
            "downloaded ZIP contains duplicate entries",
        )
        check(
            set(actual_paths) == set(expected_paths),
            f"ZIP file set differs from the selected files: {actual_paths}",
        )
        hashes: dict[str, str] = {}
        for relative_path in expected_paths:
            content = archive.read(relative_path)
            check(
                content == FIXTURES[relative_path],
                f"downloaded ZIP content differs: {relative_path}",
            )
            hashes[relative_path] = hashlib.sha256(content).hexdigest()
    return hashes


def row_names(rows: object) -> list[str]:
    return [
        name.strip()
        for name in rows.locator(".public-share-file-info strong").all_inner_texts()
    ]


def run_browser_checks(share_url: str, evidence_directory: Path) -> dict[str, object]:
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
            request_results: list[dict[str, object]] = []
            page.on("pageerror", lambda error: page_errors.append(redact(str(error))))
            page.on(
                "console",
                lambda message: console_errors.append(redact(message.text))
                if message.type == "error"
                else None,
            )
            page.on(
                "response",
                lambda response: request_results.append(
                    {
                        "method": response.request.method,
                        "status": response.status,
                        "path": redact(urlsplit(response.url).path),
                    }
                ),
            )
            page.on(
                "response",
                lambda response: server_errors.append(
                    f"HTTP {response.status} {redact(response.url)}"
                )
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
            filter_input = page.locator("#share-file-filter")
            filter_summary = page.locator("#share-file-filter-summary")

            filter_input.fill("照片")
            check(
                row_names(file_rows) == ["旅行 照片-北京.md"],
                f"Chinese filename filter returned unexpected files: {row_names(file_rows)}",
            )
            check(
                filter_summary.inner_text() == "匹配 1 / 4 个文件 · 已选 0 个（其中 0 个被筛选隐藏）",
                f"Chinese filter summary is incorrect: {filter_summary.inner_text()}",
            )

            filter_input.fill(" 旅 行 照 片 ")
            check(
                row_names(file_rows) == ["旅行 照片-北京.md"],
                "filename filter should ignore whitespace in the query and filename",
            )

            filter_input.fill("没有这个文件")
            check(file_rows.count() == 0, "a non-matching query should hide every file")
            check(
                page.locator("#public-share-files .public-share-empty").inner_text()
                == "没有匹配的文件。",
                "no-match state should explain that no files matched",
            )
            check(
                page.locator("#select-share-filtered").is_disabled(),
                "select-current-results should disable when there are no matches",
            )

            filter_input.fill("pRoJeCt")
            english_matches = row_names(file_rows)
            check(
                english_matches == ["Project Notes.TXT"],
                "case-insensitive English filename filter returned unexpected files: "
                f"{english_matches}",
            )
            select_filtered_button = page.locator("#select-share-filtered")
            check(
                not select_filtered_button.is_disabled(),
                "select-current-results should enable for an unselected match",
            )
            select_filtered_button.click()
            filter_input.fill("预算")
            check(
                row_names(file_rows) == ["预算 表.csv"],
                "Chinese filename filter returned unexpected spaced-name result",
            )
            select_filtered_button.click()
            selected_checkboxes = page.locator(
                '#public-share-files input[data-share-file-index]:checked'
            )
            check(
                selected_checkboxes.count() == 1
                and selected_checkboxes.get_attribute("data-share-file-index") == "2",
                "select-current-results should select only the visible matching file",
            )
            filter_input.fill("归 档")
            check(
                row_names(file_rows) == ["归档 说明.bin"],
                "filter should ignore spaces in a filename containing spaces",
            )
            check(
                not page.locator(
                    '#public-share-files input[data-share-file-index="3"]'
                ).is_checked(),
                "changing the filter should not select an unselected matching file",
            )
            selected_indices = [1, 2]
            expected_selected_paths = ["Project Notes.TXT", "预算 表.csv"]
            queue_rows = page.locator("#share-queue-list .share-queue-item")
            check(queue_rows.count() == 2, "download queue should contain both filtered results")
            check(
                set(queue_rows.locator("strong").all_inner_texts())
                == set(expected_selected_paths),
                "download queue contains unexpected filtered files",
            )
            check(
                filter_summary.inner_text()
                == "匹配 1 / 4 个文件 · 已选 2 个（其中 2 个被筛选隐藏）",
                "filter summary did not update its selected count",
            )
            check(
                not select_filtered_button.is_disabled(),
                "select-current-results should remain enabled for an unselected match",
            )

            page.locator("#clear-share-file-filter").click()
            check(
                file_rows.count() == len(FIXTURES),
                "clearing the filter should restore every shared file",
            )
            for selected_index in selected_indices:
                check(
                    page.locator(
                        f'input[data-share-file-index="{selected_index}"]'
                    ).is_checked(),
                    "clearing the filter should preserve every selected file",
                )
            check(
                queue_rows.count() == 2
                and set(queue_rows.locator("strong").all_inner_texts())
                == set(expected_selected_paths),
                "clearing the filter should preserve the download queue",
            )
            check(
                filter_summary.inner_text()
                == "共 4 个文件 · 已选 2 个（其中 0 个被筛选隐藏）",
                "cleared-filter summary should show all files and the preserved selection",
            )

            (evidence_directory / "screenshots").mkdir(exist_ok=True)
            page.locator("#share-file-filter-controls").screenshot(
                path=evidence_directory / "screenshots" / "filter-controls.png"
            )
            page.locator("#public-share-files").screenshot(
                path=evidence_directory / "screenshots" / "file-list.png"
            )
            page.locator("#share-download-queue").screenshot(
                path=evidence_directory / "screenshots" / "selected-download-queue.png"
            )

            downloads_directory = evidence_directory / "downloads"
            downloads_directory.mkdir(exist_ok=True)
            page.locator("#share-archive-name").fill("筛选结果验证")
            with page.expect_download() as archive_download_event:
                page.locator("#download-share-queue").click()
            archive_download = archive_download_event.value
            check(
                archive_download.suggested_filename == "筛选结果验证.zip",
                f"ZIP filename differs: {archive_download.suggested_filename}",
            )
            archive_path = downloads_directory / archive_download.suggested_filename
            archive_download.save_as(archive_path)
            archive_hashes = verify_archive(archive_path, expected_selected_paths)

            with page.expect_download() as checksum_download_event:
                page.locator("#download-share-checksums").click()
            checksum_download = checksum_download_event.value
            check(
                checksum_download.suggested_filename == "SHA256SUMS",
                f"checksum filename differs: {checksum_download.suggested_filename}",
            )
            manifest_path = downloads_directory / "SHA256SUMS"
            checksum_download.save_as(manifest_path)
            manifest_entries = parse_manifest(manifest_path.read_text(encoding="utf-8"))
            check(
                manifest_entries == archive_hashes,
                f"manifest differs from the selected ZIP contents: {manifest_entries}",
            )
            zip_responses = [
                result
                for result in request_results
                if result["method"] == "POST" and str(result["path"]).endswith("/zip")
            ]
            checksum_responses = [
                result
                for result in request_results
                if result["method"] == "POST"
                and str(result["path"]).endswith("/checksums")
            ]
            check(
                zip_responses and zip_responses[-1]["status"] == 200,
                f"selected-file ZIP request did not succeed: {zip_responses}",
            )
            check(
                checksum_responses and checksum_responses[-1]["status"] == 200,
                f"selected-file checksum request did not succeed: {checksum_responses}",
            )
            check(
                not page_errors,
                f"browser page errors: {'; '.join(page_errors)}",
            )
            check(not console_errors, f"browser console errors: {'; '.join(console_errors)}")
            check(not server_errors, f"HTTP 5xx responses: {'; '.join(server_errors)}")
            return {
                "fixtureFiles": list(FIXTURES),
                "filterChecks": [
                    {"query": "照片", "matches": ["旅行 照片-北京.md"]},
                    {"query": " 旅 行 照 片 ", "matches": ["旅行 照片-北京.md"]},
                    {"query": "没有这个文件", "matches": []},
                    {"query": "pRoJeCt", "matches": ["Project Notes.TXT"]},
                    {"query": "预算", "matches": ["预算 表.csv"]},
                    {"query": "归 档", "matches": ["归档 说明.bin"]},
                ],
                "selectedFiles": [
                    {"name": path, "index": index}
                    for path, index in zip(expected_selected_paths, selected_indices)
                ],
                "clearedFilterPreservedSelection": True,
                "downloads": {
                    "zip": {
                        "path": f"downloads/{archive_path.name}",
                        "bytes": archive_path.stat().st_size,
                        "sha256": hashlib.sha256(archive_path.read_bytes()).hexdigest(),
                        "entries": sorted(archive_hashes),
                        "entrySha256": archive_hashes,
                    },
                    "checksumManifest": {
                        "path": "downloads/SHA256SUMS",
                        "entries": manifest_entries,
                    },
                },
                "browserPageErrors": page_errors,
                "browserConsoleErrors": console_errors,
                "http5xxResponses": server_errors,
                "requests": request_results,
            }
        finally:
            browser.close()


def run_checks(artifacts_directory: Path) -> dict[str, object]:
    workspace_directory = artifacts_directory / "workspace"
    workspace_directory.mkdir()
    share_directory = workspace_directory / "share"
    share_directory.mkdir()
    for relative_path, content in FIXTURES.items():
        file_path = share_directory / relative_path
        file_path.parent.mkdir(parents=True, exist_ok=True)
        file_path.write_bytes(content)

    binary_path = workspace_directory / "lanparcel"
    try:
        build_server(binary_path)
        server, server_url = start_server(binary_path, share_directory)
        try:
            share = create_share_link(server_url)
            browser_result = run_browser_checks(share["url"], artifacts_directory)
            return {"browser": browser_result}
        finally:
            stop_server(server)
    finally:
        shutil.rmtree(workspace_directory)


def main() -> int:
    import argparse

    parser = argparse.ArgumentParser(
        description="真实构建并启动服务，验证分享页文件名筛选与下载。"
    )
    parser.add_argument(
        "--evidence-dir",
        type=Path,
        help="保存截图、下载文件和脱敏验证记录的目录；默认使用系统临时目录",
    )
    arguments = parser.parse_args()
    evidence_directory = arguments.evidence_dir
    if evidence_directory is None:
        evidence_directory = Path(
            tempfile.mkdtemp(prefix="lanparcel-share-filter-")
        )
    else:
        evidence_directory.mkdir(parents=True, exist_ok=True)
    try:
        result = run_checks(evidence_directory)
        evidence_path = evidence_directory / "evidence.json"
        evidence_path.write_text(
            json.dumps(result, ensure_ascii=False, indent=2) + "\n",
            encoding="utf-8",
        )
        print(f"证据目录：{evidence_directory}")
        print(json.dumps(result, ensure_ascii=False, indent=2))
        return 0
    except Exception as error:
        print(redact(str(error)), file=sys.stderr)
        print(f"部分证据目录：{evidence_directory}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
