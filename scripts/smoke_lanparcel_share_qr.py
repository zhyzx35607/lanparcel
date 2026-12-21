#!/usr/bin/env python3
"""Smoke-test a real Lanparcel LAN share page and its QR code."""

from __future__ import annotations

import json
import re
import subprocess
import sys
import tempfile
import time
from pathlib import Path
from urllib.error import HTTPError, URLError
from urllib.parse import parse_qs, urlsplit, urlunsplit
from urllib.request import Request, urlopen


REPOSITORY_ROOT = Path(__file__).resolve().parent.parent
STARTUP_TIMEOUT_SECONDS = 20
REQUEST_TIMEOUT_SECONDS = 10
ACCESS_URL_PATTERN = re.compile(r"访问地址：(http://127\.0\.0\.1:\d+/\?token=[^\s]+)")
LAN_URL_PATTERN = re.compile(r"局域网地址：(http://[^\s]+)")
PNG_SIGNATURE = b"\x89PNG\r\n\x1a\n"


class SmokeCheckError(RuntimeError):
    pass


def check(condition: bool, message: str) -> None:
    if not condition:
        raise SmokeCheckError(message)


def request(url: str, *, headers: dict[str, str] | None = None, body: bytes | None = None):
    try:
        with urlopen(Request(url, data=body, headers=headers or {}), timeout=REQUEST_TIMEOUT_SECONDS) as response:
            return response.status, response.headers, response.read()
    except HTTPError as error:
        raise SmokeCheckError(f"HTTP request returned {error.code}") from error
    except (OSError, URLError) as error:
        raise SmokeCheckError(f"HTTP request failed: {error.reason if isinstance(error, URLError) else error}") from error


def server_addresses(log_path: Path, process: subprocess.Popen[bytes]) -> tuple[str, str]:
    deadline = time.monotonic() + STARTUP_TIMEOUT_SECONDS
    while time.monotonic() < deadline:
        output = log_path.read_text(encoding="utf-8", errors="replace")
        access_match = ACCESS_URL_PATTERN.search(output)
        lan_match = LAN_URL_PATTERN.search(output)
        if access_match and lan_match:
            return access_match.group(1), lan_match.group(1)
        if process.poll() is not None:
            break
        time.sleep(0.1)
    raise SmokeCheckError("server did not print its loopback and LAN addresses")


def stop_server(process: subprocess.Popen[bytes]) -> None:
    if process.poll() is not None:
        return
    process.terminate()
    try:
        process.wait(timeout=5)
    except subprocess.TimeoutExpired:
        process.kill()
        process.wait(timeout=5)


def multipart_body(file_name: str, content: bytes) -> tuple[str, bytes]:
    boundary = "----lanparcel-lan-share-qr-smoke"
    body = (
        f"--{boundary}\r\n"
        f'Content-Disposition: form-data; name="files"; filename="{file_name}"\r\n'
        "Content-Type: application/octet-stream\r\n\r\n"
    ).encode() + content + f"\r\n--{boundary}--\r\n".encode()
    return f"multipart/form-data; boundary={boundary}", body


def decode_qr(png_path: Path, source_path: Path) -> str:
    source_path.write_text(
        '''package main

import (
    "fmt"
    "image/png"
    "os"

    "github.com/makiuchi-d/gozxing"
    qrreader "github.com/makiuchi-d/gozxing/qrcode"
)

func main() {
    file, err := os.Open(os.Args[1])
    if err != nil { panic(err) }
    defer file.Close()
    image, err := png.Decode(file)
    if err != nil { panic(err) }
    bounds := image.Bounds()
    width, height := bounds.Dx(), bounds.Dy()
    pixels := make([]int, width*height)
    for y := 0; y < height; y++ {
        for x := 0; x < width; x++ {
            red, green, blue, _ := image.At(x+bounds.Min.X, y+bounds.Min.Y).RGBA()
            pixels[y*width+x] = int((red>>8)<<16 | (green>>8)<<8 | blue>>8)
        }
    }
    bitmap, err := gozxing.NewBinaryBitmap(gozxing.NewHybridBinarizer(
        gozxing.NewRGBLuminanceSource(width, height, pixels),
    ))
    if err != nil { panic(err) }
    decoded, err := qrreader.NewQRCodeReader().Decode(bitmap, nil)
    if err != nil { panic(err) }
    fmt.Print(decoded.GetText())
}
''',
        encoding="utf-8",
    )
    result = subprocess.run(
        ["go", "run", str(source_path), str(png_path)],
        cwd=REPOSITORY_ROOT,
        capture_output=True,
        text=True,
        check=False,
    )
    if result.returncode != 0:
        raise SmokeCheckError("QR image could not be decoded")
    return result.stdout.strip()


def run_smoke_check(temp_directory: Path) -> None:
    share_directory = temp_directory / "share"
    share_directory.mkdir()
    binary_path = temp_directory / "lanparcel"
    build = subprocess.run(
        ["go", "build", "-o", str(binary_path), "."],
        cwd=REPOSITORY_ROOT,
        capture_output=True,
        text=True,
        check=False,
    )
    if build.returncode != 0:
        raise SmokeCheckError("could not build Lanparcel")

    log_path = temp_directory / "server.log"
    with log_path.open("wb") as log_file:
        process = subprocess.Popen(
            [str(binary_path), "serve", "--dir", str(share_directory), "--port", "0"],
            cwd=REPOSITORY_ROOT,
            stdout=log_file,
            stderr=subprocess.STDOUT,
        )
    try:
        access_url, lan_url = server_addresses(log_path, process)
        access = urlsplit(access_url)
        lan = urlsplit(lan_url)
        token = parse_qs(access.query).get("token", [""])[0]
        check(bool(token), "server startup omitted its access token")
        check(access.port == lan.port, "loopback and LAN addresses use different ports")
        access_origin = f"{access.scheme}://{access.netloc}"

        file_name = "lan-share-qr-smoke.txt"
        content = b"Lanparcel LAN share QR smoke test.\n"
        content_type, upload_body = multipart_body(file_name, content)
        status, _, upload_response = request(
            f"{access_origin}/api/upload",
            headers={
                "Content-Type": content_type,
                "X-Lanparcel-Token": token,
                "Host": lan.netloc,
            },
            body=upload_body,
        )
        check(status == 201, f"file upload returned HTTP {status}")
        try:
            upload = json.loads(upload_response)
        except json.JSONDecodeError as error:
            raise SmokeCheckError("upload response was not valid JSON") from error

        share_id = upload.get("shareId")
        share_url = upload.get("shareURL")
        short_url = upload.get("shortURL")
        qr_url = upload.get("qrURL")
        check(isinstance(share_id, str) and bool(share_id), "upload response omitted shareId")
        check(share_url == short_url, "shareURL and shortURL do not agree")
        expected_share_url = urlunsplit((lan.scheme, lan.netloc, f"/s/{share_id}", "", ""))
        expected_qr_url = urlunsplit((lan.scheme, lan.netloc, f"/api/share/{share_id}/qr.png", "", ""))
        check(short_url == expected_share_url, "share URL does not use the current LAN address")
        check(qr_url == expected_qr_url, "QR URL does not use this share and LAN address")

        page_status, page_headers, page = request(short_url)
        check(page_status == 200, f"public share page returned HTTP {page_status}")
        check(page_headers.get_content_type() == "text/html", "public share page was not HTML")
        check(b'id="public-share-qr"' in page, "public share page omitted its QR image")

        qr_status, qr_headers, qr_png = request(qr_url)
        check(qr_status == 200, f"share QR returned HTTP {qr_status}")
        check(qr_headers.get_content_type() == "image/png", "share QR was not PNG")
        check(qr_png.startswith(PNG_SIGNATURE), "share QR response was not a PNG image")
        qr_path = temp_directory / "share.png"
        qr_path.write_bytes(qr_png)
        decoded_url = decode_qr(qr_path, temp_directory / "decode.go")
        check(decoded_url == short_url, "decoded QR does not match the current LAN share URL")
        print("LAN share page loaded; QR decodes to the current LAN share URL.")
    finally:
        stop_server(process)


def main() -> int:
    try:
        with tempfile.TemporaryDirectory(prefix="lanparcel-lan-share-qr.") as directory:
            run_smoke_check(Path(directory))
    except KeyboardInterrupt:
        print("LAN share QR smoke check interrupted.", file=sys.stderr)
        return 130
    except (OSError, SmokeCheckError, subprocess.SubprocessError) as error:
        print(f"LAN share QR smoke check failed: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
