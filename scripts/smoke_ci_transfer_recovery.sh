#!/usr/bin/env bash

set -Eeuo pipefail

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
repository_root=$(cd -- "$script_dir/.." && pwd)

for command_name in go sha256sum mktemp; do
  if ! command -v "$command_name" >/dev/null 2>&1; then
    printf '冒烟验证失败：找不到必需命令 %s\n' "$command_name" >&2
    exit 1
  fi
done

temporary_directory=$(mktemp -d "${TMPDIR:-/tmp}/lanparcel-smoke.XXXXXX")
server_pid=''
server_log_index=0
server_log=''
server_base=''
server_token=''

stop_server() {
  local pid=${server_pid:-}
  if [[ -z "$pid" ]]; then
    return
  fi

  kill -TERM "$pid" 2>/dev/null || true
  for _ in {1..50}; do
    if ! kill -0 "$pid" 2>/dev/null; then
      break
    fi
    sleep 0.1
  done
  if kill -0 "$pid" 2>/dev/null; then
    kill -KILL "$pid" 2>/dev/null || true
  fi
  wait "$pid" 2>/dev/null || true
  server_pid=''
}

cleanup() {
  local status=$?
  stop_server
  if ((status != 0)); then
    printf '服务输出已保存在临时目录中并将在清理时删除。\n' >&2
  fi
  rm -rf -- "$temporary_directory"
  trap - EXIT
  exit "$status"
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

fail() {
  printf '冒烟验证失败：%s\n' "$*" >&2
  exit 1
}

binary_path="$temporary_directory/lanparcel"
receiver_directory="$temporary_directory/receiver"
mkdir -p -- "$receiver_directory"

if ! go build -o "$binary_path" "$repository_root" >"$temporary_directory/build.log" 2>&1; then
  printf '构建 Lanparcel 失败。\n' >&2
  cat "$temporary_directory/build.log" >&2
  exit 1
fi

first_source="$temporary_directory/发送文件-第一次.txt"
second_source="$temporary_directory/重启后文件-第二次.txt"
printf '第一次传输：中文文件名和文件内容。\n' >"$first_source"
printf '重启以后仍然可以传输：中文文件名和文件内容。\n' >"$second_source"

start_server() {
  server_log_index=$((server_log_index + 1))
  server_log="$temporary_directory/server-$server_log_index.log"
  "$binary_path" serve --dir "$receiver_directory" --port 0 >"$server_log" 2>&1 &
  server_pid=$!

  local endpoint=''
  for _ in {1..300}; do
    if [[ -s "$server_log" ]]; then
      endpoint=$(grep -Eo '访问地址：http://127\.0\.0\.1:[0-9]+\?token=[^[:space:]]+' "$server_log" \
        | head -n 1 | sed 's/^访问地址：//' || true)
      if [[ -n "$endpoint" ]]; then
        break
      fi
    fi
    if ! kill -0 "$server_pid" 2>/dev/null; then
      wait "$server_pid" 2>/dev/null || true
      server_pid=''
      fail "服务启动时提前退出"
    fi
    sleep 0.1
  done

  [[ -n "$endpoint" ]] || fail "等待服务地址超时"
  server_base=${endpoint%%\?*}
  server_token=${endpoint#*\?token=}
  [[ -n "$server_base" && -n "$server_token" ]] || fail "服务地址缺少必要参数"
}

upload_and_verify() {
  local source_path=$1
  local label=$2
  local cli_log="$temporary_directory/upload-$label.log"
  local state_directory="$temporary_directory/state-$label"
  local received_path="$receiver_directory/$(basename -- "$source_path")"
  local expected_hash
  local actual_hash

  if ! (
    cd -- "$repository_root"
    LANPARCEL_URL="$server_base" \
      LANPARCEL_TOKEN="$server_token" \
      go run . transfer upload "$source_path" --state-dir "$state_directory"
  ) >"$cli_log" 2>&1; then
    fail "$label CLI 上传失败"
  fi

  [[ -f "$received_path" ]] || fail "$label 上传文件没有落盘"

  expected_hash=$(sha256sum "$source_path" | awk '{print $1}')
  actual_hash=$(sha256sum "$received_path" | awk '{print $1}')
  [[ "$expected_hash" == "$actual_hash" ]] || \
    fail "$label 接收文件 SHA-256 不匹配（期望 $expected_hash，实际 $actual_hash）"
  printf '%s CLI 传输成功：%s (SHA-256 %s)\n' "$label" "$(basename -- "$source_path")" "$expected_hash"
}

start_server
upload_and_verify "$first_source" first
stop_server

start_server
upload_and_verify "$second_source" restart

printf 'Lanparcel 传输和重启恢复冒烟验证通过。\n'
