#!/usr/bin/env bash
set -Eeuo pipefail

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
REPOSITORY_ROOT=$(cd -- "$SCRIPT_DIR/.." && pwd)
TEMP_DIR=$(mktemp -d "${TMPDIR:-/tmp}/lanparcel-resumable-smoke.XXXXXX")
SHARE_DIR="$TEMP_DIR/share"
BINARY="$TEMP_DIR/lanparcel"
SERVER_LOG="$TEMP_DIR/server.log"
SERVER_PID=

cleanup() {
  local result=$?
  trap - EXIT INT TERM
  if [[ -n "${SERVER_PID:-}" ]] && kill -0 "$SERVER_PID" 2>/dev/null; then
    kill -TERM "$SERVER_PID" 2>/dev/null || true
    for _ in {1..50}; do
      if ! kill -0 "$SERVER_PID" 2>/dev/null; then
        break
      fi
      sleep 0.1
    done
    if kill -0 "$SERVER_PID" 2>/dev/null; then
      kill -KILL "$SERVER_PID" 2>/dev/null || true
    fi
    wait "$SERVER_PID" 2>/dev/null || true
  fi
  rm -rf -- "$TEMP_DIR"
  exit "$result"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

fail() {
  printf '冒烟验证失败：%s\n' "$*" >&2
  exit 1
}

require_command() {
  command -v "$1" >/dev/null 2>&1 || fail "缺少必需命令：$1"
}

header_value() {
  local header_file=$1
  local header_name=$2
  awk -v wanted="${header_name,,}" '
    BEGIN { FS = ":" }
    tolower($1) == wanted {
      sub(/^[^:]*:[[:space:]]*/, "")
      gsub(/\r/, "")
      value = $0
    }
    END { print value }
  ' "$header_file"
}

require_command go
require_command curl
require_command python3

SIZE_MB=${LANPARCEL_SMOKE_SIZE_MB:-32}
[[ "$SIZE_MB" =~ ^[0-9]+$ ]] || fail 'LANPARCEL_SMOKE_SIZE_MB 必须是整数'
(( SIZE_MB >= 8 && SIZE_MB <= 512 )) || fail 'LANPARCEL_SMOKE_SIZE_MB 必须介于 8 和 512 之间'
SIZE_BYTES=$((SIZE_MB * 1024 * 1024))
FILE_NAME=resumable-smoke.bin
SOURCE_FILE="$TEMP_DIR/$FILE_NAME"
UPLOAD_CHUNK="$TEMP_DIR/upload-chunk.bin"
UPLOAD_RESPONSE="$TEMP_DIR/upload-response.json"
UPLOAD_HEADERS="$TEMP_DIR/upload-headers.txt"
DOWNLOAD_PART="$TEMP_DIR/download-part.bin"
DOWNLOAD_REST="$TEMP_DIR/download-rest.bin"
DOWNLOAD_FILE="$TEMP_DIR/downloaded.bin"
DOWNLOAD_HEADERS="$TEMP_DIR/download-headers.txt"

mkdir -p -- "$SHARE_DIR"
cd -- "$REPOSITORY_ROOT"
printf '构建 Lanparcel...\n'
go build -o "$BINARY" .

"$BINARY" serve --dir "$SHARE_DIR" --port 0 >"$SERVER_LOG" 2>&1 &
SERVER_PID=$!
ACCESS_URL=
for _ in {1..150}; do
  ACCESS_URL=$(sed -nE 's/.*(http:\/\/127\.0\.0\.1:[0-9]+\?token=[^[:space:]]+).*/\1/p' "$SERVER_LOG" | head -n 1 || true)
  if [[ -n "$ACCESS_URL" ]]; then
    break
  fi
  if ! kill -0 "$SERVER_PID" 2>/dev/null; then
    sed -E 's/([?&]token=)[^[:space:]&]*/\1[redacted]/g' "$SERVER_LOG" >&2
    fail '服务启动时提前退出'
  fi
  sleep 0.1
done
[[ -n "$ACCESS_URL" ]] || {
  sed -E 's/([?&]token=)[^[:space:]&]*/\1[redacted]/g' "$SERVER_LOG" >&2
  fail '等待服务启动地址超时'
}
BASE_URL=${ACCESS_URL%%\?*}
TOKEN=${ACCESS_URL#*\?token=}
curl --silent --show-error --fail --max-time 5 \
  -H "X-Lanparcel-Token: $TOKEN" -o /dev/null "$BASE_URL/" \
  || fail '服务启动后健康检查失败'

printf '生成 %s MiB 测试文件...\n' "$SIZE_MB"
python3 - "$SOURCE_FILE" "$SIZE_BYTES" <<'PY'
import os
import sys

destination, remaining = sys.argv[1], int(sys.argv[2])
with open(destination, "wb") as output:
    while remaining:
        block = os.urandom(min(1024 * 1024, remaining))
        output.write(block)
        remaining -= len(block)
PY
SOURCE_SHA256=$(python3 - "$SOURCE_FILE" <<'PY'
import hashlib
import sys

digest = hashlib.sha256()
with open(sys.argv[1], "rb") as source:
    for block in iter(lambda: source.read(1024 * 1024), b""):
        digest.update(block)
print(digest.hexdigest())
PY
)

python3 - "$UPLOAD_RESPONSE" "$FILE_NAME" "$SIZE_BYTES" "$SOURCE_SHA256" <<'PY' >"$TEMP_DIR/create-upload.json"
import json
import sys

_, name, size, sha256 = sys.argv[1:]
print(json.dumps({"name": name, "size": int(size), "sha256": sha256, "path": ""}))
PY
CREATE_STATUS=$(curl --silent --show-error --max-time 15 \
  -H "X-Lanparcel-Token: $TOKEN" \
  -H 'Content-Type: application/json' \
  --data-binary "@$TEMP_DIR/create-upload.json" \
  -o "$UPLOAD_RESPONSE" -w '%{http_code}' \
  "$BASE_URL/api/uploads") || fail '创建续传上传会话时连接失败'
[[ "$CREATE_STATUS" == 201 ]] || fail "创建续传上传会话返回 HTTP $CREATE_STATUS：$(cat "$UPLOAD_RESPONSE")"
readarray -t UPLOAD_METADATA < <(python3 - "$UPLOAD_RESPONSE" <<'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as response:
    value = json.load(response)
print(value.get("id", ""))
print(value.get("offset", ""))
print(value.get("size", ""))
print(value.get("chunkSize", ""))
PY
)
SESSION_ID=${UPLOAD_METADATA[0]:-}
INITIAL_OFFSET=${UPLOAD_METADATA[1]:-}
SESSION_SIZE=${UPLOAD_METADATA[2]:-}
CHUNK_SIZE=${UPLOAD_METADATA[3]:-}
[[ "$SESSION_ID" =~ ^[A-Za-z0-9_-]+$ ]] || fail '上传会话响应缺少有效 id'
[[ "$INITIAL_OFFSET" == 0 && "$SESSION_SIZE" == "$SIZE_BYTES" ]] || fail '上传会话返回的初始 offset 或文件大小不正确'
[[ "$CHUNK_SIZE" =~ ^[0-9]+$ ]] && (( CHUNK_SIZE > 0 && CHUNK_SIZE <= 4194304 )) \
  || fail "上传会话返回的 chunkSize 无效：$CHUNK_SIZE"
SESSION_URL="$BASE_URL/api/uploads/$SESSION_ID"

make_upload_chunk() {
  local offset=$1
  local length=$2
  python3 - "$SOURCE_FILE" "$UPLOAD_CHUNK" "$offset" "$length" <<'PY'
import sys

source_path, destination, offset, length = sys.argv[1], sys.argv[2], int(sys.argv[3]), int(sys.argv[4])
with open(source_path, "rb") as source, open(destination, "wb") as output:
    source.seek(offset)
    remaining = length
    while remaining:
        block = source.read(min(1024 * 1024, remaining))
        if not block:
            raise SystemExit("source file ended before requested chunk")
        output.write(block)
        remaining -= len(block)
PY
}

get_upload_offset() {
  local status
  status=$(curl --silent --show-error --max-time 10 --head \
    -H "X-Lanparcel-Token: $TOKEN" -D "$UPLOAD_HEADERS" -o /dev/null \
    -w '%{http_code}' "$SESSION_URL") || return 1
  [[ "$status" == 200 ]] || return 1
  header_value "$UPLOAD_HEADERS" Upload-Offset
}

first_chunk_length=$CHUNK_SIZE
(( first_chunk_length > SIZE_BYTES )) && first_chunk_length=$SIZE_BYTES
make_upload_chunk 0 "$first_chunk_length"
printf '发送首个上传分块后主动断开连接，检查服务端 offset...\n'
python3 - "$BASE_URL" "$TOKEN" "$SESSION_ID" "$UPLOAD_CHUNK" 0 <<'PY'
import http.client
import sys
import urllib.parse

base, token, session_id, chunk_path, offset = sys.argv[1:]
parts = urllib.parse.urlsplit(base)
with open(chunk_path, "rb") as chunk:
    body = chunk.read()
connection = http.client.HTTPConnection(parts.hostname, parts.port, timeout=30)
connection.connect()
connection.putrequest("PATCH", f"/api/uploads/{session_id}")
connection.putheader("X-Lanparcel-Token", token)
connection.putheader("Upload-Offset", offset)
connection.putheader("Content-Type", "application/offset+octet-stream")
connection.putheader("Content-Length", str(len(body)))
connection.putheader("Connection", "close")
connection.endheaders()
connection.send(body)
connection.close()  # Request body is sent; drop the connection before reading its response.
PY

RECOVERED_OFFSET=0
for _ in {1..50}; do
  RECOVERED_OFFSET=$(get_upload_offset) || fail '上传中断后无法查询续传 offset'
  if (( RECOVERED_OFFSET >= first_chunk_length )); then
    break
  fi
  sleep 0.1
done
if (( RECOVERED_OFFSET == 0 )); then
  printf '服务端未提交断线请求，按 HEAD offset 重发首个分块...\n'
  PATCH_STATUS=$(curl --silent --show-error --max-time 30 \
    -X PATCH -H "X-Lanparcel-Token: $TOKEN" \
    -H "Upload-Offset: 0" -H 'Content-Type: application/offset+octet-stream' \
    --data-binary "@$UPLOAD_CHUNK" -o "$TEMP_DIR/patch-response.txt" -w '%{http_code}' \
    "$SESSION_URL") || fail '恢复首个上传分块时连接失败'
  [[ "$PATCH_STATUS" == 204 ]] || fail "重发首个上传分块返回 HTTP $PATCH_STATUS：$(cat "$TEMP_DIR/patch-response.txt")"
  RECOVERED_OFFSET=$(get_upload_offset) || fail '重发分块后无法查询 offset'
fi
(( RECOVERED_OFFSET == first_chunk_length )) || fail "断线恢复后的 offset=$RECOVERED_OFFSET，期望 $first_chunk_length"

make_upload_chunk 0 "$first_chunk_length"
STALE_STATUS=$(curl --silent --show-error --max-time 15 \
  -X PATCH -H "X-Lanparcel-Token: $TOKEN" \
  -H 'Upload-Offset: 0' -H 'Content-Type: application/offset+octet-stream' \
  --data-binary "@$UPLOAD_CHUNK" -D "$UPLOAD_HEADERS" -o "$TEMP_DIR/stale-response.txt" -w '%{http_code}' \
  "$SESSION_URL") || fail '验证过期 offset 重试时连接失败'
STALE_CURRENT_OFFSET=$(header_value "$UPLOAD_HEADERS" Upload-Offset)
[[ "$STALE_STATUS" == 409 && "$STALE_CURRENT_OFFSET" == "$RECOVERED_OFFSET" ]] \
  || fail "过期 offset 重试未返回 HTTP 409 和当前 offset（HTTP $STALE_STATUS，offset=$STALE_CURRENT_OFFSET）"
printf '已确认冲突重试返回 HTTP 409 和当前 offset=%s。\n' "$RECOVERED_OFFSET"

offset=$RECOVERED_OFFSET
while (( offset < SIZE_BYTES )); do
  remaining=$((SIZE_BYTES - offset))
  chunk_length=$CHUNK_SIZE
  (( chunk_length > remaining )) && chunk_length=$remaining
  make_upload_chunk "$offset" "$chunk_length"
  PATCH_STATUS=$(curl --silent --show-error --max-time 30 \
    -X PATCH -H "X-Lanparcel-Token: $TOKEN" \
    -H "Upload-Offset: $offset" -H 'Content-Type: application/offset+octet-stream' \
    --data-binary "@$UPLOAD_CHUNK" -o "$TEMP_DIR/patch-response.txt" -w '%{http_code}' \
    "$SESSION_URL") || fail "上传 offset=$offset 的分块时连接失败"
  [[ "$PATCH_STATUS" == 204 ]] || fail "上传 offset=$offset 的分块返回 HTTP $PATCH_STATUS：$(cat "$TEMP_DIR/patch-response.txt")"
  offset=$((offset + chunk_length))
done

COMPLETE_STATUS=$(curl --silent --show-error --max-time 30 \
  -X POST -H "X-Lanparcel-Token: $TOKEN" \
  -o "$TEMP_DIR/complete-response.json" -w '%{http_code}' \
  "$SESSION_URL/complete") || fail '完成上传会话时连接失败'
[[ "$COMPLETE_STATUS" == 201 ]] || fail "完成上传返回 HTTP $COMPLETE_STATUS：$(cat "$TEMP_DIR/complete-response.json")"
SAVED_FILE="$SHARE_DIR/$FILE_NAME"
[[ -f "$SAVED_FILE" ]] || fail '完成上传后分享目录中没有目标文件'
SAVED_SIZE=$(wc -c <"$SAVED_FILE" | tr -d '[:space:]')
SAVED_SHA256=$(python3 - "$SAVED_FILE" <<'PY'
import hashlib
import sys

digest = hashlib.sha256()
with open(sys.argv[1], "rb") as source:
    for block in iter(lambda: source.read(1024 * 1024), b""):
        digest.update(block)
print(digest.hexdigest())
PY
)
[[ "$SAVED_SIZE" == "$SIZE_BYTES" && "$SAVED_SHA256" == "$SOURCE_SHA256" ]] \
  || fail "服务端上传文件校验失败（size=$SAVED_SIZE，sha256=$SAVED_SHA256）"
printf '上传恢复完成：size=%s，SHA-256=%s。\n' "$SAVED_SIZE" "$SAVED_SHA256"

PARTIAL_DOWNLOAD_BYTES=$((1024 * 1024))
DOWNLOAD_PART="$TEMP_DIR/download-part.bin"
ETAG_FILE="$TEMP_DIR/download-etag.txt"
printf '开始下载并在接收部分内容后主动断开连接...\n'
python3 - "$BASE_URL" "$TOKEN" "$FILE_NAME" "$DOWNLOAD_PART" "$ETAG_FILE" "$PARTIAL_DOWNLOAD_BYTES" "$SIZE_BYTES" <<'PY'
import http.client
import sys
import urllib.parse

base, token, name, destination, etag_path, partial_size, expected_size = sys.argv[1:]
partial_size, expected_size = int(partial_size), int(expected_size)
parts = urllib.parse.urlsplit(base)
query = urllib.parse.urlencode({"path": name})
connection = http.client.HTTPConnection(parts.hostname, parts.port, timeout=30)
connection.request("GET", f"/api/download?{query}", headers={"X-Lanparcel-Token": token})
response = connection.getresponse()
if response.status != 200:
    raise SystemExit(f"initial download returned HTTP {response.status}")
if response.getheader("Content-Length") != str(expected_size):
    raise SystemExit("initial download Content-Length did not match source size")
etag = response.getheader("ETag")
if not etag:
    raise SystemExit("initial download did not provide an ETag for safe resume")
with open(destination, "wb") as output:
    data = response.read(partial_size)
    if len(data) != partial_size:
        raise SystemExit(f"initial download ended after {len(data)} bytes")
    output.write(data)
with open(etag_path, "w", encoding="utf-8") as output:
    output.write(etag)
connection.close()  # Keep the received prefix and abandon the remaining response body.
PY
ETAG=$(cat "$ETAG_FILE")
[[ -s "$DOWNLOAD_PART" ]] || fail '下载断线后没有保留任何部分内容'
PART_SIZE=$(wc -c <"$DOWNLOAD_PART" | tr -d '[:space:]')
[[ "$PART_SIZE" == "$PARTIAL_DOWNLOAD_BYTES" ]] || fail "下载断线文件大小=$PART_SIZE，期望 $PARTIAL_DOWNLOAD_BYTES"

DOWNLOAD_URL=$(python3 - "$BASE_URL" "$FILE_NAME" <<'PY'
import sys
import urllib.parse

base, name = sys.argv[1:]
print(f"{base}/api/download?{urllib.parse.urlencode({'path': name})}")
PY
)
RESUME_STATUS=$(curl --silent --show-error --max-time 60 \
  -H "X-Lanparcel-Token: $TOKEN" -H "If-Range: $ETAG" \
  --range "$PARTIAL_DOWNLOAD_BYTES-" -D "$DOWNLOAD_HEADERS" \
  -o "$DOWNLOAD_REST" -w '%{http_code}' "$DOWNLOAD_URL") \
  || fail '按 Range 恢复下载时连接失败'
CONTENT_RANGE=$(header_value "$DOWNLOAD_HEADERS" Content-Range)
[[ "$RESUME_STATUS" == 206 && "$CONTENT_RANGE" == "bytes $PARTIAL_DOWNLOAD_BYTES-"* ]] \
  || fail "下载续传未返回正确的 HTTP 206/Content-Range（HTTP $RESUME_STATUS，Content-Range=$CONTENT_RANGE）"
cat -- "$DOWNLOAD_REST" >>"$DOWNLOAD_PART"
mv -- "$DOWNLOAD_PART" "$DOWNLOAD_FILE"
DOWNLOADED_SIZE=$(wc -c <"$DOWNLOAD_FILE" | tr -d '[:space:]')
DOWNLOADED_SHA256=$(python3 - "$DOWNLOAD_FILE" <<'PY'
import hashlib
import sys

digest = hashlib.sha256()
with open(sys.argv[1], "rb") as source:
    for block in iter(lambda: source.read(1024 * 1024), b""):
        digest.update(block)
print(digest.hexdigest())
PY
)
[[ "$DOWNLOADED_SIZE" == "$SIZE_BYTES" && "$DOWNLOADED_SHA256" == "$SOURCE_SHA256" ]] \
  || fail "下载续传文件校验失败（size=$DOWNLOADED_SIZE，sha256=$DOWNLOADED_SHA256）"
printf '下载恢复完成：size=%s，SHA-256=%s。\n' "$DOWNLOADED_SIZE" "$DOWNLOADED_SHA256"
printf '断点续传冒烟验证通过；退出时将停止服务并清理临时文件。\n'
