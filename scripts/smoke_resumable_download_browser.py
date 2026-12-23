#!/usr/bin/env python3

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
from contextlib import contextmanager
from pathlib import Path
from urllib.parse import parse_qs, urlsplit
from urllib.request import Request, urlopen

from playwright.sync_api import sync_playwright


REPOSITORY_ROOT = Path(__file__).resolve().parent.parent
FIXTURE_NAME = "resumable-browser-fixture.bin"
FIXTURE_SIZE = 32 * 1024 * 1024 + 257
ROW = '[data-share-file-row="0"]'
PROGRESS = f"{ROW} .share-file-resumable-progress"
START = f'{ROW} [data-download-action="start"]'
PAUSE = f'{ROW} [data-download-action="pause"]'
CLEAR = f'{ROW} [data-download-action="clear"]'


def check(condition: bool, message: str) -> None:
    if not condition:
        raise RuntimeError(message)


def sha256(path: Path) -> str:
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def chromium_path() -> str:
    configured = os.environ.get("PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH")
    if configured:
        check(Path(configured).is_file(), "Configured Chromium executable is missing")
        return configured
    installed = shutil.which("chromium") or shutil.which("chromium-browser") or shutil.which("google-chrome")
    if installed:
        return installed
    with sync_playwright() as playwright:
        bundled = playwright.chromium.executable_path
    check(Path(bundled).is_file(), "Set PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH to an installed Chromium")
    return bundled


@contextmanager
def serve(binary: Path, share_directory: Path):
    process = subprocess.Popen(
        [str(binary), "serve", "--dir", str(share_directory), "--port", "0"],
        cwd=REPOSITORY_ROOT,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
        bufsize=1,
    )
    lines: queue.Queue[str | None] = queue.Queue()

    def drain() -> None:
        if process.stdout:
            for line in process.stdout:
                lines.put(line)
        lines.put(None)

    threading.Thread(target=drain, daemon=True).start()
    try:
        deadline = time.monotonic() + 20
        while time.monotonic() < deadline:
            try:
                line = lines.get(timeout=0.1)
            except queue.Empty:
                continue
            check(line is not None, "LanParcel exited before reporting its address")
            match = re.search(r"访问地址：(http://127\.0\.0\.1:\d+/?\?token=[^\s]+)", line)
            if match:
                access = urlsplit(match.group(1))
                yield f"http://{access.netloc}", parse_qs(access.query)["token"][0]
                return
        raise RuntimeError("LanParcel startup timed out")
    finally:
        process.terminate()
        try:
            process.wait(timeout=5)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(timeout=5)
        if process.stdout:
            process.stdout.close()


def create_share(base_url: str, token: str) -> str:
    request = Request(
        f"{base_url}/api/share-links",
        data=json.dumps({"paths": [FIXTURE_NAME], "shareExpiresIn": "10m"}).encode(),
        headers={"Content-Type": "application/json", "X-Lanparcel-Token": token},
        method="POST",
    )
    with urlopen(request, timeout=15) as response:
        check(response.status == 201, "Creating the browser fixture share failed")
        share = json.load(response)
    share_id = share.get("shareId") or share.get("id")
    check(isinstance(share_id, str) and bool(share_id), "Share response omitted its identifier")
    return share_id


def cache_state(page) -> dict:
    return page.evaluate("""async () => {
      const database = await new Promise((resolve, reject) => {
        const request = indexedDB.open('lanparcel-share-downloads', 1);
        request.onsuccess = () => resolve(request.result);
        request.onerror = () => reject(request.error);
      });
      try {
        const transaction = database.transaction(['transfers', 'chunks'], 'readonly');
        const transfers = transaction.objectStore('transfers').getAll();
        const chunks = transaction.objectStore('chunks').getAllKeys();
        return await new Promise((resolve, reject) => {
          transaction.oncomplete = () => resolve({transfers: transfers.result, chunks: chunks.result.length});
          transaction.onerror = () => reject(transaction.error);
          transaction.onabort = () => reject(transaction.error);
        });
      } finally {
        database.close();
      }
    }""")


def wait_progress(page, minimum: int = 0) -> None:
    page.wait_for_function("""({selector, minimum}) => {
      const progress = document.querySelector(selector);
      return progress && progress.value > minimum && progress.value < 100;
    }""", arg={"selector": PROGRESS, "minimum": minimum}, timeout=30_000)
    check(page.locator(PROGRESS).is_visible(), "Download progress is hidden")


def throttle(session, enabled: bool, offline: bool = False) -> None:
    session.send("Network.emulateNetworkConditions", {
        "offline": offline,
        "latency": 30 if enabled else 0,
        "downloadThroughput": 4 * 1024 * 1024 if enabled else -1,
        "uploadThroughput": -1,
        "connectionType": "ethernet",
    })


def browser_smoke(browser, origin: str, share_id: str, backend: str, temporary: Path, expected_hash: str) -> None:
    context = browser.new_context(accept_downloads=True)
    page = context.new_page()
    page.set_default_timeout(30_000)
    session = context.new_cdp_session(page)
    session.send("Network.enable")
    throttle(session, True)
    download_path = f"/api/public-share/{share_id}/download/0"
    ranges: list[dict] = []
    errors: list[str] = []
    induced_failures: list[str] = []
    expected_network_messages: list[str] = []
    interrupting = False

    def console_message(message) -> None:
        if message.type != "error":
            return
        expected = (
            interrupting
            and urlsplit(message.location.get("url", "")).path == download_path
            and message.text == "Failed to load resource: net::ERR_INTERNET_DISCONNECTED"
        )
        if expected:
            expected_network_messages.append(message.text)
        else:
            errors.append(f"console.error {message.text}")

    def requested(request) -> None:
        if urlsplit(request.url).path == download_path and request.headers.get("range"):
            ranges.append(request.headers)

    def failed(request) -> None:
        if interrupting and urlsplit(request.url).path == download_path:
            induced_failures.append(request.failure or "")

    page.on("console", console_message)
    page.on("pageerror", lambda error: errors.append(f"pageerror {error}"))
    page.on("request", requested)
    page.on("requestfailed", failed)
    page.on("response", lambda response: errors.append(f"HTTP {response.status} {urlsplit(response.url).path}") if response.status >= 500 else None)
    try:
        page.goto(f"{origin}/s/{share_id}", wait_until="networkidle")
        check(page.locator(START).is_visible(), "Resumable download action is missing")
        secure = page.evaluate("window.isSecureContext")
        check(secure == (backend == "opfs"), f"Unexpected secure context for {backend}")
        page.locator(START).click()
        wait_progress(page)
        first = cache_state(page)["transfers"][0]
        check(first["backend"] == backend, f"Expected {backend} storage, got {first['backend']}")
        check(0 < first["offset"] < FIXTURE_SIZE, "The initial progress was not persisted")
        interrupting = True
        context.set_offline(True)
        throttle(session, False, offline=True)
        page.locator(f"{ROW} .share-file-resumable-status.is-error").wait_for(timeout=10_000)
        check(bool(induced_failures), "The offline interruption did not fail a real HTTP request")
        check(all(value == "net::ERR_INTERNET_DISCONNECTED" for value in induced_failures), "Unexpected interruption failure")
        failed_offset = cache_state(page)["transfers"][0]["offset"]
        check(0 < failed_offset < FIXTURE_SIZE, "Network failure discarded the saved prefix")
        check(page.locator(START).inner_text() == "继续下载", "Continue is unavailable after network failure")
        context.set_offline(False)
        interrupting = False
        throttle(session, True)
        before_continue = len(ranges)
        failed_percent = page.locator(PROGRESS).evaluate("element => element.value")
        page.locator(START).click()
        wait_progress(page, failed_percent)
        continued = cache_state(page)["transfers"][0]
        check(continued["offset"] > failed_offset, "Continue did not persist additional bytes")
        check(int(ranges[before_continue]["range"].split("=")[1].split("-")[0]) == failed_offset, "Continue requested an incorrect byte offset")
        page.reload(wait_until="networkidle")
        page.get_by_role("button", name="继续下载", exact=True).wait_for()
        persisted = cache_state(page)["transfers"][0]
        check(continued["offset"] <= persisted["offset"] < FIXTURE_SIZE, "Reload lost the saved prefix")
        check(page.locator(PROGRESS).is_visible(), "Reload did not restore visible progress")
        before_reload_resume = len(ranges)
        throttle(session, False)
        with page.expect_download(timeout=60_000) as download_info:
            page.locator(START).click()
        resumed = download_info.value
        resumed_path = temporary / f"{backend}-resumed.bin"
        resumed.save_as(resumed_path)
        check(resumed.failure() is None, "The resumed browser save failed")
        check(resumed.suggested_filename == FIXTURE_NAME, "Resumed download filename changed")
        check(sha256(resumed_path) == expected_hash, "Resumed browser file SHA-256 differs from the source")
        resumed_request = ranges[before_reload_resume]
        check(int(resumed_request["range"].split("=")[1].split("-")[0]) == persisted["offset"], "Reload resume requested an incorrect byte offset")
        check(bool(resumed_request.get("if-range")), "Reload resume omitted its validator")
        check(page.locator(PROGRESS).evaluate("element => element.value") == 100, "Completion progress is not 100 percent")
        with page.expect_download() as download_info:
            page.locator(ROW).get_by_role("link", name=f"下载 {FIXTURE_NAME}", exact=True).click()
        ordinary = download_info.value
        ordinary_path = temporary / f"{backend}-ordinary.bin"
        ordinary.save_as(ordinary_path)
        check(ordinary.failure() is None and sha256(ordinary_path) == expected_hash, "Ordinary browser download differs from the source")
        page.locator(CLEAR).click()
        page.locator(CLEAR).wait_for(state="detached")
        cleared = cache_state(page)
        check(not cleared["transfers"] and cleared["chunks"] == 0, "Clear left cached transfer data")
        if backend == "opfs":
            remaining = page.evaluate("""async () => {
              const root = await navigator.storage.getDirectory();
              const directory = await root.getDirectoryHandle('lanparcel-share-downloads');
              const entries = [];
              for await (const name of directory.keys()) entries.push(name);
              return entries;
            }""")
            check(not remaining, "Clear left an OPFS partial file")
        page.reload(wait_until="networkidle")
        page.get_by_role("button", name="分片下载", exact=True).wait_for()
        check(page.locator(PROGRESS).count() == 0, "Cleared progress returned after reload")
        check(not errors, " | ".join(errors))
        print(f"PASS {backend}: offline failure, continue, reload Range={persisted['offset']}, SHA-256, ordinary download, clear, zero console.error/pageerror/HTTP5xx; expected offline diagnostics={len(expected_network_messages)}")
    finally:
        context.close()


def main() -> None:
    executable = chromium_path()
    with tempfile.TemporaryDirectory(prefix="lanparcel-resumable-browser-") as temporary_name:
        temporary = Path(temporary_name)
        share_directory = temporary / "share"
        share_directory.mkdir()
        source = share_directory / FIXTURE_NAME
        block = bytes(range(251)) * 4096
        with source.open("wb") as stream:
            remaining = FIXTURE_SIZE
            while remaining:
                written = stream.write(block[:remaining])
                remaining -= written
        source_hash = sha256(source)
        source_stat = source.stat()
        binary = temporary / "lanparcel"
        subprocess.run(["go", "build", "-o", str(binary), "."], cwd=REPOSITORY_ROOT, check=True)
        with serve(binary, share_directory) as (base_url, token):
            share_id = create_share(base_url, token)
            with sync_playwright() as playwright:
                browser = playwright.chromium.launch(
                    executable_path=executable,
                    headless=True,
                    args=["--no-sandbox", "--no-proxy-server", "--host-resolver-rules=MAP lanparcel.test 127.0.0.1"],
                )
                try:
                    browser_smoke(browser, base_url, share_id, "opfs", temporary, source_hash)
                    lan_origin = f"http://lanparcel.test:{urlsplit(base_url).port}"
                    browser_smoke(browser, lan_origin, share_id, "idb", temporary, source_hash)
                finally:
                    browser.close()
        check(source.stat().st_size == source_stat.st_size and source.stat().st_mtime_ns == source_stat.st_mtime_ns, "Browser downloads changed the source file metadata")
        check(sha256(source) == source_hash, "Browser downloads changed the source file contents")
    print("LanParcel resumable download browser smoke passed.")


if __name__ == "__main__":
    main()
