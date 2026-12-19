#!/usr/bin/env python3
"""通过真实 CLI 进程验证局域网文件上传和下载。"""

from __future__ import annotations

import hashlib
import os
import re
import shlex
import signal
import stat
import subprocess
import sys
import tempfile
import time
from pathlib import Path
from urllib.parse import urlencode


REPOSITORY_ROOT = Path(__file__).resolve().parent.parent
STARTUP_TIMEOUT_SECONDS = 20
ACCESS_URL_PATTERN = re.compile(
    r"访问地址：(http://127\.0\.0\.1:\d+/?\?token=)([^\s]+)"
)
TOKEN_PATTERN = re.compile(r"([?&]token=)[^\s&#]+", re.IGNORECASE)
ACCESS_CREDENTIAL_PATTERN = re.compile(r"(访问口令：)\S+")


class SmokeError(RuntimeError):
    """表示真实 CLI 传输验证失败。"""


def redact(value: str) -> str:
    value = TOKEN_PATTERN.sub(r"\1[已脱敏]", value)
    return ACCESS_CREDENTIAL_PATTERN.sub(r"\1[已脱敏]", value)


def command_text(command: list[str]) -> str:
    return redact(shlex.join(command))


def run_checked(
    command: list[str], *, env: dict[str, str] | None = None
) -> subprocess.CompletedProcess[str]:
    try:
        result = subprocess.run(
            command,
            cwd=REPOSITORY_ROOT,
            env=env,
            capture_output=True,
            text=True,
            check=False,
        )
    except OSError as error:
        raise SmokeError(
            f"无法启动命令：{command_text(command)}\n关键日志：{error}"
        ) from error
    if result.returncode != 0:
        details = redact((result.stdout or "") + (result.stderr or "")).strip()
        if not details:
            details = "（命令没有输出）"
        raise SmokeError(
            f"命令执行失败：{command_text(command)}\n"
            f"退出码：{result.returncode}\n关键日志：\n{details[-6000:]}"
        )
    return result


def print_process_result(
    label: str, command: list[str], result: subprocess.CompletedProcess[str]
) -> None:
    output = redact((result.stdout or "") + (result.stderr or "")).strip()
    print(f"{label}命令：{command_text(command)}")
    print(f"{label}退出码：{result.returncode}")
    print(f"{label}日志：\n{output or '（stdout/stderr 无输出）'}")


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as source:
        for block in iter(lambda: source.read(1024 * 1024), b""):
            digest.update(block)
    return digest.hexdigest()


def server_output(log_path: Path) -> str:
    try:
        return log_path.read_text(encoding="utf-8", errors="replace")
    except OSError:
        return ""


def server_startup_summary(log_path: Path) -> str:
    relevant_prefixes = ("分享目录：", "访问口令：", "访问地址：", "局域网地址：")
    lines = server_output(log_path).splitlines()
    return "\n".join(line for line in lines if line.startswith(relevant_prefixes))


def stop_server(process: subprocess.Popen[bytes]) -> None:
    if process.poll() is not None:
        return
    process.send_signal(signal.SIGTERM)
    try:
        process.wait(timeout=5)
    except subprocess.TimeoutExpired:
        process.kill()
        process.wait(timeout=5)


def start_server(binary: Path, share_directory: Path, log_path: Path) -> tuple[subprocess.Popen[bytes], str, str]:
    command = [str(binary), "serve", "--dir", str(share_directory), "--port", "0"]
    try:
        log_file = log_path.open("wb")
        process = subprocess.Popen(
            command,
            cwd=REPOSITORY_ROOT,
            stdout=log_file,
            stderr=subprocess.STDOUT,
        )
    except OSError as error:
        raise SmokeError(
            f"无法启动服务命令：{command_text(command)}\n关键日志：{error}"
        ) from error
    finally:
        if "log_file" in locals():
            log_file.close()

    deadline = time.monotonic() + STARTUP_TIMEOUT_SECONDS
    while time.monotonic() < deadline:
        output = server_output(log_path)
        match = ACCESS_URL_PATTERN.search(output)
        if match:
            base_url = match.group(1).removesuffix("/?token=").removesuffix("?token=")
            token = match.group(2)
            return process, base_url.rstrip("/"), token
        if process.poll() is not None:
            raise SmokeError(
                f"服务进程启动失败：{command_text(command)}\n"
                f"退出码：{process.returncode}\n"
                f"关键日志：\n{redact(output).strip() or '（服务没有输出）'}"
            )
        time.sleep(0.1)

    stop_server(process)
    output = redact(server_output(log_path)).strip()
    raise SmokeError(
        f"等待服务启动超时：{command_text(command)}\n"
        f"退出码：{process.returncode}\n"
        f"关键日志：\n{output or '（服务未输出可用访问地址）'}"
    )


def write_fixture(path: Path) -> None:
    size = 4 * 1024 * 1024 + 173
    block = bytes(range(256))
    with path.open("wb") as fixture:
        remaining = size
        while remaining:
            chunk = block[: min(len(block), remaining)]
            fixture.write(chunk)
            remaining -= len(chunk)


def run_smoke() -> None:
    with tempfile.TemporaryDirectory(prefix="lanparcel-cli-transfer-") as temporary_root:
        temporary_directory = Path(temporary_root)
        binary = temporary_directory / "lanparcel"
        receiver_directory = temporary_directory / "receiver"
        receiver_directory.mkdir()
        (receiver_directory / "接收目录").mkdir()
        source = temporary_directory / "命令行 测试#1.bin"
        write_fixture(source)
        source_size_before = source.stat().st_size
        source_hash_before = sha256_file(source)

        build_command = ["go", "build", "-o", str(binary), "."]
        run_checked(build_command)
        print("构建命令通过：go build -o <临时目录>/lanparcel .")

        server_log = temporary_directory / "server.log"
        process, base_url, token = start_server(binary, receiver_directory, server_log)
        try:
            print(f"服务进程已启动：PID {process.pid}")
            print(f"服务启动日志：\n{redact(server_startup_summary(server_log)).strip()}")
            upload_state = temporary_directory / "upload-state"
            upload_env = os.environ.copy()
            upload_env.update({"LANPARCEL_URL": base_url, "LANPARCEL_TOKEN": token})
            upload_command = [
                str(binary),
                "transfer",
                "upload",
                str(source),
                "--dir",
                "接收目录",
                "--state-dir",
                str(upload_state),
            ]
            upload_result = run_checked(upload_command, env=upload_env)
            print_process_result("上传 CLI ", upload_command, upload_result)

            received = receiver_directory / "接收目录" / source.name
            if not received.is_file() or not stat.S_ISREG(received.stat().st_mode):
                raise SmokeError(
                    f"CLI 上传完成但接收文件不存在：{source.name}；"
                    f"服务日志：\n{redact(server_output(server_log)).strip()}"
                )
            received_size = received.stat().st_size
            received_hash = sha256_file(received)
            if received.name != source.name:
                raise SmokeError(f"上传后的文件名不匹配：{received.name}")
            if received_size != source_size_before or received_hash != source_hash_before:
                raise SmokeError(
                    f"接收文件校验失败：文件名={received.name}，大小={received_size}，"
                    f"SHA-256={received_hash}"
                )

            download_output_directory = temporary_directory / "downloads"
            downloaded = download_output_directory / source.name
            relative_path = f"接收目录/{source.name}"
            download_url = f"{base_url}/api/download?{urlencode({'path': relative_path})}"
            download_state = temporary_directory / "download-state"
            download_command = [
                str(binary),
                "transfer",
                "download",
                download_url,
                "--output",
                str(downloaded),
                "--state-dir",
                str(download_state),
            ]
            download_result = run_checked(download_command, env=upload_env)
            print_process_result("下载 CLI ", download_command, download_result)

            downloaded_size = downloaded.stat().st_size if downloaded.is_file() else -1
            downloaded_hash = sha256_file(downloaded) if downloaded.is_file() else "缺失"
            if downloaded.name != source.name:
                raise SmokeError(f"下载文件名不匹配：期望 {source.name}，实际 {downloaded.name}")
            if downloaded_size != source_size_before or downloaded_hash != source_hash_before:
                raise SmokeError(
                    f"下载文件校验失败：文件名={downloaded.name}，大小={downloaded_size}，"
                    f"SHA-256={downloaded_hash}"
                )

            source_size_after = source.stat().st_size
            source_hash_after = sha256_file(source)
            if source_size_after != source_size_before or source_hash_after != source_hash_before:
                raise SmokeError(
                    f"发送源文件发生变化：原大小={source_size_before}，现大小={source_size_after}，"
                    f"原 SHA-256={source_hash_before}，现 SHA-256={source_hash_after}"
                )
            if process.poll() is not None:
                raise SmokeError(
                    f"传输结束前服务进程退出，退出码：{process.returncode}\n"
                    f"关键日志：\n{redact(server_output(server_log)).strip()}"
                )

            print(
                f"发送进程退出码：{upload_result.returncode}；源文件：{source.name}，"
                f"大小 {source_size_before} 字节，SHA-256 {source_hash_before}"
            )
            print(
                f"接收进程状态：PID {process.pid} 在上传期间运行；接收文件：{received.name}，"
                f"大小 {received_size} 字节，SHA-256 {received_hash}"
            )
            print(
                f"下载进程退出码：{download_result.returncode}；下载文件：{downloaded.name}，"
                f"大小 {downloaded_size} 字节，SHA-256 {downloaded_hash}"
            )
            print(
                f"发送源文件未修改：传输前后大小均为 {source_size_before} 字节，"
                f"SHA-256 均为 {source_hash_before}"
            )
        finally:
            stop_server(process)


def main() -> int:
    try:
        run_smoke()
    except SmokeError as error:
        print(f"命令行传输冒烟验证失败：\n{error}", file=sys.stderr)
        return 1
    except OSError as error:
        print(f"命令行传输冒烟验证失败：{error}", file=sys.stderr)
        return 1
    print("命令行真实上传与下载验证通过。")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
