#!/usr/bin/env python3
"""Exercise the mobile share QR against a real local LanParcel server.

Prerequisites: Go, Python Playwright, and a Playwright Chromium installation.
For QR decoding, install one of pyzbar plus native ZBar, `zbarimg`, or
opencv-python-headless. The repository's Go gozxing dependency is used as a
last-resort decoder when those optional Python/system decoders are unavailable.
Evidence is intentionally kept under TMPDIR (or the platform temp directory).
"""

from __future__ import annotations

import argparse
import asyncio
import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import time
import traceback
from pathlib import Path
from typing import Any
from urllib.error import HTTPError, URLError
from urllib.request import Request, urlopen
from urllib.parse import parse_qs, urlsplit, urlunsplit


REPOSITORY_ROOT = Path(__file__).resolve().parents[1]
FIXTURE_NAME = "脱敏样本_手机扫码.txt"
FIXTURE_BYTES = "LanParcel 手机扫码冒烟样本。\n不含个人信息，仅供端到端验证。\n".encode()


def redact_url(raw_url: str) -> str:
    parsed = urlsplit(raw_url)
    if not parsed.query:
        return raw_url
    return urlunsplit((parsed.scheme, parsed.netloc, parsed.path, "token=<redacted>", parsed.fragment))


def safe_server_output(raw_output: str) -> str:
    safe_lines: list[str] = []
    for line in raw_output.splitlines():
        if line.startswith("访问口令"):
            safe_lines.append("访问口令：<redacted>")
        elif line.startswith(("访问地址", "局域网地址")):
            match = re.search(r"(https?://\S+)", line)
            if match:
                safe_lines.append(line[: match.start(1)] + redact_url(match.group(1)))
    return "\n".join(safe_lines)


def launch_server(binary: Path, share_dir: Path, extra_args: list[str] | None = None) -> tuple[subprocess.Popen[str], str, str]:
    command = [str(binary), "serve", "--dir", str(share_dir), "--port", "0", *(extra_args or [])]
    process = subprocess.Popen(
        command,
        cwd=REPOSITORY_ROOT,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
        encoding="utf-8",
        errors="replace",
        bufsize=1,
    )
    output: list[str] = []
    loopback_url = ""
    deadline = time.monotonic() + 20
    assert process.stdout is not None

    while time.monotonic() < deadline:
        line = process.stdout.readline()
        if line:
            output.append(line)
            if not loopback_url:
                match = re.search(r"访问地址[：:]\s*(http://\S+)", line)
                if match:
                    loopback_url = match.group(1).strip()
            if loopback_url:
                break
        elif process.poll() is not None:
            break

    if loopback_url:
        while time.monotonic() < deadline and process.poll() is None:
            try:
                with urlopen(loopback_url, timeout=1):
                    return process, loopback_url, "".join(output)
            except (URLError, TimeoutError, OSError):
                time.sleep(0.1)

    if process.poll() is None:
        stop_server(process)
    if process.stdout is not None:
        output.extend(process.stdout.readlines())
    raise RuntimeError(
        "Go 服务未能在 20 秒内输出访问地址并开始响应。\n"
        f"启动命令：{' '.join(command)}\n服务输出：\n{''.join(output)}"
    )


def stop_server(process: subprocess.Popen[str] | None) -> None:
    if process is None or process.poll() is not None:
        return
    process.terminate()
    try:
        process.wait(timeout=5)
    except subprocess.TimeoutExpired:
        process.kill()
        process.wait(timeout=5)


def decode_with_gozxing(image_path: Path, evidence_dir: Path) -> str:
    helper_path = evidence_dir / "qr_decode_helper.go"
    helper_path.write_text(
        '''package main

import (
    "fmt"
    "image"
    _ "image/png"
    "os"

    "github.com/makiuchi-d/gozxing"
    "github.com/makiuchi-d/gozxing/qrcode"
)

func main() {
    file, err := os.Open(os.Args[1])
    if err != nil { panic(err) }
    defer file.Close()
    img, _, err := image.Decode(file)
    if err != nil { panic(err) }
    bounds := img.Bounds()
    width, height := bounds.Dx(), bounds.Dy()
    pixels := make([]int, width*height)
    for y := 0; y < height; y++ {
        for x := 0; x < width; x++ {
            r, g, b, _ := img.At(bounds.Min.X+x, bounds.Min.Y+y).RGBA()
            pixels[y*width+x] = int((r>>8)<<16 | (g>>8)<<8 | b>>8)
        }
    }
    bitmap, err := gozxing.NewBinaryBitmap(gozxing.NewHybridBinarizer(
        gozxing.NewRGBLuminanceSource(width, height, pixels),
    ))
    if err != nil { panic(err) }
    result, err := qrcode.NewQRCodeReader().Decode(bitmap, nil)
    if err != nil { panic(err) }
    fmt.Print(result.GetText())
}
''',
        encoding="utf-8",
    )
    result = subprocess.run(
        ["go", "run", str(helper_path), str(image_path)],
        cwd=REPOSITORY_ROOT,
        capture_output=True,
        text=True,
        timeout=90,
    )
    if result.returncode != 0:
        detail = result.stderr.strip() or result.stdout.strip()
        raise RuntimeError(f"gozxing 无法解码截图：{detail}")
    decoded = result.stdout.strip()
    if not decoded:
        raise RuntimeError("gozxing 返回空二维码内容")
    return decoded


def decode_qr(image_path: Path, evidence_dir: Path) -> tuple[str, str, list[str]]:
    failures: list[str] = []

    try:
        from pyzbar.pyzbar import decode as pyzbar_decode
        from PIL import Image

        symbols = pyzbar_decode(Image.open(image_path))
        if symbols:
            return symbols[0].data.decode("utf-8"), "pyzbar/ZBar", failures
        failures.append("pyzbar/ZBar: 未识别到二维码")
    except ImportError:
        failures.append("pyzbar/ZBar: Python pyzbar 未安装")
    except Exception as error:
        failures.append(f"pyzbar/ZBar: {error}")

    zbarimg = shutil.which("zbarimg")
    if zbarimg:
        result = subprocess.run([zbarimg, "--quiet", "--raw", str(image_path)], capture_output=True, text=True)
        if result.returncode == 0 and result.stdout.strip():
            return result.stdout.strip(), "zbarimg", failures
        failures.append(f"zbarimg: {result.stderr.strip() or result.stdout.strip() or '未识别到二维码'}")
    else:
        failures.append("zbarimg: 命令未安装")

    try:
        import cv2
        import numpy as np

        image = cv2.imdecode(np.frombuffer(image_path.read_bytes(), dtype=np.uint8), cv2.IMREAD_COLOR)
        decoded, points, _ = cv2.QRCodeDetector().detectAndDecode(image)
        if points is not None and decoded:
            return decoded, f"OpenCV {cv2.__version__}", failures
        failures.append("OpenCV: 未识别到二维码")
    except ImportError:
        failures.append("OpenCV: cv2 未安装")
    except Exception as error:
        failures.append(f"OpenCV: {error}")

    try:
        return decode_with_gozxing(image_path, evidence_dir), "Go gozxing (repository dependency)", failures
    except Exception as error:
        failures.append(f"Go gozxing: {error}")

    raise RuntimeError(
        "本机二维码解码失败；没有将图片内容假报为已解码。安装任一解码器后重试："
        "`python -m pip install pyzbar` 并安装系统 ZBar，或安装 `zbarimg`，"
        "或运行 `python -m pip install opencv-python-headless`。\n检查结果：\n- "
        + "\n- ".join(failures)
    )


def check_share_address_authorization(base_url: str) -> dict[str, Any]:
    parsed = urlsplit(base_url)
    endpoint = urlunsplit((parsed.scheme, parsed.netloc, "/api/share-addresses", "", ""))
    try:
        with urlopen(endpoint, timeout=5) as response:
            status_code = response.status
            body = response.read().decode("utf-8", errors="replace")
    except HTTPError as error:
        status_code = error.code
        body = error.read().decode("utf-8", errors="replace")

    expected_message = "访问口令无效或已失效"
    if status_code != 401:
        raise AssertionError(f"未授权的手机地址 API 应返回 HTTP 401，实际为 HTTP {status_code}")
    if expected_message not in body:
        raise AssertionError(f"未授权的手机地址 API 未返回预期中文提示：{body.strip()!r}")
    return {"status": "passed", "httpStatus": status_code, "message": expected_message}


def check_loopback_share_addresses(base_url: str) -> dict[str, Any]:
    parsed = urlsplit(base_url)
    token = parse_qs(parsed.query).get("token", [""])[0]
    if not token:
        raise AssertionError("loopback 服务地址缺少访问口令，无法验证手机地址 API")

    endpoint = urlunsplit((parsed.scheme, parsed.netloc, "/api/share-addresses", "", ""))
    request = Request(endpoint, headers={"X-Lanparcel-Token": token})
    with urlopen(request, timeout=5) as response:
        status_code = response.status
        body = response.read().decode("utf-8", errors="replace")
    if status_code != 200:
        raise AssertionError(f"loopback 手机地址 API 应返回 HTTP 200，实际为 HTTP {status_code}")

    try:
        payload = json.loads(body)
    except json.JSONDecodeError as error:
        raise AssertionError(f"loopback 手机地址 API 返回无效 JSON：{body.strip()!r}") from error
    if not isinstance(payload, dict):
        raise AssertionError("loopback 手机地址 API 响应必须是 JSON 对象")
    if payload.get("listenAddress") != "127.0.0.1":
        raise AssertionError(
            "loopback 手机地址 API 未报告预期监听地址："
            f"{payload.get('listenAddress')!r}"
        )
    if payload.get("mobileAvailable") is not False:
        raise AssertionError(
            "loopback 手机地址 API 应返回 mobileAvailable=false，实际为 "
            f"{payload.get('mobileAvailable')!r}"
        )
    if payload.get("addresses") != []:
        raise AssertionError(
            "loopback 手机地址 API 不应提供可用地址，实际为 "
            f"{payload.get('addresses')!r}"
        )
    return {
        "status": "passed",
        "httpStatus": status_code,
        "listenAddress": payload["listenAddress"],
        "mobileAvailable": payload["mobileAvailable"],
        "addressCount": 0,
    }


async def verify_mobile_address(
    page: Any,
    address_selector: Any,
    expected_option: dict[str, str],
    previous_qr_src: str,
    qr_screenshot: Path,
    evidence_dir: Path,
) -> dict[str, Any]:
    expected_url = expected_option["value"]
    await page.wait_for_function(
        """({ expectedURL, previousQRSource }) => {
          const address = document.querySelector('#mobile-share-url');
          const image = document.querySelector('#mobile-share-qr');
          return address && address.href === expectedURL &&
            address.textContent.trim() === expectedURL && image &&
            image.complete && image.naturalWidth > 0 && image.naturalHeight > 0 &&
            (!previousQRSource || image.currentSrc !== previousQRSource);
        }""",
        arg={"expectedURL": expected_url, "previousQRSource": previous_qr_src},
        timeout=20_000,
    )

    selected_option = await address_selector.locator("option:checked").evaluate(
        "option => ({ value: option.value, label: option.label || option.textContent })"
    )
    qr_url = str(selected_option["value"] or "")
    if qr_url != expected_url:
        raise AssertionError(
            "地址切换后选择器值不匹配："
            f"expected={redact_url(expected_url)!r}, selected={redact_url(qr_url)!r}"
        )

    displayed_address = page.locator("#mobile-share-url")
    displayed_href = (await displayed_address.get_attribute("href") or "").strip()
    displayed_text = (await displayed_address.inner_text()).strip()
    if displayed_href != expected_url or displayed_text != expected_url:
        raise AssertionError(
            "地址切换后显示文本或链接未同步："
            f"expected={redact_url(expected_url)!r}, href={redact_url(displayed_href)!r}, "
            f"text={redact_url(displayed_text)!r}"
        )

    qr = page.locator("#mobile-share-qr")
    qr_source = await qr.evaluate("image => image.currentSrc")
    await qr.screenshot(path=str(qr_screenshot), animations="disabled")
    decoded_url, decoder_name, decoder_failures = decode_qr(qr_screenshot, evidence_dir)
    if decoded_url != expected_url:
        raise AssertionError(
            "地址切换后二维码内容未同步："
            f"expected={redact_url(expected_url)!r}, decoded={redact_url(decoded_url)!r}"
        )

    copy_button = page.locator("#mobile-share-panel").get_by_role("button", name=re.compile("复制"))
    await copy_button.wait_for(state="visible", timeout=10_000)
    await copy_button.click()
    await page.wait_for_function(
        """async expectedURL => {
          try { return await navigator.clipboard.readText() === expectedURL; }
          catch (_) { return false; }
        }""",
        arg=expected_url,
        timeout=5_000,
    )
    copied_url = await page.evaluate("navigator.clipboard.readText()")
    if copied_url != expected_url:
        raise AssertionError(
            "复制链接与当前地址不同："
            f"expected={redact_url(expected_url)!r}, copied={redact_url(copied_url)!r}"
        )

    return {
        "label": str(selected_option["label"]),
        "selectedAddress": redact_url(qr_url),
        "displayedAddress": redact_url(displayed_href),
        "displayedText": redact_url(displayed_text),
        "qrDecodedAddress": redact_url(decoded_url),
        "copiedAddress": redact_url(copied_url),
        "decoder": decoder_name,
        "decoderFallbackAttempts": decoder_failures,
        "qrScreenshot": qr_screenshot.name,
        "qrSource": qr_source,
    }


async def run_smoke(evidence_dir: Path, loopback_check: bool) -> dict[str, Any]:
    try:
        from playwright.async_api import async_playwright
    except ImportError as error:
        raise RuntimeError(
            "缺少 Python Playwright。冷环境依赖：`python -m pip install playwright`，"
            "然后执行 `python -m playwright install chromium`。"
        ) from error

    share_dir = evidence_dir / "share"
    share_dir.mkdir(parents=True, exist_ok=True)
    fixture_path = share_dir / FIXTURE_NAME
    fixture_path.write_bytes(FIXTURE_BYTES)
    expected_sha256 = hashlib.sha256(FIXTURE_BYTES).hexdigest()
    binary_path = evidence_dir / "lanparcel"
    build = subprocess.run(
        ["go", "build", "-o", str(binary_path), "."],
        cwd=REPOSITORY_ROOT,
        capture_output=True,
        text=True,
    )
    if build.returncode != 0:
        raise RuntimeError(f"Go 服务构建失败：\n{build.stderr.strip() or build.stdout.strip()}")

    main_server: subprocess.Popen[str] | None = None
    loopback_server: subprocess.Popen[str] | None = None
    browser = None
    result: dict[str, Any] = {
        "status": "failed",
        "startedAt": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "fixture": FIXTURE_NAME,
        "fixtureBytes": len(FIXTURE_BYTES),
        "fixtureSha256": expected_sha256,
        "evidenceDirectory": str(evidence_dir),
    }
    page_errors: list[str] = []

    try:
        main_server, loopback_url, server_output = launch_server(binary_path, share_dir)
        result["serverStartup"] = safe_server_output(server_output)
        result["ownerURL"] = redact_url(loopback_url)
        result["shareAddressAuthorization"] = check_share_address_authorization(loopback_url)

        async with async_playwright() as playwright:
            try:
                browser = await playwright.chromium.launch(
                    headless=True,
                    executable_path=os.environ.get("PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH") or None,
                )
            except Exception as error:
                raise RuntimeError(
                    "Playwright Chromium 未安装或无法启动。冷环境依赖："
                    "`python -m playwright install chromium`。"
                ) from error

            context = await browser.new_context(
                viewport={"width": 390, "height": 844},
                screen={"width": 390, "height": 844},
                device_scale_factor=2,
                is_mobile=True,
                has_touch=True,
                accept_downloads=True,
            )
            parsed_owner_url = urlsplit(loopback_url)
            owner_origin = f"{parsed_owner_url.scheme}://{parsed_owner_url.netloc}"
            await context.grant_permissions(
                ["clipboard-read", "clipboard-write"], origin=owner_origin
            )
            owner_page = await context.new_page()
            owner_page.on("pageerror", lambda error: page_errors.append(str(error)))
            await owner_page.goto(loopback_url, wait_until="networkidle", timeout=30_000)
            await owner_page.locator("#mobile-share-panel").wait_for(state="visible", timeout=15_000)

            address_selector = owner_page.locator("#mobile-share-address")
            await address_selector.wait_for(state="visible", timeout=15_000)
            address_options = await address_selector.locator("option").evaluate_all(
                "options => options.filter(option => !option.disabled && option.value).map(option => "
                "({ value: option.value, label: option.label || option.textContent.trim() }))"
            )
            unique_addresses = {option["value"] for option in address_options}
            if len(unique_addresses) < 2:
                raise AssertionError(
                    "多地址切换验证需要至少两个真实可用的手机接收地址；"
                    f"服务当前仅返回 {len(unique_addresses)} 个不同地址"
                )

            first_option = address_options[0]
            second_option = next(
                option for option in address_options[1:] if option["value"] != first_option["value"]
            )
            await address_selector.select_option(value=first_option["value"])
            await owner_page.locator("#mobile-share-status").wait_for(state="visible", timeout=10_000)
            initial_address_check = await verify_mobile_address(
                owner_page,
                address_selector,
                first_option,
                "",
                evidence_dir / "rendered-mobile-qr-initial.png",
                evidence_dir,
            )
            await address_selector.select_option(value=second_option["value"])
            switched_address_check = await verify_mobile_address(
                owner_page,
                address_selector,
                second_option,
                initial_address_check["qrSource"],
                evidence_dir / "rendered-mobile-qr.png",
                evidence_dir,
            )
            await owner_page.screenshot(path=str(evidence_dir / "mobile-page.png"), full_page=True, animations="disabled")

            (evidence_dir / "decoded-qr.json").write_text(
                json.dumps(
                    {
                        "initialAddress": initial_address_check,
                        "switchedAddress": switched_address_check,
                    },
                    ensure_ascii=False,
                    indent=2,
                )
                + "\n",
                encoding="utf-8",
            )
            await owner_page.locator("#mobile-share-status").wait_for(state="visible", timeout=10_000)

            visitor_page = await context.new_page()
            visitor_page.on("pageerror", lambda error: page_errors.append(str(error)))
            await visitor_page.goto(second_option["value"], wait_until="networkidle", timeout=30_000)
            file_link = visitor_page.locator(f"#file-rows .row-download[aria-label='下载 {FIXTURE_NAME}']")
            await file_link.wait_for(state="visible", timeout=15_000)
            download_href = await file_link.get_attribute("href")
            if not download_href:
                raise RuntimeError("共享文件行没有真实下载地址")
            async with visitor_page.expect_download(timeout=20_000) as download_info:
                await file_link.click()
            download = await download_info.value
            downloaded_path = evidence_dir / download.suggested_filename
            await download.save_as(str(downloaded_path))
            downloaded_bytes = downloaded_path.read_bytes()
            downloaded_sha256 = hashlib.sha256(downloaded_bytes).hexdigest()
            if downloaded_sha256 != expected_sha256:
                raise AssertionError(
                    f"下载文件 SHA-256 不匹配：expected={expected_sha256}, got={downloaded_sha256}"
                )
            if download.suggested_filename != FIXTURE_NAME:
                raise AssertionError(
                    f"下载文件名不匹配：expected={FIXTURE_NAME!r}, got={download.suggested_filename!r}"
                )

            result.update(
                {
                    "status": "passed",
                    "qrDecoded": True,
                    "addressChecks": [initial_address_check, switched_address_check],
                    "qrMatchesDisplayedAddress": all(
                        check["selectedAddress"] == check["displayedAddress"] == check["qrDecodedAddress"]
                        for check in (initial_address_check, switched_address_check)
                    ),
                    "fileDownload": {
                        "filename": download.suggested_filename,
                        "bytes": len(downloaded_bytes),
                        "sha256": downloaded_sha256,
                        "matchesFixture": downloaded_sha256 == expected_sha256,
                        "downloadHref": redact_url(download_href),
                    },
                    "screenshots": [
                        "mobile-page.png",
                        initial_address_check["qrScreenshot"],
                        switched_address_check["qrScreenshot"],
                    ],
                }
            )

            if loopback_check:
                extra_share = evidence_dir / "loopback-share"
                extra_share.mkdir()
                (extra_share / FIXTURE_NAME).write_bytes(FIXTURE_BYTES)
                try:
                    loopback_server, restricted_url, loopback_output = launch_server(
                        binary_path,
                        extra_share,
                        ["--listen-address", "127.0.0.1"],
                    )
                except RuntimeError as error:
                    raise RuntimeError(
                        "--check-loopback 需要服务支持 `serve --listen-address 127.0.0.1`："
                        f"{error}"
                    ) from error
                loopback_page = await context.new_page()
                loopback_page.on("pageerror", lambda error: page_errors.append(str(error)))
                loopback_api_check = check_loopback_share_addresses(restricted_url)
                await loopback_page.goto(restricted_url, wait_until="networkidle", timeout=30_000)
                await loopback_page.locator("#mobile-share-status").wait_for(state="visible", timeout=10_000)
                loopback_status = (await loopback_page.locator("#mobile-share-status").inner_text()).strip()
                if (
                    "手机" not in loopback_status
                    or not any(phrase in loopback_status for phrase in ("回环", "127.0.0.1", "仅本机"))
                    or not any(phrase in loopback_status for phrase in ("无法", "不能", "不可"))
                ):
                    raise AssertionError(
                        "loopback 服务的手机分享状态未说明该地址无法供手机访问："
                        f"{loopback_status!r}"
                    )
                await loopback_page.screenshot(
                    path=str(evidence_dir / "loopback-warning-page.png"), full_page=True, animations="disabled"
                )
                result["loopbackCheck"] = {
                    "status": "passed",
                    "api": loopback_api_check,
                    "message": loopback_status,
                    "serverStartup": safe_server_output(loopback_output),
                    "screenshot": "loopback-warning-page.png",
                }

            if page_errors:
                raise AssertionError(f"浏览器页面错误：{'; '.join(page_errors)}")
        return result
    finally:
        stop_server(loopback_server)
        stop_server(main_server)
        if browser is not None:
            await browser.close()


def main() -> int:
    parser = argparse.ArgumentParser(description="真实 Go 服务 + 手机视口 + 本机二维码解码冒烟测试")
    parser.add_argument(
        "--check-loopback",
        action="store_true",
        help="额外启动仅监听 127.0.0.1 的服务，验证手机分享状态提示",
    )
    args = parser.parse_args()

    temp_root = os.environ.get("TMPDIR") or None
    evidence_dir = Path(tempfile.mkdtemp(prefix="lanparcel-mobile-qr-", dir=temp_root))
    result: dict[str, Any] = {
        "status": "failed",
        "evidenceDirectory": str(evidence_dir),
        "startedAt": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
    }
    failure = ""
    try:
        result = asyncio.run(run_smoke(evidence_dir, args.check_loopback))
    except Exception as error:
        failure = f"{type(error).__name__}: {error}"
        result.update({"status": "failed", "error": failure, "traceback": traceback.format_exc()})
        print(f"冒烟验证失败：{failure}", file=sys.stderr)
    finally:
        summary_path = evidence_dir / "summary.json"
        summary_path.write_text(json.dumps(result, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
        print(f"Evidence: {evidence_dir}")
        print(f"Summary: {summary_path}")
        print(json.dumps(result, ensure_ascii=False, indent=2))

    return 1 if failure or result.get("status") != "passed" else 0


if __name__ == "__main__":
    raise SystemExit(main())
