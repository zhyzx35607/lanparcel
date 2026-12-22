#!/usr/bin/env python3
"""Exercise file upload, public sharing, and QR-code decoding end to end."""

from __future__ import annotations

import base64
import json
import os
import queue
import re
import subprocess
import sys
import tempfile
import threading
import time
from email.message import Message
from pathlib import Path
from urllib.error import HTTPError, URLError
from urllib.parse import parse_qs, urlsplit
from urllib.request import Request, urlopen


REPOSITORY_ROOT = Path(__file__).resolve().parent.parent
STARTUP_TIMEOUT_SECONDS = 15
REQUEST_TIMEOUT_SECONDS = 15
ACCESS_URL_PATTERN = re.compile(
    r"访问地址：(http://127\.0\.0\.1:\d+/\?token=[^\s]+)"
)
PNG_SIGNATURE = b"\x89PNG\r\n\x1a\n"
REDACTION_SECRETS: set[str] = set()


class SmokeCheckError(RuntimeError):
    """Raised when an end-to-end smoke check fails."""


def redact(value: str, secrets: tuple[str, ...] = ()) -> str:
    for secret in (*REDACTION_SECRETS, *secrets):
        if secret:
            value = value.replace(secret, "[redacted share URL]")
    value = re.sub(
        r"(/(?:s|api/(?:share|public-share))/)[^/?#\s]+",
        r"\1[redacted]",
        value,
    )
    return re.sub(r"([?&]token=)[^\s&#]+", r"\1[redacted]", value)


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
    if result.returncode != 0:
        details = redact((result.stdout or "") + (result.stderr or "")).strip()
        raise SmokeCheckError(f"Go build failed{':\n' + details if details else ''}")


def _read_server_output(
    process: subprocess.Popen[str], lines: queue.Queue[str | None], output: list[str]
) -> None:
    stream = process.stdout
    if stream is None:
        lines.put(None)
        return
    try:
        for line in stream:
            output.append(line)
            lines.put(line)
    finally:
        lines.put(None)


def start_server(
    binary_path: Path, share_directory: Path, launch_directory: Path
) -> tuple[subprocess.Popen[str], str, list[str]]:
    try:
        process = subprocess.Popen(
            [str(binary_path), "serve", "--dir", str(share_directory), "--port", "0"],
            cwd=launch_directory,
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            text=True,
            bufsize=1,
        )
    except OSError as error:
        raise SmokeCheckError(f"could not start server: {error}") from error

    lines: queue.Queue[str | None] = queue.Queue()
    output: list[str] = []
    threading.Thread(
        target=_read_server_output, args=(process, lines, output), daemon=True
    ).start()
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
                return process, match.group(1), output
        details = redact("".join(output)).strip()
        suffix = f":\n{details}" if details else ""
        raise SmokeCheckError(f"server failed to start{suffix}")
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
        response_body = error.read()
        raise SmokeCheckError(
            redact(
                f"HTTP {error.code} for {url}: "
                f"{response_body.decode('utf-8', errors='replace').strip()}"
            )
        ) from error
    except (OSError, URLError) as error:
        raise SmokeCheckError(redact(f"request failed for {method} {url}: {error}")) from error


def multipart_file_body(field_name: str, file_name: str, content: bytes) -> tuple[str, bytes]:
    boundary = "----lanparcel-smoke-share-qr"
    header = (
        f"--{boundary}\r\n"
        f'Content-Disposition: form-data; name="{field_name}"; filename="{file_name}"\r\n'
        "Content-Type: application/octet-stream\r\n"
        "\r\n"
    ).encode("ascii")
    footer = f"\r\n--{boundary}--\r\n".encode("ascii")
    return f"multipart/form-data; boundary={boundary}", header + content + footer


def parse_upload_response(
    response_body: bytes, base_url: str, expected_name: str, expected_size: int
) -> tuple[str, str, str, str]:
    try:
        response = json.loads(response_body)
    except json.JSONDecodeError as error:
        raise SmokeCheckError(f"upload response was not valid JSON: {error}") from error

    share_id = response.get("shareId")
    share_url = response.get("shareURL")
    short_url = response.get("shortURL")
    qr_url = response.get("qrURL")
    files = response.get("files")
    check(isinstance(share_id, str) and bool(share_id), "upload response omitted shareId")
    check(
        all(isinstance(value, str) and value for value in (share_url, short_url, qr_url)),
        "upload response omitted share, short, or QR URL",
    )
    check(share_url == short_url, "shareURL and shortURL do not agree")
    check(isinstance(files, list) and len(files) == 1, "upload response did not include one file")
    uploaded_file = files[0]
    check(
        uploaded_file.get("name") == expected_name
        and uploaded_file.get("size") == expected_size,
        "upload response file metadata does not match the source",
    )

    base = urlsplit(base_url)
    short = urlsplit(short_url)
    qr = urlsplit(qr_url)
    check(
        (short.scheme, short.netloc, short.path, short.query, short.fragment)
        == (base.scheme, base.netloc, f"/s/{share_id}", "", ""),
        "shortURL does not point to this service's public share page",
    )
    check(
        (qr.scheme, qr.netloc, qr.path, qr.query, qr.fragment)
        == (base.scheme, base.netloc, f"/api/share/{share_id}/qr.png", "", ""),
        "qrURL does not point to this service's public QR endpoint",
    )
    return share_id, share_url, short_url, qr_url


def verify_public_page(short_url: str, base_url: str) -> None:
    status, headers, body = http_request(short_url)
    check(status == 200, f"public share page returned HTTP {status}")
    check(headers.get_content_type() == "text/html", "public share page was not HTML")
    page = body.decode("utf-8")
    required_markers = (
        'id="public-share-url"',
        'id="copy-public-share"',
        'id="public-share-qr"',
        'src="/share.js"',
    )
    check(
        all(marker in page for marker in required_markers),
        "public share page is missing its link, copy, QR, or script element",
    )

    script_status, script_headers, script_body = http_request(f"{base_url}/share.js")
    check(script_status == 200, f"share.js returned HTTP {script_status}")
    check(
        script_headers.get_content_type() in {"text/javascript", "application/javascript"},
        "share.js was not JavaScript",
    )
    script = script_body.decode("utf-8")
    script_markers = (
        "$('#public-share-url').value = shortURL;",
        "await navigator.clipboard.writeText(input.value);",
        "$('#copy-public-share').addEventListener('click', copyLink);",
    )
    check(
        all(marker in script for marker in script_markers),
        "share.js does not populate and copy the short link",
    )


def decode_qr(qr_path: Path) -> str:
    decoder_path = qr_path.with_name("decode-qr.go")
    decoder_path.write_text(
        """package main

import (
    "image/png"
    "os"

    "github.com/makiuchi-d/gozxing"
    qrreader "github.com/makiuchi-d/gozxing/qrcode"
)

func main() {
    file, err := os.Open(os.Args[1])
    if err != nil {
        panic(err)
    }
    defer file.Close()

    image, err := png.Decode(file)
    if err != nil {
        panic(err)
    }
    bounds := image.Bounds()
    width, height := bounds.Dx(), bounds.Dy()
    pixels := make([]int, width*height)
    for y := 0; y < height; y++ {
        for x := 0; x < width; x++ {
            r, g, b, _ := image.At(x+bounds.Min.X, y+bounds.Min.Y).RGBA()
            pixels[y*width+x] = int((r>>8)<<16 | (g>>8)<<8 | b>>8)
        }
    }
    bitmap, err := gozxing.NewBinaryBitmap(gozxing.NewHybridBinarizer(
        gozxing.NewRGBLuminanceSource(width, height, pixels),
    ))
    if err != nil {
        panic(err)
    }
    decoded, err := qrreader.NewQRCodeReader().Decode(bitmap, nil)
    if err != nil {
        panic(err)
    }
    if _, err := os.Stdout.WriteString(decoded.GetText() + "\\n"); err != nil {
        panic(err)
    }
}
""",
        encoding="utf-8",
    )
    try:
        result = subprocess.run(
            ["go", "run", str(decoder_path), str(qr_path)],
            cwd=REPOSITORY_ROOT,
            capture_output=True,
            text=True,
            check=False,
        )
    except OSError as error:
        raise SmokeCheckError(f"could not run QR decoder: {error}") from error
    if result.returncode != 0:
        details = redact((result.stdout or "") + (result.stderr or "")).strip()
        raise SmokeCheckError(f"QR image could not be decoded{':\n' + details if details else ''}")
    return result.stdout.strip()


def verify_browser_share(
    base_url: str,
    short_url: str,
    expected_name: str,
    expected_content: bytes,
    screenshot_path: Path,
    download_path: Path,
) -> dict[str, object]:
    environment = os.environ.copy()
    environment.update(
        {
            "LANPARCEL_SMOKE_BASE_URL": base_url,
            "LANPARCEL_SMOKE_SHORT_URL": short_url,
            "LANPARCEL_SMOKE_EXPECTED_NAME": expected_name,
            "LANPARCEL_SMOKE_EXPECTED_CONTENT": base64.b64encode(
                expected_content
            ).decode("ascii"),
            "LANPARCEL_SMOKE_QR_SCREENSHOT": str(screenshot_path),
            "LANPARCEL_SMOKE_DOWNLOAD_PATH": str(download_path),
        }
    )
    try:
        result = subprocess.run(
            ["node", "scripts/verify-share-qr-browser.mjs"],
            cwd=REPOSITORY_ROOT,
            env=environment,
            capture_output=True,
            text=True,
            timeout=90,
            check=False,
        )
    except (OSError, subprocess.TimeoutExpired) as error:
        raise SmokeCheckError(f"could not complete browser verification: {error}") from error

    if result.returncode != 0:
        details = redact(
            (result.stdout or "") + (result.stderr or ""), (short_url,)
        ).strip()
        raise SmokeCheckError(
            f"browser verification failed{':\n' + details if details else ''}"
        )
    try:
        report = json.loads(result.stdout)
    except json.JSONDecodeError as error:
        raise SmokeCheckError("browser verification returned invalid JSON") from error
    check(
        isinstance(report, dict)
        and report.get("sharePage") == "opened"
        and report.get("displayedAddress") == "matches current share URL"
        and report.get("clipboardAddress") == "matches current share URL"
        and report.get("qrScreenshot") == "captured"
        and report.get("qrFailureFallback") == "address remains visible and copyable"
        and report.get("fileList") == "one uploaded file shown"
        and report.get("download") == "matches uploaded file",
        "browser verification did not confirm all expected results",
    )
    return report


def verify_public_share(
    base_url: str,
    share_id: str,
    expected_name: str,
    expected_content: bytes,
    short_url: str,
    qr_url: str,
) -> None:
    status, headers, body = http_request(f"{base_url}/api/public-share/{share_id}")
    check(status == 200, f"public share details returned HTTP {status}")
    check(
        headers.get_content_type() == "application/json",
        "public share details were not JSON",
    )
    try:
        response = json.loads(body)
    except json.JSONDecodeError as error:
        raise SmokeCheckError(f"public share details were not valid JSON: {error}") from error

    check(
        response.get("id") == share_id and response.get("shareId") == share_id,
        "public share details returned the wrong share id",
    )
    check(response.get("url") == short_url, "public share details returned the wrong url")
    check(
        response.get("shareURL") == short_url,
        "public share details returned the wrong shareURL",
    )
    check(
        response.get("shortURL") == short_url,
        "public share details returned the wrong shortURL",
    )
    check(response.get("qrURL") == qr_url, "public share details returned the wrong qrURL")
    files = response.get("files")
    check(
        isinstance(files, list) and len(files) == 1,
        "public share details did not include exactly one file",
    )
    shared_file = files[0]
    check(
        shared_file.get("name") == expected_name
        and shared_file.get("size") == len(expected_content),
        "public share details file metadata does not match the source",
    )

    download_url = shared_file.get("downloadURL")
    parsed_download_url = urlsplit(download_url if isinstance(download_url, str) else "")
    expected_path = f"/api/public-share/{share_id}/download/0"
    check(
        not parsed_download_url.scheme
        and not parsed_download_url.netloc
        and parsed_download_url.path == expected_path
        and not parsed_download_url.query
        and not parsed_download_url.fragment,
        "public share download URL is invalid",
    )
    download_status, _, downloaded_content = http_request(base_url + parsed_download_url.path)
    check(download_status == 200, f"anonymous share download returned HTTP {download_status}")
    check(
        downloaded_content == expected_content,
        "downloaded file content differs from the uploaded file",
    )


def run_smoke_check(temp_directory: Path) -> None:
    share_directory = temp_directory / "share"
    launch_directory = temp_directory / "runtime"
    share_directory.mkdir()
    launch_directory.mkdir()
    binary_path = temp_directory / "lanparcel"
    build_server(binary_path)
    process: subprocess.Popen[str] | None = None
    try:
        process, access_url, _ = start_server(
            binary_path, share_directory, launch_directory
        )
        access = urlsplit(access_url)
        base_url = f"{access.scheme}://{access.netloc}"
        token = parse_qs(access.query).get("token", [""])[0]
        check(token != "", "server startup did not provide an access token")

        status, _, _ = http_request(
            base_url + "/",
            headers={"X-Lanparcel-Token": token},
        )
        check(status == 200, f"authenticated server health check returned HTTP {status}")

        file_name = "smoke-share-qr.txt"
        file_content = b"Smoke test file for upload, short link, QR, and download.\n"
        content_type, body = multipart_file_body("files", file_name, file_content)
        upload_status, _, upload_body = http_request(
            base_url + "/api/upload",
            method="POST",
            headers={
                "Content-Type": content_type,
                "Content-Length": str(len(body)),
                "X-Lanparcel-Token": token,
            },
            body=body,
        )
        check(upload_status == 201, f"multipart upload returned HTTP {upload_status}")
        share_id, _, short_url, qr_url = parse_upload_response(
            upload_body, base_url, file_name, len(file_content)
        )
        REDACTION_SECRETS.update((share_id, short_url, qr_url))

        verify_public_share(
            base_url, share_id, file_name, file_content, short_url, qr_url
        )

        qr_status, qr_headers, qr_body = http_request(qr_url)
        check(qr_status == 200, f"public QR endpoint returned HTTP {qr_status}")
        check(qr_headers.get_content_type() == "image/png", "QR response was not image/png")
        check(qr_body.startswith(PNG_SIGNATURE), "QR response was not a PNG image")
        qr_path = temp_directory / "share-qr.png"
        qr_path.write_bytes(qr_body)
        try:
            decoded_url = decode_qr(qr_path)
        except SmokeCheckError as error:
            raise SmokeCheckError(f"server-generated QR could not be decoded: {error}") from error
        check(decoded_url == short_url, "QR code does not encode the public short URL")
        verify_public_page(decoded_url, base_url)

        browser_qr_path = temp_directory / "browser-rendered-share-qr.png"
        browser_download_path = temp_directory / file_name
        browser_report = verify_browser_share(
            base_url,
            short_url,
            file_name,
            file_content,
            browser_qr_path,
            browser_download_path,
        )
        try:
            browser_decoded_url = decode_qr(browser_qr_path)
        except SmokeCheckError as error:
            raise SmokeCheckError(f"rendered share-page QR could not be decoded: {error}") from error
        check(
            browser_decoded_url == short_url,
            "rendered browser QR does not encode the current public short URL",
        )

        print(
            json.dumps(
                {
                    "sharePage": "opened from the uploaded short URL",
                    "renderedQRCode": "decoded and matches current share URL",
                    "displayedAddress": browser_report["displayedAddress"],
                    "clipboardAddress": browser_report["clipboardAddress"],
                    "qrFailureFallback": browser_report["qrFailureFallback"],
                    "fileList": browser_report["fileList"],
                    "browserDownload": browser_report["download"],
                    "httpDownload": "matches uploaded file",
                    "shareURL": redact_share_address(short_url),
                    "workbenchToken": "redacted",
                },
                ensure_ascii=False,
                indent=2,
            )
        )
    finally:
        if process is not None:
            stop_server(process)


def main() -> int:
    try:
        with tempfile.TemporaryDirectory(prefix="lanparcel-share-qr.") as directory:
            run_smoke_check(Path(directory))
    except KeyboardInterrupt:
        print("Share QR smoke check interrupted.", file=sys.stderr)
        return 130
    except Exception as error:
        print(f"Share QR smoke check failed: {redact(str(error))}", file=sys.stderr)
        return 1
    return 0


def redact_share_address(value: str) -> str:
    parsed = urlsplit(value)
    return f"{parsed.scheme}://{parsed.netloc}/s/[redacted]"


if __name__ == "__main__":
    raise SystemExit(main())
