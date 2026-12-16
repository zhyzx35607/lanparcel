#!/usr/bin/env bash
set -euo pipefail

for dependency in go curl python3 unzip; do
  if ! command -v "$dependency" >/dev/null 2>&1; then
    printf 'Missing required command: %s\n' "$dependency" >&2
    exit 1
  fi
done

temporary_directory=$(mktemp -d)
server_pid=''
cleanup() {
  if [[ -n "$server_pid" ]] && kill -0 "$server_pid" 2>/dev/null; then
    kill "$server_pid" 2>/dev/null || true
    wait "$server_pid" 2>/dev/null || true
  fi
  rm -rf "$temporary_directory"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

share_directory="$temporary_directory/share"
mkdir -p "$share_directory"

first_name='batch-first.txt'
second_name='batch-中文.txt'
first_fixture="$temporary_directory/$first_name"
second_fixture="$temporary_directory/$second_name"
printf 'First batch download smoke file.\n' > "$first_fixture"
printf '第二个批量下载示例文件。\n' > "$second_fixture"

binary="$temporary_directory/lanparcel"
go build -o "$binary" .

server_log="$temporary_directory/server.log"
"$binary" serve --dir "$share_directory" --port 0 >"$server_log" 2>&1 &
server_pid=$!

service_url=''
for _ in {1..100}; do
  if ! kill -0 "$server_pid" 2>/dev/null; then
    cat "$server_log" >&2
    printf 'LanParcel exited before becoming ready.\n' >&2
    exit 1
  fi
  service_url=$(sed -n 's/^访问地址：//p' "$server_log" | head -n 1)
  if [[ "$service_url" =~ ^http://127\.0\.0\.1:[0-9]+\?token= ]]; then
    break
  fi
  sleep 0.1
done

if [[ ! "$service_url" =~ ^http://127\.0\.0\.1:[0-9]+\?token= ]]; then
  cat "$server_log" >&2
  printf 'Timed out waiting for the LanParcel service URL.\n' >&2
  exit 1
fi

base_url=${service_url%%\?*}
token=${service_url#*token=}
auth_header="X-Lanparcel-Token: $token"

ready=false
for _ in {1..50}; do
  if curl --noproxy '*' --silent --fail --output /dev/null \
    --header "$auth_header" "$base_url/api/recent-transfers"; then
    ready=true
    break
  fi
  sleep 0.1
done
if [[ "$ready" != true ]]; then
  printf 'LanParcel did not become ready for API requests.\n' >&2
  exit 1
fi

curl --noproxy '*' --silent --show-error --fail \
  --output "$temporary_directory/upload.json" \
  --header "$auth_header" \
  --form "files=@$first_fixture;filename=$first_name" \
  --form "files=@$second_fixture;filename=$second_name" \
  "$base_url/api/upload"

curl --noproxy '*' --silent --show-error --fail \
  --output "$temporary_directory/recent-transfers.json" \
  --header "$auth_header" \
  "$base_url/api/recent-transfers"

python3 - "$temporary_directory/recent-transfers.json" > "$temporary_directory/zip-request.json" <<'PY'
import json
import sys

expected_names = ["batch-first.txt", "batch-中文.txt"]
with open(sys.argv[1], encoding="utf-8") as history_file:
    history = json.load(history_file)

items = history.get("items")
if not isinstance(items, list):
    raise SystemExit("Recent transfers response has no items list")

matches = {}
for item in items:
    name = item.get("name")
    if name in expected_names:
        if name in matches:
            raise SystemExit(f"Duplicate recent-transfer record for {name!r}")
        if not item.get("id") or item.get("exists") is not True:
            raise SystemExit(f"Recent-transfer record is incomplete for {name!r}")
        matches[name] = item["id"]

missing = [name for name in expected_names if name not in matches]
if missing:
    raise SystemExit(f"Uploaded files missing from recent transfers: {', '.join(missing)}")

json.dump({"ids": [matches[name] for name in expected_names]}, sys.stdout)
PY

curl --noproxy '*' --silent --show-error --fail \
  --output "$temporary_directory/batch-download.zip" \
  --header "$auth_header" \
  --header 'Content-Type: application/json' \
  --data-binary "@$temporary_directory/zip-request.json" \
  "$base_url/api/recent-transfers/zip"

archive="$temporary_directory/batch-download.zip"
unzip -tq "$archive"
archive_listing=$(unzip -l "$archive")
archive_names=$(unzip -Z1 "$archive")
mapfile -t archive_name_list <<< "$archive_names"

if [[ ${#archive_name_list[@]} -ne 2 ]]; then
  printf 'Expected exactly two files in the downloaded ZIP; found %s.\n' \
    "${#archive_name_list[@]}" >&2
  printf '%s\n' "$archive_listing" >&2
  exit 1
fi

for name in "$first_name" "$second_name"; do
  if [[ "$archive_names" != *"$name"* || "$archive_listing" != *"$name"* ]]; then
    printf 'Downloaded ZIP is missing %s.\n' "$name" >&2
    printf '%s\n' "$archive_listing" >&2
    exit 1
  fi
  unzip -p "$archive" "$name" > "$temporary_directory/extracted"
  fixture="$first_fixture"
  if [[ "$name" == "$second_name" ]]; then
    fixture="$second_fixture"
  fi
  if ! cmp -s "$fixture" "$temporary_directory/extracted"; then
    printf 'Downloaded ZIP has unexpected content for %s.\n' "$name" >&2
    exit 1
  fi
done

printf 'Batch-download smoke test passed.\n'
