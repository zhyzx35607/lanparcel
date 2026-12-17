#!/usr/bin/env bash

set -Eeuo pipefail

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
repository_root=$(cd -- "$script_dir/.." && pwd)

usage() {
  cat <<'USAGE'
用法：bash scripts/smoke_ci_transfer_recovery.sh [选项]

选项：
  --output-dir PATH  保存脱敏验证证据；目录必须为空
  -h, --help         显示帮助

也可通过 LANPARCEL_SMOKE_OUTPUT_DIR 指定证据目录。未指定时，验证完成后
清理全部临时文件；指定后会保留构建、服务、发送端日志、文件副本、SHA-256
比较和重启事件，但不会保留访问口令或带凭据 URL。
USAGE
}

requested_output_directory=${LANPARCEL_SMOKE_OUTPUT_DIR:-}
while (($# > 0)); do
  case $1 in
    --output-dir)
      (($# >= 2)) || { printf '缺少 --output-dir 的路径。\n' >&2; exit 2; }
      requested_output_directory=$2
      shift 2
      ;;
    --output-dir=*)
      requested_output_directory=${1#*=}
      [[ -n "$requested_output_directory" ]] || { printf '--output-dir 路径不能为空。\n' >&2; exit 2; }
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      printf '未知选项：%s\n\n' "$1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

for command_name in go mktemp awk sed grep head cp date; do
  if ! command -v "$command_name" >/dev/null 2>&1; then
    printf '冒烟验证失败：找不到必需命令 %s\n' "$command_name" >&2
    exit 1
  fi
done

if command -v sha256sum >/dev/null 2>&1; then
  checksum_tool=sha256sum
elif command -v shasum >/dev/null 2>&1; then
  checksum_tool=shasum
else
  printf '冒烟验证失败：找不到必需的 SHA-256 命令（sha256sum 或 shasum）\n' >&2
  exit 1
fi

directory_is_empty() {
  local entry
  for entry in "$1"/* "$1"/.[!.]* "$1"/..?*; do
    if [[ -e "$entry" || -L "$entry" ]]; then
      return 1
    fi
  done
  return 0
}

sha256_file() {
  if [[ "$checksum_tool" == sha256sum ]]; then
    sha256sum "$1" | awk '{ print $1 }'
  else
    shasum -a 256 "$1" | awk '{ print $1 }'
  fi
}

temporary_directory=$(mktemp -d "${TMPDIR:-/tmp}/lanparcel-smoke.XXXXXX")
output_directory=''
if [[ -n "$requested_output_directory" ]]; then
  if [[ "$requested_output_directory" = /* ]]; then
    output_directory=$requested_output_directory
  else
    output_directory="$PWD/$requested_output_directory"
  fi
  mkdir -p -- "$output_directory"
  if ! directory_is_empty "$output_directory"; then
    printf '冒烟验证失败：证据目录必须为空：%s\n' "$output_directory" >&2
    rm -rf -- "$temporary_directory"
    exit 2
  fi
fi

server_pid=''
server_log_index=0
server_log=''
server_base=''
server_token=''
failure_message=''

record_event() {
  printf '[%s] %s\n' "$(date -u +'%Y-%m-%dT%H:%M:%SZ')" "$*" >>"$temporary_directory/events.raw.log"
}

stop_server() {
  local pid=${server_pid:-}
  if [[ -z "$pid" ]]; then
    return 0
  fi

  record_event "停止接收服务 #$server_log_index"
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

redact_file() {
  local input_path=$1
  local output_path=$2
  if [[ ! -f "$input_path" ]]; then
    printf '（未生成）\n' >"$output_path"
    return 0
  fi
  sed -E \
    -e '/请在同一局域网内用手机扫描下方二维码，或打开局域网地址：/,/按 Ctrl+C 停止服务。/d' \
    -e 's#(分享目录：).*#\1<临时接收目录>#g' \
    -e 's#https?://[^[:space:]]+\?token=[^[:space:]]+#<带凭据 URL 已脱敏>#g' \
    -e 's#(LANPARCEL_TOKEN=)[^[:space:]]+#\1<已脱敏>#g' \
    -e 's#(访问口令：)[^[:space:]]+#\1<已脱敏>#g' \
    -e 's#(token=)[^[:space:]]+#\1<已脱敏>#g' \
    -e 's#上传编号：[^[:space:]]+#上传编号：<已脱敏>#g' \
    -e 's#上传 [^[:space:]]+：#上传 <已脱敏>：#g' \
    -e 's#上传完成：[^[:space:]]+#上传完成：<已脱敏>#g' \
    "$input_path" >"$output_path"
}

copy_if_exists() {
  local source_path=$1
  local destination_path=$2
  if [[ -f "$source_path" ]]; then
    mkdir -p -- "$(dirname -- "$destination_path")"
    cp -- "$source_path" "$destination_path"
  fi
}

write_evidence() {
  local status=$1
  local raw_path base_path
  mkdir -p -- "$output_directory/files"

  for raw_path in "$temporary_directory"/*.raw.log; do
    [[ -e "$raw_path" ]] || continue
    base_path=$(basename -- "$raw_path" .raw.log)
    redact_file "$raw_path" "$output_directory/$base_path.log"
  done

  if [[ -f "$temporary_directory/hashes.raw.tsv" ]]; then
    {
      printf '传输\t文件名\t发送端 SHA-256\t接收端 SHA-256\t结果\n'
      cat "$temporary_directory/hashes.raw.tsv"
    } >"$output_directory/hashes.tsv"
  else
    printf '传输\t文件名\t发送端 SHA-256\t接收端 SHA-256\t结果\n' >"$output_directory/hashes.tsv"
  fi

  copy_if_exists "$temporary_directory/发送文件-第一次.txt" \
    "$output_directory/files/first-sent-发送文件-第一次.txt"
  copy_if_exists "$temporary_directory/重启后文件-第二次.txt" \
    "$output_directory/files/restart-sent-重启后文件-第二次.txt"
  copy_if_exists "$temporary_directory/receiver/发送文件-第一次.txt" \
    "$output_directory/files/first-received-发送文件-第一次.txt"
  copy_if_exists "$temporary_directory/receiver/重启后文件-第二次.txt" \
    "$output_directory/files/restart-received-重启后文件-第二次.txt"

  {
    if ((status == 0)); then
      printf '结果：通过\n'
    else
      printf '结果：失败（退出码 %d）\n' "$status"
    fi
    if [[ -n "$failure_message" ]]; then
      printf '失败原因：%s\n' "$failure_message"
    fi
    printf '验证内容：真实 CLI 发送端、真实服务接收端、中文文件名、SHA-256、同一 --dir 重启后再次传输。\n'
    printf '证据已脱敏：访问口令、带 token 的 URL、二维码和上传编号未保留。\n'
  } >"$output_directory/summary.txt"
}

cleanup() {
  local status=$?
  trap - EXIT HUP INT TERM
  stop_server || true
  if [[ -n "$output_directory" ]]; then
    if ! write_evidence "$status"; then
      printf '写入脱敏验证证据失败：%s\n' "$output_directory" >&2
      status=1
    fi
  elif ((status != 0)); then
    printf '冒烟验证失败；临时服务输出将在清理时删除。\n' >&2
  fi
  rm -rf -- "$temporary_directory"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

fail() {
  failure_message=$*
  record_event "失败：$failure_message"
  printf '冒烟验证失败：%s\n' "$failure_message" >&2
  exit 1
}

{
  printf '记录时间（UTC）：%s\n' "$(date -u +'%Y-%m-%dT%H:%M:%SZ')"
  printf '仓库：Lanparcel\n'
  printf 'Go：'; go version
  if command -v git >/dev/null 2>&1; then
    printf 'Git：'; git --version
  fi
  printf 'Bash：'; bash --version | head -n 1
  printf 'SHA-256 工具：%s\n' "$checksum_tool"
} >"$temporary_directory/tool-versions.raw.log"
record_event '开始真实文件传输与重启恢复验证'

binary_path="$temporary_directory/lanparcel"
receiver_directory="$temporary_directory/receiver"
mkdir -p -- "$receiver_directory"

record_event '构建真实 Lanparcel 可执行程序'
if ! go build -o "$binary_path" "$repository_root" >"$temporary_directory/build.raw.log" 2>&1; then
  fail '构建 Lanparcel 失败'
fi

first_source="$temporary_directory/发送文件-第一次.txt"
second_source="$temporary_directory/重启后文件-第二次.txt"
printf '第一次传输：中文文件名和文件内容。\n' >"$first_source"
printf '重启以后仍然可以传输：中文文件名和文件内容。\n' >"$second_source"

start_server() {
  server_log_index=$((server_log_index + 1))
  server_log="$temporary_directory/server-$server_log_index.raw.log"
  record_event "启动接收服务 #$server_log_index：serve --dir <同一临时接收目录> --port 0"
  "$binary_path" serve --dir "$receiver_directory" --port 0 >"$server_log" 2>&1 &
  server_pid=$!

  local endpoint=''
  for _ in {1..300}; do
    if [[ -s "$server_log" ]]; then
      endpoint=$(grep -Eo '访问地址：http://127\.0\.0\.1:[0-9]+/?\?token=[^[:space:]]+' "$server_log" \
        | head -n 1 | sed 's/^访问地址：//' || true)
      if [[ -n "$endpoint" ]]; then
        break
      fi
    fi
    if ! kill -0 "$server_pid" 2>/dev/null; then
      wait "$server_pid" 2>/dev/null || true
      server_pid=''
      fail '服务启动时提前退出'
    fi
    sleep 0.1
  done

  [[ -n "$endpoint" ]] || fail '等待服务地址超时'
  server_base=${endpoint%%\?*}
  server_base=${server_base%/}
  server_token=${endpoint#*\?token=}
  [[ -n "$server_base" && -n "$server_token" ]] || fail '服务地址缺少必要参数'
  record_event "接收服务 #$server_log_index 已监听；访问地址凭据仅用于本次进程通信"
}

upload_and_verify() {
  local source_path=$1
  local label=$2
  local cli_log="$temporary_directory/upload-$label.raw.log"
  local state_directory="$temporary_directory/state-$label"
  local received_path="$receiver_directory/$(basename -- "$source_path")"
  local expected_hash
  local actual_hash

  record_event "$label：发送端执行 transfer upload（中文文件名）"
  if ! (
    cd -- "$repository_root"
    LANPARCEL_URL="$server_base" \
      LANPARCEL_TOKEN="$server_token" \
      go run . transfer upload "$source_path" --state-dir "$state_directory"
  ) >"$cli_log" 2>&1; then
    fail "$label CLI 上传失败"
  fi

  [[ -f "$received_path" ]] || fail "$label 上传文件没有落盘"

  expected_hash=$(sha256_file "$source_path")
  actual_hash=$(sha256_file "$received_path")
  [[ "$expected_hash" == "$actual_hash" ]] || \
    fail "$label 接收文件 SHA-256 不匹配"
  printf '%s\t%s\t%s\t%s\t匹配\n' \
    "$label" "$(basename -- "$source_path")" "$expected_hash" "$actual_hash" \
    >>"$temporary_directory/hashes.raw.tsv"
  mkdir -p -- "$temporary_directory/files/$label"
  cp -- "$source_path" "$temporary_directory/files/$label/sent-$(basename -- "$source_path")"
  cp -- "$received_path" "$temporary_directory/files/$label/received-$(basename -- "$source_path")"
  record_event "$label：发送端与接收端 SHA-256 一致，文件已落盘"
  printf '%s CLI 传输成功：%s (SHA-256 %s)\n' "$label" "$(basename -- "$source_path")" "$expected_hash"
}

start_server
upload_and_verify "$first_source" first
stop_server
record_event '按 README 使用同一 --dir 重启接收服务'
start_server
upload_and_verify "$second_source" restart

record_event '完成真实传输与重启恢复验证'
printf 'Lanparcel 传输和重启恢复冒烟验证通过。\n'
