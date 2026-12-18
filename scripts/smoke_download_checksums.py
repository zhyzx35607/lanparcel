#!/usr/bin/env python3
"""Exercise checksum manifests for selected public-share downloads."""

from __future__ import annotations

import argparse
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
from datetime import datetime, timedelta, timezone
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
    r"访问地址：(http://127\.0\.0\.1:\d+/\?token=[^\s]+)"
)
TOKEN_PATTERN = re.compile(r"([?&]token=)[^\s&#]+", re.IGNORECASE)
ACCESS_CODE_PATTERN = re.compile(r"(访问口令：)[^\s]+")
SHARE_PATH_PATTERN = re.compile(r"(/(?:s|api/public-share)/)[^/?#\s]+")
FIXTURES = {
    "资料 目录/公开文档-甲.txt": "第一份校验文件，包含中文和空格。\n".encode(),
    "嵌套资料/混合 文件.bin": b"binary checksum fixture\x00\xff\x10\n",
    "不应下载.txt": "此文件不应进入清单或 ZIP。\n".encode(),
}
SELECTED_PATHS = tuple(FIXTURES)[:2]


class SmokeCheckError(RuntimeError):
    """Raised when an end-to-end smoke check fails."""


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


def create_share_link(
    server_url: str,
    share_paths: tuple[str, ...],
    *,
    expires_at: datetime | None = None,
) -> dict[str, str]:
    parsed_server_url = urlsplit(server_url)
    base_url = urlunsplit(
        (parsed_server_url.scheme, parsed_server_url.netloc, "", "", "")
    )
    query = parse_qs(parsed_server_url.query)
    token = query.get("token", [""])[0]
    check(bool(token), "server startup URL omitted its access token")
    payload: dict[str, object] = {"paths": list(share_paths)}
    if expires_at is not None:
        payload["shareExpiresIn"] = "custom"
        payload["shareExpiresAt"] = expires_at.isoformat().replace("+00:00", "Z")
    status, _, body = http_request(
        f"{base_url}/api/share-links",
        method="POST",
        headers={
            "Content-Type": "application/json",
            "X-Lanparcel-Token": token,
        },
        body=json.dumps(payload, ensure_ascii=False).encode("utf-8"),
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


def parse_manifest(manifest: str, expected_paths: tuple[str, ...]) -> dict[str, str]:
    entries: dict[str, str] = {}
    for line in manifest.splitlines():
        check(len(line) >= 67, "checksum manifest contains a malformed line")
        digest, separator, relative_path = line[:64], line[64:66], line[66:]
        check(
            re.fullmatch(r"[0-9a-f]{64}", digest) is not None,
            "checksum manifest contains an invalid SHA-256 digest",
        )
        check(separator in {"  ", " *"}, "checksum manifest has an invalid separator")
        check(bool(relative_path), "checksum manifest contains an empty filename")
        check(relative_path not in entries, "checksum manifest contains duplicate filenames")
        entries[relative_path] = digest
    check(
        set(entries) == set(expected_paths),
        f"manifest paths differ from the selected files: {sorted(entries)}",
    )
    return entries


def response_filename(headers: Message) -> str | None:
    disposition = Message()
    disposition["Content-Disposition"] = headers.get("Content-Disposition", "")
    return disposition.get_filename()


def verify_archive(archive_path: Path) -> dict[str, object]:
    with zipfile.ZipFile(archive_path) as archive:
        actual_names = archive.namelist()
        check(
            len(actual_names) == len(set(actual_names)),
            "selected ZIP contains duplicate entries",
        )
        check(
            set(actual_names) == set(SELECTED_PATHS),
            f"ZIP paths differ from the selected files: {actual_names}",
        )
        hashes: dict[str, str] = {}
        for relative_path in SELECTED_PATHS:
            content = archive.read(relative_path)
            check(content == FIXTURES[relative_path], f"ZIP content differs: {relative_path}")
            hashes[relative_path] = hashlib.sha256(content).hexdigest()
    return {"entries": sorted(actual_names), "sha256": hashes}


def download_originals(
    base_url: str, share_id: str, downloads_directory: Path
) -> dict[str, dict[str, object]]:
    records: dict[str, dict[str, object]] = {}
    for index, relative_path in enumerate(FIXTURES):
        if relative_path not in SELECTED_PATHS:
            continue
        status, headers, content = http_request(
            f"{base_url}/api/public-share/{share_id}/download/{index}"
        )
        check(status == 200, f"original file download returned HTTP {status}")
        expected_basename = Path(relative_path).name
        actual_basename = response_filename(headers)
        check(
            actual_basename == expected_basename,
            f"download basename differs: {actual_basename!r}",
        )
        check(content == FIXTURES[relative_path], f"download content differs: {relative_path}")
        destination = downloads_directory / relative_path
        destination.parent.mkdir(parents=True, exist_ok=True)
        destination.write_bytes(content)
        records[relative_path] = {
            "httpStatus": status,
            "downloadFilename": actual_basename,
            "bytes": len(content),
            "sha256": hashlib.sha256(content).hexdigest(),
        }
    return records


def run_sha256sum(downloads_directory: Path) -> subprocess.CompletedProcess[str]:
    environment = os.environ.copy()
    environment["LC_ALL"] = "C.UTF-8"
    return subprocess.run(
        ["sha256sum", "-c", "SHA256SUMS"],
        cwd=downloads_directory,
        capture_output=True,
        text=True,
        encoding="utf-8",
        errors="replace",
        env=environment,
        check=False,
    )


def verify_expired_checksums(
    base_url: str, share_directory: Path, server_url: str
) -> int:
    expires_at = datetime.now(timezone.utc) + timedelta(seconds=3)
    share = create_share_link(server_url, tuple(FIXTURES), expires_at=expires_at)
    delay = (expires_at - datetime.now(timezone.utc)).total_seconds() + 0.25
    if delay > 0:
        time.sleep(delay)
    status, _, _ = http_request(
        f"{base_url}/api/public-share/{share['id']}/checksums",
        method="POST",
        headers={"Content-Type": "application/json"},
        body=json.dumps({"indices": [0, 1]}).encode(),
    )
    check(status == 410, f"expired checksum request returned HTTP {status}, expected 410")
    return status


def run_browser_checks(
    share_url: str, artifacts_directory: Path
) -> dict[str, object]:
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
            checksum_statuses: list[int] = []
            page.on("pageerror", lambda error: page_errors.append(redact(str(error))))
            page.on(
                "console",
                lambda message: console_errors.append(redact(message.text))
                if message.type == "error"
                else None,
            )
            page.on(
                "response",
                lambda response: server_errors.append(
                    f"HTTP {response.status} {redact(response.url)}"
                )
                if response.status >= 500
                else None,
            )
            page.on(
                "response",
                lambda response: checksum_statuses.append(response.status)
                if response.url.endswith("/checksums")
                else None,
            )

            page.goto(share_url, wait_until="networkidle")
            file_rows = page.locator("#public-share-files .public-share-file")
            file_rows.first.wait_for(state="visible")
            check(
                file_rows.count() == len(FIXTURES),
                f"public share page showed {file_rows.count()} files, expected {len(FIXTURES)}",
            )
            checksum_button = page.locator("#download-share-checksums")
            download_button = page.locator("#download-share-queue")
            check(checksum_button.is_disabled(), "checksum button should disable for an empty queue")
            page.locator("#share-download-queue").screenshot(
                path=str(artifacts_directory / "empty-queue.png")
            )

            for index, relative_path in enumerate(FIXTURES):
                if relative_path in SELECTED_PATHS:
                    page.locator(f'[data-share-file-index="{index}"]').check()
            check(not checksum_button.is_disabled(), "checksum button should enable for selected files")
            check(not download_button.is_disabled(), "download button should enable for selected files")
            check(
                page.locator("#share-checksum-selection-hint").inner_text()
                == f"校验清单将包含当前选中的 {len(SELECTED_PATHS)} 个文件。",
                "checksum selection hint did not describe the selected subset",
            )

            with page.expect_download() as checksum_download_event:
                checksum_button.click()
            checksum_download = checksum_download_event.value
            check(
                checksum_download.suggested_filename == "SHA256SUMS",
                f"checksum filename differs: {checksum_download.suggested_filename}",
            )
            manifest_path = artifacts_directory / "SHA256SUMS"
            checksum_download.save_as(manifest_path)
            manifest = manifest_path.read_text(encoding="utf-8")
            manifest_entries = parse_manifest(manifest, SELECTED_PATHS)
            for relative_path in SELECTED_PATHS:
                expected_digest = hashlib.sha256(FIXTURES[relative_path]).hexdigest()
                check(
                    manifest_entries[relative_path] == expected_digest,
                    f"manifest hash differs from the source: {relative_path}",
                )
            page.wait_for_function(
                "document.querySelector('#share-queue-status')?.textContent === 'SHA256SUMS 校验清单已下载。'"
            )

            archive_name = "校验文件-选中文件.zip"
            page.locator("#share-archive-name").fill(archive_name)
            with page.expect_download() as archive_download_event:
                download_button.click()
            archive_download = archive_download_event.value
            check(
                archive_download.suggested_filename == archive_name,
                f"ZIP filename differs: {archive_download.suggested_filename}",
            )
            archive_path = artifacts_directory / "selected-files.zip"
            archive_download.save_as(archive_path)
            page.wait_for_function(
                "document.querySelector('#share-queue-status')?.textContent === '压缩包已生成并开始下载'"
            )
            archive_result = verify_archive(archive_path)
            page.locator("#share-download-queue").screenshot(
                path=str(artifacts_directory / "selected-queue.png")
            )
            check(not page_errors, f"browser page errors: {'; '.join(page_errors)}")
            check(not console_errors, f"browser console errors: {'; '.join(console_errors)}")
            check(not server_errors, f"HTTP 5xx responses: {'; '.join(server_errors)}")
            check(checksum_statuses == [200], f"checksum API statuses differ: {checksum_statuses}")
            return {
                "fixtureFiles": list(FIXTURES),
                "selectedFiles": list(SELECTED_PATHS),
                "checksumFilename": checksum_download.suggested_filename,
                "manifestSHA256": manifest_entries,
                "archiveFilename": archive_download.suggested_filename,
                "archive": archive_result,
                "checksumAPIStatuses": checksum_statuses,
                "browserPageErrors": page_errors,
                "browserConsoleErrors": console_errors,
                "http5xxResponses": server_errors,
                "screenshots": [
                    str(artifacts_directory / "empty-queue.png"),
                    str(artifacts_directory / "selected-queue.png"),
                ],
            }
        finally:
            browser.close()


def run_checks(artifacts_directory: Path) -> dict[str, object]:
    share_directory = artifacts_directory / "share"
    share_directory.mkdir()
    write_fixtures(share_directory)
    binary_path = artifacts_directory / "lanparcel"
    build_server(binary_path)
    server, server_url = start_server(binary_path, share_directory)
    try:
        share = create_share_link(server_url, tuple(FIXTURES))
        browser_result = run_browser_checks(share["url"], artifacts_directory)

        downloads_directory = artifacts_directory / "downloaded-files"
        downloads_directory.mkdir()
        shutil.copyfile(artifacts_directory / "SHA256SUMS", downloads_directory / "SHA256SUMS")
        parsed_server_url = urlsplit(server_url)
        base_url = urlunsplit(
            (parsed_server_url.scheme, parsed_server_url.netloc, "", "", "")
        )
        download_records = download_originals(
            base_url, share["id"], downloads_directory
        )
        successful_check = run_sha256sum(downloads_directory)
        check(
            successful_check.returncode == 0,
            "sha256sum -c failed for original downloads: "
            + redact(successful_check.stdout + successful_check.stderr).strip(),
        )
        check(
            successful_check.stdout.count("OK") == len(SELECTED_PATHS),
            "sha256sum -c did not report every selected file as OK",
        )

        tampered_path = downloads_directory / SELECTED_PATHS[0]
        tampered_content = tampered_path.read_bytes()
        tampered_path.write_bytes(bytes([tampered_content[0] ^ 1]) + tampered_content[1:])
        failed_check = run_sha256sum(downloads_directory)
        check(failed_check.returncode != 0, "sha256sum -c unexpectedly passed after a file was changed")
        check(
            "FAILED" in failed_check.stdout,
            "sha256sum -c did not identify the altered file as FAILED",
        )

        expired_status = verify_expired_checksums(base_url, share_directory, server_url)
        return {
            "selectedFiles": list(SELECTED_PATHS),
            "originalDownloads": download_records,
            "sha256sumCheck": {
                "exitCode": successful_check.returncode,
                "output": successful_check.stdout.strip(),
            },
            "tamperCheck": {
                "exitCode": failed_check.returncode,
                "output": failed_check.stdout.strip(),
            },
            "expiredChecksumHTTPStatus": expired_status,
            "browser": browser_result,
        }
    finally:
        stop_server(server)


def public_evidence(result: dict[str, object]) -> dict[str, object]:
    browser = result["browser"]
    assert isinstance(browser, dict)
    return {
        "command": "python scripts/smoke_download_checksums.py --evidence-dir docs/verification/download-checksums",
        "selectedFiles": result["selectedFiles"],
        "browser": {
            "checksumFilename": browser["checksumFilename"],
            "checksumAPIStatuses": browser["checksumAPIStatuses"],
            "browserPageErrors": browser["browserPageErrors"],
            "browserConsoleErrors": browser["browserConsoleErrors"],
            "http5xxResponses": browser["http5xxResponses"],
            "screenshots": ["empty-queue.png", "selected-queue.png"],
        },
        "originalDownloads": result["originalDownloads"],
        "checksumCommand": "sha256sum -c SHA256SUMS",
        "sha256sumCheck": result["sha256sumCheck"],
        "tamperCheck": result["tamperCheck"],
        "expiredChecksumHTTPStatus": result["expiredChecksumHTTPStatus"],
    }


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="真实验证分享页 SHA-256 校验清单下载")
    parser.add_argument(
        "--evidence-dir",
        type=Path,
        help="将脱敏验证记录和局部浏览器截图保存到指定目录",
    )
    arguments = parser.parse_args(argv)
    if shutil.which("sha256sum") is None:
        print("sha256sum is required but was not found on PATH", file=sys.stderr)
        return 1
    artifacts_directory = Path(
        tempfile.mkdtemp(prefix="lanparcel-download-checksums-", dir=tempfile.gettempdir())
    )
    try:
        result = run_checks(artifacts_directory)
        result["artifactsDirectory"] = str(artifacts_directory)
        evidence_path = artifacts_directory / "evidence.json"
        evidence_path.write_text(
            json.dumps(result, ensure_ascii=False, indent=2) + "\n", encoding="utf-8"
        )
        result["evidence"] = str(evidence_path)
        if arguments.evidence_dir:
            arguments.evidence_dir.mkdir(parents=True, exist_ok=True)
            browser_result = result["browser"]
            assert isinstance(browser_result, dict)
            for screenshot in browser_result["screenshots"]:
                source = Path(str(screenshot))
                shutil.copyfile(source, arguments.evidence_dir / source.name)
            public_path = arguments.evidence_dir / "evidence.json"
            public_path.write_text(
                json.dumps(public_evidence(result), ensure_ascii=False, indent=2) + "\n",
                encoding="utf-8",
            )
            result["publicEvidence"] = str(public_path)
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
