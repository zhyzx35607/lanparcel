#!/usr/bin/env python3
import hashlib
import json
import os
import queue
import re
import signal
import subprocess
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from collections import deque
from pathlib import Path
from urllib.parse import urlsplit


ROOT = Path(__file__).resolve().parent.parent
HTTP_TIMEOUT = 15
STARTUP_TIMEOUT = 15
STOP_TIMEOUT = 5
FILENAME = "局域网文件传输冒烟测试.txt"
FILENAME_FALLBACK = "lanparcel-smoke-transfer.txt"
PAYLOAD = "局域网文件传输冒烟样例；内容仅含合成测试数据。\n".encode("utf-8") * 32768
INTERRUPT_AFTER_BYTES = 64 * 1024


def sanitized_output(lines, token=None):
    output = "".join(lines)
    if token:
        output = output.replace(token, "[redacted]")
    output = re.sub(r"访问口令：\S+", "访问口令：[redacted]", output)
    return re.sub(r"(?i)(token=)[^\s&#]+", r"\1[redacted]", output)


def launch_server(binary, share_directory, output_queue, output_lines):
    process = subprocess.Popen(
        [str(binary), "serve", "--dir", str(share_directory), "--port", "0"],
        cwd=ROOT,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
        encoding="utf-8",
        errors="replace",
        bufsize=1,
    )

    def read_output():
        for line in process.stdout:
            output_lines.append(line)
            output_queue.put(line)

    threading.Thread(target=read_output, daemon=True).start()
    return process


def wait_for_server(process, output_queue, output_lines):
    deadline = time.monotonic() + STARTUP_TIMEOUT
    while True:
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise RuntimeError(
                "service startup timed out:\n" + sanitized_output(output_lines)
            )
        try:
            line = output_queue.get(timeout=min(remaining, 0.25))
        except queue.Empty:
            if process.poll() is not None:
                raise RuntimeError(
                    f"service exited with status {process.returncode}:\n"
                    + sanitized_output(output_lines)
                )
            continue

        match = re.search(
            r"访问地址：(http://127\.0\.0\.1:\d+\?token=[^\s]+)", line
        )
        if not match:
            continue
        parsed = urlsplit(match.group(1))
        token = urllib.parse.parse_qs(parsed.query).get("token", [""])[0]
        if parsed.hostname != "127.0.0.1" or not parsed.port or not token:
            raise RuntimeError("service printed an invalid loopback URL")
        return f"{parsed.scheme}://{parsed.netloc}", token


def stop_server(process):
    forced_termination = False
    if process.poll() is None:
        try:
            process.send_signal(signal.SIGTERM)
        except ProcessLookupError:
            pass
        try:
            process.wait(timeout=STOP_TIMEOUT)
        except subprocess.TimeoutExpired:
            forced_termination = True
            process.kill()
            try:
                process.wait(timeout=STOP_TIMEOUT)
            except subprocess.TimeoutExpired as error:
                raise RuntimeError("service did not exit after forced termination") from error
    else:
        process.wait()

    if process.poll() is None:
        raise RuntimeError("service process is still running after cleanup")
    if forced_termination:
        raise RuntimeError("service did not shut down cleanly after SIGTERM")
    if process.returncode != 0:
        raise RuntimeError(f"service exited with status {process.returncode} during shutdown")


def request(opener, url, method="GET", headers=None, body=None):
    req = urllib.request.Request(url, data=body, headers=headers or {}, method=method)
    try:
        with opener.open(req, timeout=HTTP_TIMEOUT) as response:
            return response.status, response.headers, response.read()
    except urllib.error.HTTPError as error:
        detail = error.read(1024).decode("utf-8", errors="replace").strip()
        path = urlsplit(url).path
        raise RuntimeError(
            f"{method} {path} returned HTTP {error.code}"
            + (f": {detail}" if detail else "")
        ) from error
    except urllib.error.URLError as error:
        raise RuntimeError(f"{method} {urlsplit(url).path} failed: {error.reason}") from error


def interrupt_download(opener, url, headers, bytes_to_read):
    req = urllib.request.Request(url, headers=headers, method="GET")
    try:
        response = opener.open(req, timeout=HTTP_TIMEOUT)
    except urllib.error.HTTPError as error:
        detail = error.read(1024).decode("utf-8", errors="replace").strip()
        raise RuntimeError(
            f"GET {urlsplit(url).path} returned HTTP {error.code}"
            + (f": {detail}" if detail else "")
        ) from error
    except urllib.error.URLError as error:
        raise RuntimeError(f"GET {urlsplit(url).path} failed: {error.reason}") from error

    with response:
        if response.status != 200:
            raise RuntimeError(
                f"initial download returned HTTP {response.status}, expected HTTP 200"
            )
        received = response.read(bytes_to_read)
        if len(received) != bytes_to_read:
            raise RuntimeError(
                f"interrupted download yielded {len(received)} bytes, expected {bytes_to_read}"
            )
        return received


def json_response(body, description):
    try:
        value = json.loads(body)
    except (json.JSONDecodeError, UnicodeDecodeError) as error:
        raise RuntimeError(f"{description} returned invalid JSON") from error
    if not isinstance(value, dict):
        raise RuntimeError(f"{description} returned an unexpected JSON value")
    return value


def require_status(status, expected, description):
    if status != expected:
        raise RuntimeError(f"{description} returned HTTP {status}, expected {expected}")


def verify_partial_response(status, headers, body, start, end, total, description):
    require_status(status, 206, description)
    expected_range = f"bytes {start}-{end}/{total}"
    if headers.get("Content-Range") != expected_range:
        raise RuntimeError(f"{description} returned an unexpected Content-Range")
    expected_size = end - start + 1
    if len(body) != expected_size:
        raise RuntimeError(f"{description} returned {len(body)} bytes, expected {expected_size}")
    if headers.get("Content-Length") != str(expected_size):
        raise RuntimeError(f"{description} returned an unexpected Content-Length")


def verify_transfer(base_url, token):
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    upload_boundary = "----LanparcelSmokeBoundary7MA4YWxkTrZu0gW"
    encoded_filename = urllib.parse.quote(FILENAME, safe="")
    multipart_body = (
        f"--{upload_boundary}\r\n"
        f'Content-Disposition: form-data; name="files"; filename="{FILENAME_FALLBACK}"; '
        f"filename*=UTF-8''{encoded_filename}\r\n"
        "Content-Type: application/octet-stream\r\n\r\n"
    ).encode("ascii") + PAYLOAD + f"\r\n--{upload_boundary}--\r\n".encode("ascii")

    status, _, body = request(
        opener,
        f"{base_url}/api/upload",
        method="POST",
        headers={
            "Content-Type": f"multipart/form-data; boundary={upload_boundary}",
            "X-Lanparcel-Token": token,
        },
        body=multipart_body,
    )
    require_status(status, 201, "authenticated upload")
    upload = json_response(body, "authenticated upload")
    share_id = upload.get("shareId")
    files = upload.get("files")
    if not isinstance(share_id, str) or not share_id:
        raise RuntimeError("upload response did not include a share ID")
    if not isinstance(files, list) or len(files) != 1:
        raise RuntimeError("upload response did not include exactly one file")
    uploaded_file = files[0]
    if not isinstance(uploaded_file, dict):
        raise RuntimeError("upload response included invalid file metadata")
    if uploaded_file.get("name") != FILENAME or uploaded_file.get("size") != len(PAYLOAD):
        raise RuntimeError("upload response file metadata did not match the fixture")

    download_path = urllib.parse.urlencode({"path": FILENAME})
    status, _, authenticated_download = request(
        opener,
        f"{base_url}/api/download?{download_path}",
        headers={"X-Lanparcel-Token": token},
    )
    require_status(status, 200, "authenticated download")

    if len(PAYLOAD) <= INTERRUPT_AFTER_BYTES:
        raise RuntimeError("resume fixture must exceed the interrupted response prefix")
    interrupted_download = interrupt_download(
        opener,
        f"{base_url}/api/download?{download_path}",
        headers={"X-Lanparcel-Token": token},
        bytes_to_read=INTERRUPT_AFTER_BYTES,
    )
    resume_status, resume_headers, resumed_chunk = request(
        opener,
        f"{base_url}/api/download?{download_path}",
        headers={
            "X-Lanparcel-Token": token,
            "Range": f"bytes={len(interrupted_download)}-",
        },
    )
    verify_partial_response(
        resume_status,
        resume_headers,
        resumed_chunk,
        len(interrupted_download),
        len(PAYLOAD) - 1,
        len(PAYLOAD),
        "resumed download",
    )
    resumed_download = interrupted_download + resumed_chunk

    status, headers, page = request(opener, f"{base_url}/s/{share_id}")
    require_status(status, 200, "public share page")
    if "text/html" not in headers.get("Content-Type", "").lower():
        raise RuntimeError("public share route did not return an HTML page")
    if not page:
        raise RuntimeError("public share page was empty")

    status, _, metadata_body = request(opener, f"{base_url}/api/public-share/{share_id}")
    require_status(status, 200, "public share metadata")
    metadata = json_response(metadata_body, "public share metadata")
    shared_files = metadata.get("files")
    if metadata.get("shareId") != share_id or not isinstance(shared_files, list) or len(shared_files) != 1:
        raise RuntimeError("public share metadata did not match the uploaded file")
    shared_file = shared_files[0]
    if not isinstance(shared_file, dict):
        raise RuntimeError("public share metadata included invalid file metadata")
    if shared_file.get("name") != FILENAME or shared_file.get("size") != len(PAYLOAD):
        raise RuntimeError("public share metadata did not match the fixture")
    download_url = shared_file.get("downloadURL")
    if not isinstance(download_url, str) or not download_url:
        raise RuntimeError("public share metadata did not include a download URL")
    public_download_url = urllib.parse.urljoin(f"{base_url}/", download_url)
    resolved = urlsplit(public_download_url)
    expected_origin = urlsplit(base_url)
    if (resolved.scheme, resolved.hostname, resolved.port) != (
        expected_origin.scheme,
        expected_origin.hostname,
        expected_origin.port,
    ):
        raise RuntimeError("public share download URL did not resolve to the local service")
    status, _, public_download = request(opener, public_download_url)
    require_status(status, 200, "public share download")

    expected_digest = hashlib.sha256(PAYLOAD).hexdigest()
    for description, downloaded in (
        ("authenticated download", authenticated_download),
        ("resumed download", resumed_download),
        ("public share download", public_download),
    ):
        if len(downloaded) != len(PAYLOAD):
            raise RuntimeError(
                f"{description} size was {len(downloaded)} bytes, expected {len(PAYLOAD)}"
            )
        actual_digest = hashlib.sha256(downloaded).hexdigest()
        if actual_digest != expected_digest:
            raise RuntimeError(f"{description} SHA-256 did not match the fixture")

    return {
        "filename": FILENAME,
        "sizeBytes": len(PAYLOAD),
        "sha256": expected_digest,
        "contentVerified": True,
        "interruptedAfterBytes": len(interrupted_download),
        "resumedBytes": len(resumed_chunk),
        "resumedDownloadVerified": True,
        "authenticatedDownloadVerified": True,
        "publicSharePageAndDownloadVerified": True,
    }


def main():
    with tempfile.TemporaryDirectory(prefix="lanparcel-file-transfer-smoke-") as temp_dir:
        temp_path = Path(temp_dir)
        share_directory = temp_path / "share"
        share_directory.mkdir()
        binary = temp_path / ("lanparcel.exe" if os.name == "nt" else "lanparcel")
        build_env = {**os.environ, "GOCACHE": str(temp_path / "go-build-cache")}
        build = subprocess.run(
            ["go", "build", "-o", str(binary), "."],
            cwd=ROOT,
            env=build_env,
            capture_output=True,
            text=True,
            check=False,
        )
        if build.returncode != 0:
            raise RuntimeError(
                "go build failed:\n" + (build.stdout + build.stderr).strip()
            )
        print("Clean build passed (isolated Go build cache).")

        output_queue = queue.Queue()
        output_lines = deque(maxlen=200)
        process = launch_server(binary, share_directory, output_queue, output_lines)
        try:
            base_url, token = wait_for_server(process, output_queue, output_lines)
            print("Real service started on loopback (access token redacted).")
            try:
                result = verify_transfer(base_url, token)
            except Exception as error:
                diagnostics = sanitized_output(output_lines, token)
                raise RuntimeError(f"{error}\nservice output:\n{diagnostics}") from error
        finally:
            stop_server(process)

    print("File transfer smoke test passed:")
    print(json.dumps(result, ensure_ascii=False, indent=2))


if __name__ == "__main__":
    main()
