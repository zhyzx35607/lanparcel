#!/usr/bin/env python3
"""构建 LanParcel，并冒烟验证手机分享页搜索、下载与授权。"""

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
from email.message import Message
from pathlib import Path
from urllib.error import HTTPError, URLError
from urllib.parse import parse_qs, urljoin, urlsplit, urlunsplit
from urllib.request import Request, urlopen


REPOSITORY_ROOT = Path(__file__).resolve().parent.parent
STARTUP_TIMEOUT_SECONDS = 20
REQUEST_TIMEOUT_SECONDS = 20
MOBILE_VIEWPORT = {"width": 390, "height": 844}
ACCESS_URL_PATTERN = re.compile(
    r"访问地址：(http://127\.0\.0\.1:\d+/?\?token=[^\s]+)"
)
TOKEN_QUERY_PATTERN = re.compile(r"([?&]token=)[^\s&#\"'<>]+", re.IGNORECASE)
BEARER_PATTERN = re.compile(r"(?i)(Bearer\s+)[A-Za-z0-9._~-]+")
OWNER_TOKEN_PATTERN = re.compile(r'(?i)("ownerToken"\s*:\s*")[^"]+(")')
ACCESS_CODE_PATTERN = re.compile(r"(访问口令：)[^\s]+")
SHARE_PATH_PATTERN = re.compile(
    r"(/(?:s|api/public-share|api/share-links)/)[^/?#\s\"'<>]+"
)

FIXTURES = {
    "旅行 照片-北京.md": "旅行照片筛选与下载验证。\n".encode("utf-8"),
    "Project Notes.TXT": b"Case-insensitive filename match.\n",
    "预算 表.csv": "项目,预算\n分享页,100\n".encode("utf-8"),
    "归档 说明.bin": b"unselected fixture bytes\x00\xff\n",
    "资料/深层目录/结项说明.md": "嵌套路径也应可搜索和下载。\n".encode("utf-8"),
    "重复.txt": "根目录同名文件内容。\n".encode("utf-8"),
    "重复目录/重复.txt": "嵌套目录同名文件内容不同。\n".encode("utf-8"),
}
IMAGE_FIXTURE_SOURCES = {
    "风景照片.jpeg": REPOSITORY_ROOT / "docs/verification/media-preview/landscape.jpg",
    "城市夜景.png": REPOSITORY_ROOT / "docs/verification/media-preview/landscape.png",
}
SELECTED_PATHS = ("Project Notes.TXT", "预算 表.csv")


class SmokeCheckError(RuntimeError):
    """Raised when an end-to-end smoke assertion fails."""


class Redactor:
    """Scrub known credentials and share identifiers from saved artifacts."""

    def __init__(self) -> None:
        self._secrets: list[str] = []
        self._lock = threading.Lock()

    def add_secret(self, value: str) -> None:
        if not value:
            return
        with self._lock:
            if value not in self._secrets:
                self._secrets.append(value)

    def add_path(self, path: Path) -> None:
        self.add_secret(str(path.resolve()))

    def clean(self, value: object) -> str:
        result = str(value)
        result = TOKEN_QUERY_PATTERN.sub(r"\1[redacted]", result)
        result = BEARER_PATTERN.sub(r"\1[redacted]", result)
        result = OWNER_TOKEN_PATTERN.sub(r"\1[redacted]\2", result)
        result = ACCESS_CODE_PATTERN.sub(r"\1[redacted]", result)
        result = SHARE_PATH_PATTERN.sub(r"\1[redacted]", result)
        with self._lock:
            secrets = tuple(self._secrets)
        for secret in secrets:
            result = result.replace(secret, "[redacted]")
        return result


class RunLog:
    """Append the complete scrubbed smoke-run log."""

    def __init__(self, path: Path, redactor: Redactor) -> None:
        self.path = path
        self.redactor = redactor
        self._lock = threading.Lock()
        path.write_text("", encoding="utf-8")

    def write(self, message: object) -> None:
        line = self.redactor.clean(message).rstrip("\n")
        with self._lock:
            with self.path.open("a", encoding="utf-8") as stream:
                stream.write(line + "\n")


def check(condition: bool, message: str) -> None:
    if not condition:
        raise SmokeCheckError(message)


def load_playwright():
    try:
        from playwright.sync_api import sync_playwright
    except ImportError as error:
        raise SmokeCheckError(
            "Playwright Python dependency is missing; install playwright before running this smoke check."
        ) from error
    return sync_playwright


def browser_executable() -> str | None:
    configured = os.environ.get("PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH")
    if configured:
        candidate = Path(configured).expanduser()
        if candidate.is_file() and os.access(candidate, os.X_OK):
            return str(candidate)
        raise SmokeCheckError(
            "PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH does not point to an executable browser"
        )
    return shutil.which("google-chrome") or shutil.which("chromium") or shutil.which("chromium-browser")


def write_fixtures(share_directory: Path) -> dict[str, bytes]:
    fixtures = dict(FIXTURES)
    for relative_path, source in IMAGE_FIXTURE_SOURCES.items():
        check(source.is_file(), f"image fixture is missing: {source.name}")
        fixtures[relative_path] = source.read_bytes()
    for relative_path, content in fixtures.items():
        path = share_directory / relative_path
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(content)
    return fixtures


def build_server(binary_path: Path, log: RunLog) -> None:
    log.write("building the real Go application: go build -o <temporary-binary> .")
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
    log.write("----- go build stdout -----")
    log.write(result.stdout or "(empty)")
    log.write("----- go build stderr -----")
    log.write(result.stderr or "(empty)")
    log.write(f"go build exit code: {result.returncode}")
    if result.returncode:
        raise SmokeCheckError("Go build failed; see the complete sanitized build output in run.log")


def stop_server(process: subprocess.Popen[str] | None, log: RunLog) -> None:
    if process is None or process.poll() is not None:
        return
    log.write("stopping LanParcel server")
    process.terminate()
    try:
        process.wait(timeout=5)
    except subprocess.TimeoutExpired:
        log.write("server did not stop gracefully; killing process")
        process.kill()
        process.wait(timeout=5)


def start_server(
    binary_path: Path, share_directory: Path, log: RunLog
) -> tuple[subprocess.Popen[str], str]:
    log.write("starting LanParcel server with a temporary fixture directory")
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
                log.write(f"server stdout/stderr: {line.rstrip()}")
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
                log.write("server startup URL detected (credential redacted)")
                return process, match.group(1)
        details = "".join(output).strip()
        if details:
            log.write(f"server startup output ended without a URL:\n{details}")
        raise SmokeCheckError("server failed to start; see sanitized server output in run.log")
    except BaseException:
        stop_server(process, log)
        raise


def access_details(access_url: str, redactor: Redactor) -> tuple[str, str]:
    parsed = urlsplit(access_url)
    token = parse_qs(parsed.query).get("token", [""])[0]
    check(bool(token), "server startup URL omitted its access token")
    redactor.add_secret(token)
    return urlunsplit((parsed.scheme, parsed.netloc, "", "", "")), token


def http_request(
    url: str,
    log: RunLog,
    *,
    method: str = "GET",
    headers: dict[str, str] | None = None,
    body: bytes | None = None,
) -> tuple[int, Message, bytes]:
    request = Request(url, data=body, headers=headers or {}, method=method)
    path = urlsplit(url).path
    try:
        with urlopen(request, timeout=REQUEST_TIMEOUT_SECONDS) as response:
            payload = response.read()
            log.write(f"HTTP {method} {path}: {response.status}")
            return response.status, response.headers, payload
    except HTTPError as error:
        payload = error.read()
        log.write(f"HTTP {method} {path}: {error.code}")
        return error.code, error.headers, payload
    except (OSError, URLError) as error:
        raise SmokeCheckError(
            f"HTTP {method} {log.redactor.clean(url)} failed: {log.redactor.clean(error)}"
        ) from error


def create_share(
    base_url: str,
    access_token: str,
    fixture_paths: list[str],
    log: RunLog,
    redactor: Redactor,
) -> dict[str, object]:
    status, _, body = http_request(
        f"{base_url}/api/share-links",
        log,
        method="POST",
        headers={
            "Content-Type": "application/json",
            "X-Lanparcel-Token": access_token,
        },
        body=json.dumps({"paths": fixture_paths}, ensure_ascii=False).encode("utf-8"),
    )
    check(status == 201, f"share-link creation returned HTTP {status}")
    try:
        payload = json.loads(body)
    except json.JSONDecodeError as error:
        raise SmokeCheckError("share-link creation returned invalid JSON") from error
    check(isinstance(payload, dict), "share-link response was not a JSON object")
    share_id = payload.get("shareId") or payload.get("id")
    owner_token = payload.get("ownerToken")
    share_url = payload.get("shortURL") or payload.get("shareURL")
    check(isinstance(share_id, str) and bool(share_id), "share-link response omitted shareId")
    check(
        isinstance(owner_token, str) and bool(owner_token),
        "share-link response omitted ownerToken",
    )
    check(isinstance(share_url, str) and bool(share_url), "share-link response omitted shareURL")
    response_files = payload.get("files")
    check(isinstance(response_files, list), "share-link response omitted file metadata")
    files: list[dict[str, str]] = []
    for response_file in response_files:
        check(isinstance(response_file, dict), "share-link response contained invalid file metadata")
        relative_path = response_file.get("relativePath")
        download_url = response_file.get("downloadURL")
        preview_url = response_file.get("previewURL")
        check(
            isinstance(relative_path, str) and bool(relative_path),
            "share-link file metadata omitted relativePath",
        )
        check(
            isinstance(download_url, str) and bool(download_url),
            "share-link file metadata omitted downloadURL",
        )
        file_metadata = {
            "relativePath": relative_path,
            "downloadURL": urljoin(base_url + "/", download_url),
        }
        if isinstance(preview_url, str) and preview_url:
            file_metadata["previewURL"] = urljoin(base_url + "/", preview_url)
        files.append(file_metadata)
    check(
        {file["relativePath"] for file in files} == set(fixture_paths)
        and len(files) == len(fixture_paths),
        "share-link response file metadata did not match the requested fixtures",
    )
    redactor.add_secret(share_id)
    redactor.add_secret(owner_token)
    check(urlsplit(share_url).path == f"/s/{share_id}", "share URL did not point to its public page")
    log.write("created a public share link and registered its credentials for redaction")
    return {"id": share_id, "ownerToken": owner_token, "url": share_url, "files": files}


def check_owner_authorization(
    base_url: str,
    access_token: str,
    share: dict[str, str],
    expected_file_count: int,
    log: RunLog,
) -> dict[str, int]:
    endpoint = f"{base_url}/api/share-links/{share['id']}"
    access_headers = {"X-Lanparcel-Token": access_token}
    missing_status, _, _ = http_request(endpoint, log, headers=access_headers)
    check(missing_status == 401, f"owner metadata without credentials returned HTTP {missing_status}")

    wrong_status, _, _ = http_request(
        endpoint,
        log,
        headers={**access_headers, "Authorization": "Bearer incorrect-smoke-owner-token"},
    )
    check(wrong_status == 401, f"owner metadata with incorrect credentials returned HTTP {wrong_status}")

    valid_status, _, body = http_request(
        endpoint,
        log,
        headers={
            **access_headers,
            "Authorization": f"Bearer {share['ownerToken']}",
        },
    )
    check(valid_status == 200, f"owner metadata with valid credentials returned HTTP {valid_status}")
    try:
        payload = json.loads(body)
    except json.JSONDecodeError as error:
        raise SmokeCheckError("authorized share metadata returned invalid JSON") from error
    check(isinstance(payload, dict), "authorized share metadata was not a JSON object")
    check(payload.get("shareId") == share["id"], "authorized share metadata had an unexpected ID")
    check(payload.get("itemCount") == expected_file_count, "authorized share metadata had an unexpected file count")
    log.write("verified owner-only metadata: missing and wrong tokens denied, owner token accepted")
    return {"missingTokenStatus": missing_status, "wrongTokenStatus": wrong_status, "ownerTokenStatus": valid_status}


def verify_archive(path: Path, fixtures: dict[str, bytes]) -> dict[str, object]:
    expected = set(SELECTED_PATHS)
    unselected = set(fixtures) - expected
    with zipfile.ZipFile(path) as archive:
        entries = archive.namelist()
        check(len(entries) == len(set(entries)), "downloaded ZIP contains duplicate entries")
        check(set(entries) == expected, f"downloaded ZIP contains an unexpected file set: {entries}")
        check(not set(entries).intersection(unselected), "downloaded ZIP contains unselected files")
        hashes: dict[str, str] = {}
        for relative_path in SELECTED_PATHS:
            content = archive.read(relative_path)
            check(content == fixtures[relative_path], f"downloaded bytes differ for {relative_path}")
            hashes[relative_path] = hashlib.sha256(content).hexdigest()
    return {"entries": sorted(entries), "entrySha256": hashes}


def run_browser_checks(
    base_url: str,
    share: dict[str, object],
    fixtures: dict[str, bytes],
    workspace_directory: Path,
    evidence_directory: Path,
    log: RunLog,
) -> dict[str, object]:
    sync_playwright = load_playwright()
    executable_path = browser_executable()
    if executable_path:
        log.redactor.add_path(Path(executable_path))
    with sync_playwright() as playwright:
        options: dict[str, object] = {"headless": True}
        if executable_path:
            options["executable_path"] = executable_path
        try:
            browser = playwright.chromium.launch(**options)
        except Exception as error:
            raise SmokeCheckError(
                "could not launch Chromium; check Playwright browser installation: "
                + log.redactor.clean(error)
            ) from error
        try:
            context = browser.new_context(
                accept_downloads=True,
                viewport=MOBILE_VIEWPORT,
                device_scale_factor=1,
                is_mobile=True,
                has_touch=True,
            )
            page = context.new_page()
            page_errors: list[str] = []
            console_errors: list[str] = []
            server_errors: list[str] = []
            responses: list[dict[str, object]] = []

            page.on("pageerror", lambda error: page_errors.append(log.redactor.clean(error)))
            page.on(
                "console",
                lambda message: console_errors.append(log.redactor.clean(message.text))
                if message.type == "error"
                else None,
            )

            def record_response(response) -> None:
                safe_path = log.redactor.clean(urlsplit(response.url).path)
                item = {"method": response.request.method, "status": response.status, "path": safe_path}
                responses.append(item)
                log.write(f"browser response: {item['method']} {item['path']} -> {item['status']}")
                if response.status >= 500:
                    server_errors.append(f"HTTP {response.status} {safe_path}")

            page.on("response", record_response)
            log.write(f"launching mobile browser viewport {MOBILE_VIEWPORT}")
            page.goto(share["url"], wait_until="networkidle", timeout=REQUEST_TIMEOUT_SECONDS * 1000)
            file_rows = page.locator("#public-share-files .public-share-file")
            file_rows.first.wait_for(state="visible", timeout=REQUEST_TIMEOUT_SECONDS * 1000)
            check(file_rows.count() == len(fixtures), "public share showed an unexpected file count")

            def visible_names() -> list[str]:
                return [
                    name.strip()
                    for name in page.locator(
                        "#public-share-files .public-share-file-info strong"
                    ).all_inner_texts()
                ]

            share_files = share["files"]
            check(isinstance(share_files, list), "created share did not retain file metadata")

            def visible_paths() -> list[str]:
                indices = [
                    int(value)
                    for value in page.locator("input[data-share-file-index]").evaluate_all(
                        "inputs => inputs.map(input => input.dataset.shareFileIndex)"
                    )
                ]
                return [share_files[index]["relativePath"] for index in indices]

            filter_input = page.locator("#share-file-filter")
            filter_summary = page.locator("#share-file-filter-summary")
            clear_filter = page.locator("#clear-share-file-filter")
            download_queue_button = page.locator("#download-share-queue")
            filter_cases: list[dict[str, object]] = []

            project_index = next(
                index
                for index, file in enumerate(share_files)
                if file["relativePath"] == "Project Notes.TXT"
            )
            project_checkbox = page.locator(
                f'input[data-share-file-index="{project_index}"]'
            )
            project_checkbox.check()
            check(project_checkbox.is_checked(), "could not select the project file before searching")
            check(
                download_queue_button.inner_text().strip() == "下载所选文件（1）",
                "download button did not show the pre-search selection count",
            )
            check("已选 1 个" in filter_summary.inner_text(), "search summary omitted the pre-search selection")
            check("其中 0 个被筛选隐藏" in filter_summary.inner_text(), "search summary showed a hidden selection before filtering")

            filter_input.fill("重复")
            found = visible_names()
            found_paths = visible_paths()
            check(
                found == ["重复.txt", "重复目录/重复.txt"],
                f"same-name search returned {found}",
            )
            check(
                found_paths == ["重复.txt", "重复目录/重复.txt"],
                f"same-name search showed unexpected paths: {found_paths}",
            )
            check("已选 1 个（其中 1 个被筛选隐藏）" in filter_summary.inner_text(), "search summary omitted the selected file hidden by filtering")
            filter_cases.append({"query": "重复", "matches": found_paths})

            filter_input.fill("重复目录")
            found_paths = visible_paths()
            check(
                found_paths == ["重复目录/重复.txt"],
                f"nested-path-only search returned {found_paths}",
            )
            filter_cases.append({"query": "重复目录", "matches": found_paths})

            filter_input.fill("照片")
            found = visible_names()
            check(
                found == ["旅行 照片-北京.md", "风景照片.jpeg"],
                f"Chinese filename search returned {found}",
            )
            filter_cases.append({"query": "照片", "matches": found})

            filter_input.fill(" 旅 行 照 片 ")
            found = visible_names()
            check(found == ["旅行 照片-北京.md"], "filename search did not normalize whitespace")
            filter_cases.append({"query": " 旅 行 照 片 ", "matches": found})

            filter_input.fill("pRoJeCt")
            found = visible_names()
            check(found == ["Project Notes.TXT"], f"case-insensitive filename search returned {found}")
            filter_cases.append({"query": "pRoJeCt", "matches": found})

            filter_input.fill("深层 结项")
            found = visible_names()
            check(
                found == ["资料/深层目录/结项说明.md"],
                f"nested relative-path search returned {found}",
            )
            filter_cases.append({"query": "深层 结项", "matches": found})

            filter_input.fill("not-a-shared-file")
            check(file_rows.count() == 0, "non-matching filename search should hide all files")
            check(
                page.locator("#public-share-files .public-share-empty").is_visible(),
                "non-matching filename search did not show its empty state",
            )
            no_match_summary = filter_summary.inner_text()
            check(
                f"匹配 0 / {len(fixtures)} 个文件" in no_match_summary,
                f"non-matching search showed an unexpected result count: {no_match_summary}",
            )
            check("已选 1 个" in no_match_summary, "search removed the pre-existing selection")
            check("其中 1 个被筛选隐藏" in no_match_summary, "non-matching search did not report the hidden selection")
            check(page.locator("#select-share-filtered").is_disabled(), "select-filtered enabled without matches")
            filter_cases.append({"query": "not-a-shared-file", "matches": []})

            check(clear_filter.is_enabled(), "clear-search control was disabled while a query was active")
            clear_filter.click()
            check(filter_input.input_value() == "", "clear-search control did not clear the query")
            check(file_rows.count() == len(fixtures), "clearing the filter did not restore all files")
            check(set(visible_paths()) == set(fixtures), "clearing the filter restored an unexpected file set")
            check(clear_filter.is_disabled(), "clear-search control stayed enabled after clearing")
            check("已选 1 个" in filter_summary.inner_text(), "clearing search changed the selection count")
            check("其中 0 个被筛选隐藏" in filter_summary.inner_text(), "clearing search did not restore the visible selection count")
            filter_cases.append({"query": "", "matches": visible_paths()})

            filter_input.fill("project")
            check(
                page.locator("#select-share-filtered").is_disabled(),
                "select-current-results stayed enabled when every match was already selected",
            )
            selected_project = visible_names()
            check(selected_project == ["Project Notes.TXT"], "select-current-results selected the wrong project file")
            filter_input.fill("NOTES")
            project_checkbox = page.locator("input[data-share-file-index]")
            check(
                project_checkbox.count() == 1 and project_checkbox.is_checked(),
                "selected project checkbox did not remain selected after changing the filter",
            )
            check(
                download_queue_button.inner_text().strip() == "下载所选文件（1）",
                "download button lost the selected count after filtering",
            )
            project_queue_names = page.locator("#share-queue-list .share-queue-item strong").all_inner_texts()
            check(
                "Project Notes.TXT" in project_queue_names,
                "selected project did not remain in the download queue after changing the filter",
            )
            filter_cases.append({"query": "NOTES", "matches": visible_names(), "selectionRetained": True})

            filter_input.fill("预算")
            selected_budget = visible_names()
            check(selected_budget == ["预算 表.csv"], "Chinese filename search returned the wrong budget file")
            page.locator("#select-share-filtered").click()
            queue_rows = page.locator("#share-queue-list .share-queue-item")
            queued_names = sorted(queue_rows.locator("strong").all_inner_texts())
            check(queued_names == sorted(SELECTED_PATHS), f"download queue had unexpected files: {queued_names}")
            check("已选 2 个" in filter_summary.inner_text(), "filter summary omitted the selected count")
            check("其中 1 个被筛选隐藏" in filter_summary.inner_text(), "filtered selection summary omitted the hidden selected file")
            check(
                download_queue_button.inner_text().strip() == "打包下载所选文件（2）",
                "download button did not show the selected ZIP count",
            )

            filter_input.fill("project")
            check("已选 2 个（其中 1 个被筛选隐藏）" in filter_summary.inner_text(), "changing the filter did not report total and hidden selections")
            downloads_directory = evidence_directory / "downloads"
            downloads_directory.mkdir(exist_ok=True)
            with page.expect_download(timeout=REQUEST_TIMEOUT_SECONDS * 1000) as single_download_event:
                page.get_by_role("link", name="下载 Project Notes.TXT").click()
            single_download = single_download_event.value
            single_file_path = downloads_directory / "project-notes.txt"
            single_download.save_as(single_file_path)
            single_body = single_file_path.read_bytes()
            check(
                single_body == fixtures["Project Notes.TXT"],
                "single-file download bytes differ from the fixture",
            )
            single_file_result = {
                "relativePath": "Project Notes.TXT",
                "status": 200,
                "bytes": len(single_body),
                "sha256": hashlib.sha256(single_body).hexdigest(),
                "triggeredFromVisibleSearchResult": True,
            }

            clear_filter.click()
            check(file_rows.count() == len(fixtures), "clearing search before ZIP did not restore all files")
            check(
                sorted(queue_rows.locator("strong").all_inner_texts()) == sorted(SELECTED_PATHS),
                "clearing search changed the files selected for the ZIP",
            )
            check("已选 2 个（其中 0 个被筛选隐藏）" in filter_summary.inner_text(), "clearing search did not report the restored selected files")
            check(
                download_queue_button.inner_text().strip() == "打包下载所选文件（2）",
                "download button changed the selected count after clearing search",
            )
            screenshot_path = evidence_directory / "mobile-filter-controls.png"
            page.locator("#share-file-filter-controls").screenshot(path=str(screenshot_path))
            log.write("captured only mobile search controls; the page, share URL, and QR are excluded")

            archive_name = "筛选选中文件.zip"
            archive_name_input = page.locator("#share-archive-name")
            check(archive_name_input.is_visible(), "archive name input was not visible for multiple selections")
            archive_name_input.fill(archive_name)
            with page.expect_download(timeout=REQUEST_TIMEOUT_SECONDS * 1000) as download_event:
                download_queue_button.click()
            download = download_event.value
            check(download.suggested_filename == archive_name, "downloaded ZIP filename was unexpected")
            archive_path = downloads_directory / "selected-files.zip"
            download.save_as(archive_path)
            page.wait_for_function(
                "document.querySelector('#share-queue-status')?.textContent === '压缩包已生成并开始下载'",
                timeout=REQUEST_TIMEOUT_SECONDS * 1000,
            )
            archive_result = verify_archive(archive_path, fixtures)
            zip_responses = [
                response
                for response in responses
                if response["method"] == "POST" and str(response["path"]).endswith("/zip")
            ]
            check(zip_responses and zip_responses[-1]["status"] == 200, "selected ZIP request did not return HTTP 200")
            check(not page_errors, f"browser page errors: {'; '.join(page_errors)}")
            check(not console_errors, f"browser console errors: {'; '.join(console_errors)}")
            check(not server_errors, f"browser HTTP 5xx responses: {'; '.join(server_errors)}")

            filter_input.fill("")
            check(file_rows.count() == len(fixtures), "clearing the filter before image previews hid files")
            image_download_directory = workspace_directory / "image-downloads"
            image_download_directory.mkdir(exist_ok=True)
            image_results: list[dict[str, object]] = []
            for index, image_name in enumerate(IMAGE_FIXTURE_SOURCES):
                image_button = page.get_by_role("button", name=f"预览 {image_name}")
                gallery_image = page.locator("#share-image-gallery-image")
                with page.expect_response(
                    lambda response: response.status == 200
                    and urlsplit(response.url).path.startswith("/api/public-share/")
                    and "/preview/" in urlsplit(response.url).path,
                    timeout=REQUEST_TIMEOUT_SECONDS * 1000,
                ) as preview_event:
                    image_button.click()
                preview_response = preview_event.value
                page.locator("#share-image-gallery").wait_for(state="visible")
                page.wait_for_function(
                    "image => image.complete && image.naturalWidth > 0",
                    arg=gallery_image.element_handle(),
                    timeout=REQUEST_TIMEOUT_SECONDS * 1000,
                )
                check(
                    page.locator("#share-image-gallery-name").inner_text().strip() == image_name,
                    f"image gallery opened an unexpected file for {image_name}",
                )
                check(
                    preview_response.body() == fixtures[image_name],
                    f"image preview bytes differ for {image_name}",
                )
                expected_content_type = "image/jpeg" if image_name.endswith((".jpg", ".jpeg")) else "image/png"
                check(
                    preview_response.headers.get("content-type", "").split(";", 1)[0]
                    == expected_content_type,
                    f"image preview MIME type was unexpected for {image_name}",
                )
                with page.expect_download(timeout=REQUEST_TIMEOUT_SECONDS * 1000) as image_download_event:
                    page.locator("#share-image-gallery-download").click()
                image_download = image_download_event.value
                image_download_path = image_download_directory / f"image-{index}"
                image_download.save_as(image_download_path)
                check(image_download.failure() is None, f"image download failed for {image_name}")
                downloaded_image = image_download_path.read_bytes()
                check(downloaded_image == fixtures[image_name], f"image download bytes differ for {image_name}")
                image_results.append(
                    {
                        "filename": image_name,
                        "previewStatus": preview_response.status,
                        "previewContentType": expected_content_type,
                        "bytes": len(downloaded_image),
                        "sha256": hashlib.sha256(downloaded_image).hexdigest(),
                    }
                )
                page.keyboard.press("Escape")
                page.locator("#share-image-gallery").wait_for(state="hidden")

            context.close()
            log.write("mobile filename filtering, selected-file ZIP, and image preview/download checks passed")
            return {
                "viewport": MOBILE_VIEWPORT,
                "filterChecks": filter_cases,
                "selectedFiles": list(SELECTED_PATHS),
                "singleFileDownload": single_file_result,
                "archiveFilename": download.suggested_filename,
                "archiveBytes": archive_path.stat().st_size,
                "archiveSha256": hashlib.sha256(archive_path.read_bytes()).hexdigest(),
                "archive": archive_result,
                "imagePreviewDownloads": image_results,
                "screenshot": screenshot_path.name,
                "browserPageErrors": page_errors,
                "browserConsoleErrors": console_errors,
                "http5xxResponses": server_errors,
                "responses": responses,
            }
        finally:
            browser.close()


def revoke_and_verify(
    base_url: str,
    access_token: str,
    share: dict[str, object],
    fixtures: dict[str, bytes],
    log: RunLog,
) -> dict[str, object]:
    endpoint = f"{base_url}/api/share-links/{share['id']}"
    revoke_status, _, revoke_body = http_request(
        endpoint,
        log,
        method="DELETE",
        headers={
            "Authorization": f"Bearer {share['ownerToken']}",
            "X-Lanparcel-Token": access_token,
        },
    )
    check(revoke_status == 200, f"share revocation returned HTTP {revoke_status}")
    try:
        revoked_payload = json.loads(revoke_body)
    except json.JSONDecodeError as error:
        raise SmokeCheckError("share revocation returned invalid JSON") from error
    check(isinstance(revoked_payload, dict), "share revocation response was not a JSON object")
    check(revoked_payload.get("closed") is True, "share revocation response did not mark the share closed")

    metadata_status, _, metadata_body = http_request(
        f"{base_url}/api/public-share/{share['id']}", log
    )
    check(metadata_status == 200, f"closed public-share metadata returned HTTP {metadata_status}")
    try:
        public_metadata = json.loads(metadata_body)
    except json.JSONDecodeError as error:
        raise SmokeCheckError("closed public-share metadata returned invalid JSON") from error
    check(isinstance(public_metadata, dict), "closed public-share metadata was not a JSON object")
    check(public_metadata.get("closed") is True, "public metadata did not mark the share closed")
    check(public_metadata.get("expired") is True, "public metadata did not mark the share unavailable")
    check(public_metadata.get("itemCount") == 0, "closed public metadata retained a nonzero item count")
    check(public_metadata.get("files") == [], "closed public metadata retained files")

    share_files = share["files"]
    check(isinstance(share_files, list) and bool(share_files), "created share did not retain download URLs")
    old_download_status, _, _ = http_request(share_files[0]["downloadURL"], log)
    check(old_download_status == 410, f"old download URL returned HTTP {old_download_status} after revocation")
    image_metadata = next(
        (file for file in share_files if isinstance(file.get("previewURL"), str)),
        None,
    )
    check(image_metadata is not None, "created share did not retain an image preview URL")
    old_preview_status, _, _ = http_request(image_metadata["previewURL"], log)
    check(old_preview_status == 410, f"old preview URL returned HTTP {old_preview_status} after revocation")

    sync_playwright = load_playwright()
    executable_path = browser_executable()
    if executable_path:
        log.redactor.add_path(Path(executable_path))
    with sync_playwright() as playwright:
        options: dict[str, object] = {"headless": True}
        if executable_path:
            options["executable_path"] = executable_path
        try:
            browser = playwright.chromium.launch(**options)
        except Exception as error:
            raise SmokeCheckError(
                "could not launch Chromium for revoked-share verification: "
                + log.redactor.clean(error)
            ) from error
        try:
            page = browser.new_page(viewport=MOBILE_VIEWPORT, is_mobile=True, has_touch=True)
            page.goto(share["url"], wait_until="networkidle", timeout=REQUEST_TIMEOUT_SECONDS * 1000)
            check(
                page.locator("#share-title").inner_text().strip() == "分享已结束",
                "revoked share page did not show the ended state",
            )
            check(page.locator("#download-all").is_hidden(), "revoked share kept the download-all control visible")
            check(
                page.locator("#share-download-queue").is_hidden(),
                "revoked share kept the download queue visible",
            )
            check(
                page.locator("#public-share-files .public-share-file").count() == 0,
                "revoked share page retained file rows",
            )
            check(
                page.locator("#public-share-files .public-share-empty").is_visible(),
                "revoked share page did not show an empty file state",
            )
        finally:
            browser.close()

    log.write("verified owner revocation, stale URL rejection, and the closed public page")
    return {
        "status": revoke_status,
        "publicMetadataStatus": metadata_status,
        "closed": public_metadata["closed"],
        "expired": public_metadata["expired"],
        "itemCount": public_metadata["itemCount"],
        "files": len(public_metadata["files"]),
        "oldDownloadStatus": old_download_status,
        "oldPreviewStatus": old_preview_status,
        "browserShowsEndedState": True,
        "browserDownloadControlsHidden": True,
        "browserFileRows": 0,
    }


def run_checks(evidence_directory: Path, log: RunLog, redactor: Redactor) -> dict[str, object]:
    workspace_directory = Path(tempfile.mkdtemp(prefix="lanparcel-share-search-work-"))
    redactor.add_path(workspace_directory)
    share_directory = workspace_directory / "share"
    share_directory.mkdir()
    fixtures = write_fixtures(share_directory)
    binary_path = workspace_directory / "lanparcel"
    server: subprocess.Popen[str] | None = None
    try:
        build_server(binary_path, log)
        server, access_url = start_server(binary_path, share_directory, log)
        base_url, access_token = access_details(access_url, redactor)
        share = create_share(base_url, access_token, list(fixtures), log, redactor)
        owner_result = check_owner_authorization(base_url, access_token, share, len(fixtures), log)
        browser_result = run_browser_checks(
            base_url, share, fixtures, workspace_directory, evidence_directory, log
        )
        revocation_result = revoke_and_verify(base_url, access_token, share, fixtures, log)
        return {
            "status": "passed",
            "fixtureFiles": list(fixtures),
            "selectedFiles": list(SELECTED_PATHS),
            "ownerAuthorization": owner_result,
            "browser": browser_result,
            "revocation": revocation_result,
            "artifactsDirectory": "<temporary>",
            "runLog": log.path.name,
        }
    finally:
        stop_server(server, log)
        shutil.rmtree(workspace_directory, ignore_errors=True)


def write_evidence(path: Path, result: dict[str, object], redactor: Redactor) -> None:
    safe_result = json.loads(redactor.clean(json.dumps(result, ensure_ascii=False)))
    path.write_text(json.dumps(safe_result, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")


class SimplifiedChineseArgumentParser(argparse.ArgumentParser):
    def format_help(self) -> str:
        help_text = super().format_help()
        return (
            help_text.replace("usage:", "用法：", 1)
            .replace("options:", "选项：", 1)
            .replace("show this help message and exit", "显示此帮助信息并退出")
        )


def parse_arguments() -> argparse.Namespace:
    parser = SimplifiedChineseArgumentParser(
        description="构建并验证分享页搜索、多选、下载和访问撤销"
    )
    parser.add_argument(
        "--evidence-dir",
        type=Path,
        help="将脱敏截图和执行日志写入 TMPDIR 下的目录（默认自动创建）",
    )
    return parser.parse_args()


def main() -> int:
    arguments = parse_arguments()
    temp_root = Path(os.environ.get("TMPDIR") or tempfile.gettempdir()).expanduser()
    try:
        temp_root.mkdir(parents=True, exist_ok=True)
        temp_root = temp_root.resolve()
        if arguments.evidence_dir is None:
            evidence_directory = Path(
                tempfile.mkdtemp(prefix="lanparcel-share-search-", dir=temp_root)
            )
        else:
            evidence_directory = arguments.evidence_dir.expanduser().resolve()
            if temp_root not in evidence_directory.parents:
                raise SmokeCheckError("--evidence-dir 必须位于 TMPDIR 目录下")
            evidence_directory.mkdir(parents=True, exist_ok=True)
    except (OSError, SmokeCheckError) as error:
        print(str(error), file=sys.stderr)
        return 2

    redactor = Redactor()
    redactor.add_path(evidence_directory)
    redactor.add_path(REPOSITORY_ROOT)
    redactor.add_path(Path.home())
    redactor.add_path(temp_root)
    log = RunLog(evidence_directory / "run.log", redactor)
    evidence_path = evidence_directory / "evidence.json"
    log.write("evidence directory: <temporary>")
    try:
        result = run_checks(evidence_directory, log, redactor)
        write_evidence(evidence_path, result, redactor)
        print(json.dumps(json.loads(redactor.clean(json.dumps(result, ensure_ascii=False))), ensure_ascii=False, indent=2))
        return 0
    except Exception as error:
        message = redactor.clean(error)
        log.write(f"failure: {message}")
        failure_path = evidence_directory / "failure.txt"
        failure_path.write_text(message + "\n", encoding="utf-8")
        failure_result = {
            "status": "failed",
            "error": message,
            "artifactsDirectory": "<temporary>",
            "runLog": log.path.name,
            "failure": failure_path.name,
        }
        write_evidence(evidence_path, failure_result, redactor)
        print(json.dumps(failure_result, ensure_ascii=False, indent=2), file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
