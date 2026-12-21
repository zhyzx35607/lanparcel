#!/usr/bin/env python3
"""构建真实服务并验证中文文件分享下载和撤销后的访问拒绝。"""

from __future__ import annotations

import argparse
from contextlib import contextmanager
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
from pathlib import Path, PurePosixPath
from urllib.error import HTTPError, URLError
from urllib.parse import parse_qs, urljoin, urlsplit, urlunsplit
from urllib.request import Request, urlopen


REPOSITORY_ROOT = Path(__file__).resolve().parent.parent
STARTUP_TIMEOUT_SECONDS = 20
REQUEST_TIMEOUT_SECONDS = 20
FILENAME = "项目会议记录-下载验证.txt"
FIXTURE = "局域网分享页下载回归验证：中文内容与 UTF-8 字节校验。\n".encode("utf-8")
ACCESS_URL_PATTERN = re.compile(r"访问地址：(http://127\.0\.0\.1:\d+/?\?token=[^\s]+)")
TOKEN_QUERY_PATTERN = re.compile(r"([?&]token=)[^\s&#\"'<>]+", re.IGNORECASE)
BEARER_PATTERN = re.compile(r"(?i)(Bearer\s+)[A-Za-z0-9._~-]+")
SHARE_PATH_PATTERN = re.compile(r"(/(?:s|api/public-share|api/share-links)/)[^/?#\s\"'<>]+")
IPV4_PATTERN = re.compile(r"(?<![\w.])(?:\d{1,3}\.){3}\d{1,3}(?![\w.])")


class SmokeCheckError(RuntimeError):
    """表示真实服务或浏览器验证未通过。"""


class Redactor:
    def __init__(self) -> None:
        self._secrets: list[str] = []

    def add_secret(self, value: str) -> None:
        if value and value not in self._secrets:
            self._secrets.append(value)

    def add_path(self, path: Path) -> None:
        self.add_secret(str(path.resolve()))

    def clean(self, value: object) -> str:
        result = str(value)
        result = TOKEN_QUERY_PATTERN.sub(r"\1[已脱敏]", result)
        result = BEARER_PATTERN.sub(r"\1[已脱敏]", result)
        result = SHARE_PATH_PATTERN.sub(r"\1[已脱敏]", result)
        result = IPV4_PATTERN.sub("[地址已脱敏]", result)
        for secret in self._secrets:
            result = result.replace(secret, "[已脱敏]")
        return result


class RunLog:
    def __init__(self, path: Path, redactor: Redactor) -> None:
        self.path = path
        self.redactor = redactor
        self._lock = threading.Lock()
        path.write_text("", encoding="utf-8")

    def write(self, message: object) -> None:
        with self._lock, self.path.open("a", encoding="utf-8") as stream:
            stream.write(self.redactor.clean(message).rstrip("\n") + "\n")


def check(condition: bool, message: str) -> None:
    if not condition:
        raise SmokeCheckError(message)


def write_json(path: Path, payload: dict[str, object], redactor: Redactor) -> None:
    content = json.dumps(payload, ensure_ascii=False, indent=2, sort_keys=True)
    path.write_text(redactor.clean(content) + "\n", encoding="utf-8")


def request(
    url: str,
    log: RunLog,
    method: str = "GET",
    headers: dict[str, str] | None = None,
    body: bytes | None = None,
) -> tuple[int, bytes]:
    path = urlsplit(url).path
    try:
        with urlopen(Request(url, data=body, headers=headers or {}, method=method), timeout=REQUEST_TIMEOUT_SECONDS) as response:
            log.write(f"HTTP {method} {path}: {response.status}")
            return response.status, response.read()
    except HTTPError as error:
        error.read()
        log.write(f"HTTP {method} {path}: {error.code}")
        return error.code, b""
    except (OSError, URLError) as error:
        raise SmokeCheckError(
            f"HTTP {method} {log.redactor.clean(path)} 请求失败：{log.redactor.clean(error)}"
        ) from error


def build_server(binary_path: Path, log: RunLog) -> None:
    log.write("执行真实程序构建：go build -o <临时程序> .")
    try:
        result = subprocess.run(
            ["go", "build", "-o", str(binary_path), "."],
            cwd=REPOSITORY_ROOT,
            capture_output=True,
            text=True,
            check=False,
        )
    except OSError as error:
        raise SmokeCheckError(f"无法执行 Go 构建：{log.redactor.clean(error)}") from error
    log.write("--- go build 标准输出 ---")
    log.write(result.stdout or "（空）")
    log.write("--- go build 标准错误 ---")
    log.write(result.stderr or "（空）")
    log.write(f"go build 退出码：{result.returncode}")
    check(result.returncode == 0, "Go 构建失败；详见脱敏 run.log")


def stop_server(process: subprocess.Popen[str] | None, log: RunLog) -> None:
    if process is None or process.poll() is not None:
        return
    log.write("正在停止临时 LanParcel 服务进程")
    process.terminate()
    try:
        process.wait(timeout=5)
    except subprocess.TimeoutExpired:
        log.write("服务未及时退出，发送强制终止信号")
        process.kill()
        process.wait(timeout=5)


def start_server(
    binary_path: Path, share_directory: Path, log: RunLog
) -> tuple[subprocess.Popen[str], str]:
    log.write("启动独立 LanParcel 进程，使用临时分享目录和动态端口")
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
        raise SmokeCheckError(f"无法启动 LanParcel：{log.redactor.clean(error)}") from error

    lines: queue.Queue[str | None] = queue.Queue()
    output: list[str] = []

    def read_output() -> None:
        if process.stdout is None:
            lines.put(None)
            return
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
                access_url = match.group(1)
                token_values = parse_qs(urlsplit(access_url).query).get("token", [])
                check(bool(token_values), "服务启动地址缺少访问口令")
                log.redactor.add_secret(token_values[0])
                log.write("服务启动输出（凭据和临时路径已脱敏）：")
                log.write("".join(output))
                return process, access_url
        log.write("服务启动输出（已脱敏）：")
        log.write("".join(output))
        raise SmokeCheckError("LanParcel 服务未能在时限内启动；详见脱敏 run.log")
    except BaseException:
        stop_server(process, log)
        raise


def parse_access_details(access_url: str, redactor: Redactor) -> tuple[str, str]:
    parsed = urlsplit(access_url)
    tokens = parse_qs(parsed.query).get("token", [])
    check(bool(tokens), "工作台访问地址缺少访问口令")
    redactor.add_secret(tokens[0])
    base_url = urlunsplit((parsed.scheme, parsed.netloc, "", "", ""))
    return base_url, tokens[0]


def create_share(
    base_url: str, access_token: str, log: RunLog, redactor: Redactor
) -> tuple[str, str, str]:
    status, body = request(
        f"{base_url}/api/share-links",
        log,
        method="POST",
        headers={"Content-Type": "application/json", "X-Lanparcel-Token": access_token},
        body=json.dumps({"paths": [FILENAME]}, ensure_ascii=False).encode("utf-8"),
    )
    check(status == 201, f"正式分享 API 返回 HTTP {status}，预期 201")
    try:
        result = json.loads(body)
    except json.JSONDecodeError as error:
        raise SmokeCheckError("正式分享 API 返回了无效 JSON") from error
    check(isinstance(result, dict), "正式分享 API 返回内容不是 JSON 对象")
    share_id = result.get("shareId") or result.get("id")
    owner_token = result.get("ownerToken")
    share_url = result.get("shortURL") or result.get("shareURL")
    check(isinstance(share_id, str) and bool(share_id), "分享响应缺少分享标识")
    check(isinstance(owner_token, str) and bool(owner_token), "分享响应缺少管理凭据")
    check(isinstance(share_url, str) and bool(share_url), "分享响应缺少公开分享地址")
    redactor.add_secret(share_id)
    redactor.add_secret(owner_token)
    check(urlsplit(share_url).path == f"/s/{share_id}", "公开分享地址格式异常")
    log.write("正式分享 API 已创建中文样本分享（标识和凭据不记录）")
    return share_id, owner_token, share_url


def browser_profile_directory() -> Path:
    if os.name != "nt":
        short_root = Path("/tmp")
        if short_root.is_dir() and os.access(short_root, os.W_OK):
            return Path(tempfile.mkdtemp(prefix="lp-browser-", dir=short_root))
    return Path(tempfile.mkdtemp(prefix="lp-browser-"))


@contextmanager
def launch_browser_context(playwright: object, log: RunLog):
    executable_path = os.environ.get("PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH")
    browser_options: dict[str, object] = {
        "headless": True,
        "accept_downloads": True,
        "viewport": {"width": 390, "height": 844},
    }
    if os.name != "nt":
        short_temp_root = Path("/tmp")
        if short_temp_root.is_dir() and os.access(short_temp_root, os.W_OK):
            browser_environment = os.environ.copy()
            browser_environment["TMPDIR"] = str(short_temp_root)
            browser_environment["TMP"] = str(short_temp_root)
            browser_environment["TEMP"] = str(short_temp_root)
            browser_options["env"] = browser_environment
    if executable_path:
        browser_path = Path(executable_path).expanduser()
        check(browser_path.is_file() and os.access(browser_path, os.X_OK), "指定的 Chromium 不可执行")
        log.redactor.add_path(browser_path)
        browser_options["executable_path"] = executable_path

    profile_directory = browser_profile_directory()
    log.redactor.add_path(profile_directory)
    context = None
    try:
        try:
            context = playwright.chromium.launch_persistent_context(
                user_data_dir=str(profile_directory), **browser_options
            )
        except Exception as error:
            raise SmokeCheckError(f"无法启动 Chromium：{log.redactor.clean(error)}") from error
        yield context
    finally:
        try:
            if context is not None:
                context.close()
        finally:
            shutil.rmtree(profile_directory, ignore_errors=True)


def verify_browser_download(
    share_url: str,
    work_directory: Path,
    evidence_directory: Path,
    log: RunLog,
) -> dict[str, object]:
    try:
        from playwright.sync_api import sync_playwright
    except ImportError as error:
        raise SmokeCheckError("缺少 Python Playwright 依赖；浏览器验证未运行") from error

    with sync_playwright() as playwright:
        with launch_browser_context(playwright, log) as context:
            context.set_default_timeout(REQUEST_TIMEOUT_SECONDS * 1000)
            page = context.new_page()
            console_errors: list[str] = []
            page_errors: list[str] = []
            http_errors: list[int] = []
            page.on(
                "console",
                lambda message: console_errors.append(log.redactor.clean(message.text))
                if message.type == "error"
                else None,
            )
            page.on("pageerror", lambda error: page_errors.append(log.redactor.clean(error)))
            page.on(
                "response",
                lambda response: http_errors.append(response.status)
                if response.status >= 500
                else None,
            )
            page.goto(share_url, wait_until="networkidle", timeout=REQUEST_TIMEOUT_SECONDS * 1000)
            rows = page.locator("#public-share-files .public-share-file")
            rows.first.wait_for(state="visible", timeout=REQUEST_TIMEOUT_SECONDS * 1000)
            check(rows.count() == 1, "分享页没有恰好展示一个中文样本文件")
            displayed_name = page.locator(
                "#public-share-files .public-share-file-info strong"
            ).first.inner_text()
            check(displayed_name == FILENAME, "分享页文件名与中文样本不一致")
            page.screenshot(
                path=str(evidence_directory / "screenshots" / "01-share-page.png"),
                full_page=True,
            )
            log.write("Chromium 已打开真实分享页并保存页面截图")

            download_link = page.get_by_role("link", name=f"下载 {FILENAME}")
            with page.expect_download(timeout=REQUEST_TIMEOUT_SECONDS * 1000) as download_event:
                download_link.click()
            download = download_event.value
            expected_filename = PurePosixPath(FILENAME).name
            check(download.suggested_filename == expected_filename, "浏览器下载的中文文件名不匹配")
            downloaded_path = work_directory / "downloaded-sample"
            download.save_as(downloaded_path)
            check(download.failure() is None, "浏览器报告下载失败")
            downloaded_bytes = downloaded_path.read_bytes()
            check(downloaded_bytes == FIXTURE, "下载文件与源样本逐字节不一致")
            check(not console_errors, f"浏览器 console.error 数量为 {len(console_errors)}")
            check(not page_errors, f"浏览器 pageerror 数量为 {len(page_errors)}")
            check(not http_errors, f"浏览器收到 HTTP 5xx 数量为 {len(http_errors)}")
            log.write(f"浏览器下载已通过：文件名匹配，逐字节一致，共 {len(downloaded_bytes)} 字节")
            return {
                "engine": "Chromium",
                "filename": expected_filename,
                "bytes": len(downloaded_bytes),
                "sha256": hashlib.sha256(downloaded_bytes).hexdigest(),
                "content_verified_byte_for_byte": True,
                "console_errors": len(console_errors),
                "page_errors": len(page_errors),
                "http_5xx_responses": len(http_errors),
                "screenshot": "screenshots/01-share-page.png",
            }


def get_original_download_url(
    base_url: str, share_id: str, log: RunLog
) -> str:
    status, body = request(f"{base_url}/api/public-share/{share_id}", log)
    check(status == 200, f"分享下载前的公开元数据返回 HTTP {status}，预期 200")
    try:
        metadata = json.loads(body)
    except json.JSONDecodeError as error:
        raise SmokeCheckError("分享下载前的公开元数据不是有效 JSON") from error
    check(isinstance(metadata, dict), "分享下载前的公开元数据不是 JSON 对象")
    files = metadata.get("files")
    check(isinstance(files, list) and len(files) == 1, "新建分享没有恰好包含一个文件")
    file = files[0]
    check(isinstance(file, dict), "分享文件元数据格式异常")
    download_url = file.get("downloadURL")
    check(isinstance(download_url, str) and bool(download_url), "分享元数据缺少下载地址")
    return urljoin(base_url, download_url)


def revoke_and_verify(
    base_url: str,
    access_token: str,
    share_id: str,
    owner_token: str,
    old_download_url: str,
    log: RunLog,
) -> dict[str, object]:
    endpoint = f"{base_url}/api/share-links/{share_id}"
    status, body = request(
        endpoint,
        log,
        method="DELETE",
        headers={
            "Authorization": f"Bearer {owner_token}",
            "X-Lanparcel-Token": access_token,
        },
    )
    check(status == 200, f"正式撤销 API 返回 HTTP {status}，预期 200")
    try:
        revoked = json.loads(body)
    except json.JSONDecodeError as error:
        raise SmokeCheckError("分享撤销 API 返回了无效 JSON") from error
    check(isinstance(revoked, dict) and revoked.get("closed") is True, "分享撤销响应未确认结束")

    metadata_status, metadata_body = request(f"{base_url}/api/public-share/{share_id}", log)
    check(metadata_status == 200, f"撤销后的分享元数据返回 HTTP {metadata_status}")
    try:
        metadata = json.loads(metadata_body)
    except json.JSONDecodeError as error:
        raise SmokeCheckError("撤销后的公开元数据返回了无效 JSON") from error
    check(
        isinstance(metadata, dict)
        and metadata.get("closed") is True
        and metadata.get("expired") is True
        and metadata.get("itemCount") == 0
        and metadata.get("files") == [],
        "撤销后的公开元数据未隐藏文件并标记结束",
    )

    download_status, _ = request(old_download_url, log)
    check(download_status == 410, f"撤销后的原下载地址返回 HTTP {download_status}，预期 410")
    log.write("撤销后的旧文件下载地址返回 HTTP 410")
    return {
        "revoke_http_status": status,
        "metadata_closed": True,
        "metadata_expired": True,
        "metadata_item_count": 0,
        "metadata_files_hidden": True,
        "old_download_http_status": download_status,
    }


def verify_revoked_browser_page(
    share_url: str, evidence_directory: Path, log: RunLog
) -> dict[str, object]:
    try:
        from playwright.sync_api import sync_playwright
    except ImportError as error:
        raise SmokeCheckError("缺少 Python Playwright 依赖；浏览器验证未运行") from error

    with sync_playwright() as playwright:
        with launch_browser_context(playwright, log) as context:
            context.set_default_timeout(REQUEST_TIMEOUT_SECONDS * 1000)
            page = context.new_page()
            page_errors: list[str] = []
            http_errors: list[int] = []
            page.on("pageerror", lambda error: page_errors.append(log.redactor.clean(error)))
            page.on(
                "response",
                lambda response: http_errors.append(response.status)
                if response.status >= 500
                else None,
            )
            page.goto(share_url, wait_until="networkidle", timeout=REQUEST_TIMEOUT_SECONDS * 1000)
            title = page.locator("#share-title")
            title.wait_for(state="visible", timeout=REQUEST_TIMEOUT_SECONDS * 1000)
            check(title.inner_text() == "分享已结束", "撤销后分享页没有显示“分享已结束”")
            check(
                page.locator("#public-share-files .public-share-file").count() == 0,
                "撤销后的分享页仍显示可下载文件",
            )
            check(
                "下载入口已关闭" in page.locator("#public-share-files").inner_text(),
                "撤销后的分享页没有显示下载入口已关闭",
            )
            page.screenshot(
                path=str(evidence_directory / "screenshots" / "02-share-revoked.png"),
                full_page=True,
            )
            check(not page_errors, f"撤销后页面出现 {len(page_errors)} 个 pageerror")
            check(not http_errors, f"撤销后页面收到 {len(http_errors)} 个 HTTP 5xx")
            log.write("Chromium 重开已撤销分享页：显示结束状态且没有文件下载入口")
            return {
                "engine": "Chromium",
                "closed_state_visible": True,
                "downloadable_files": 0,
                "page_errors": len(page_errors),
                "http_5xx_responses": len(http_errors),
                "screenshot": "screenshots/02-share-revoked.png",
            }


def write_fixture(share_directory: Path) -> None:
    share_directory.mkdir(parents=True, exist_ok=True)
    (share_directory / FILENAME).write_bytes(FIXTURE)


def run_recovery(evidence_directory: Path) -> dict[str, object]:
    evidence_directory.mkdir(parents=True, exist_ok=True)
    screenshots_directory = evidence_directory / "screenshots"
    screenshots_directory.mkdir(parents=True, exist_ok=True)
    redactor = Redactor()
    redactor.add_path(evidence_directory)
    redactor.add_path(Path(os.environ.get("TMPDIR") or tempfile.gettempdir()))
    log = RunLog(evidence_directory / "run.log", redactor)
    work_directory = Path(tempfile.mkdtemp(prefix="lanparcel-download-recovery-"))
    redactor.add_path(work_directory)
    server: subprocess.Popen[str] | None = None
    try:
        share_directory = work_directory / "share"
        write_fixture(share_directory)
        binary_path = work_directory / "lanparcel"
        log.write(f"中文样本已写入临时分享目录，字节数：{len(FIXTURE)}")
        build_server(binary_path, log)
        server, access_url = start_server(binary_path, share_directory, log)
        base_url, access_token = parse_access_details(access_url, redactor)
        share_id, owner_token, share_url = create_share(base_url, access_token, log, redactor)
        old_download_url = get_original_download_url(base_url, share_id, log)
        download_result = verify_browser_download(
            share_url, work_directory, evidence_directory, log
        )
        revoke_result = revoke_and_verify(
            base_url, access_token, share_id, owner_token, old_download_url, log
        )
        revoked_page_result = verify_revoked_browser_page(share_url, evidence_directory, log)
        result: dict[str, object] = {
            "share_creation_http_status": 201,
            "download": download_result,
            "revocation": revoke_result,
            "revoked_share_page": revoked_page_result,
        }
        write_json(evidence_directory / "summary.json", result, redactor)
        log.write("下载与撤销恢复冒烟全部通过；摘要已写入 summary.json")
        return result
    except Exception as error:
        message = redactor.clean(error)
        log.write(f"冒烟失败：{message}")
        (evidence_directory / "failure.txt").write_text(message + "\n", encoding="utf-8")
        raise SmokeCheckError(message) from error
    finally:
        stop_server(server, log)
        shutil.rmtree(work_directory, ignore_errors=True)


def main() -> int:
    parser = argparse.ArgumentParser(
        description="构建并运行真实 LanParcel 服务，验证中文分享下载及撤销后的访问拒绝。"
    )
    parser.add_argument(
        "--evidence-dir",
        type=Path,
        help="脱敏运行日志、摘要和浏览器截图目录（默认写入 TMPDIR）",
    )
    arguments = parser.parse_args()
    evidence_directory = arguments.evidence_dir
    if evidence_directory is None:
        temp_root = Path(os.environ.get("TMPDIR") or tempfile.gettempdir())
        evidence_directory = temp_root / "lanparcel-current-download-recovery-evidence"
    evidence_directory = evidence_directory.expanduser().resolve()
    try:
        result = run_recovery(evidence_directory)
        print(json.dumps(result, ensure_ascii=False, sort_keys=True))
        return 0
    except Exception as error:
        print(f"下载恢复冒烟失败：{error}", file=sys.stderr)
        print(f"脱敏证据目录：{evidence_directory}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())

