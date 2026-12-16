#!/usr/bin/env bash
set -euo pipefail

for command in go curl node; do
  if ! command -v "$command" >/dev/null 2>&1; then
    printf 'Missing required command: %s\n' "$command" >&2
    exit 1
  fi
done

repository_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
work_dir=$(mktemp -d "${TMPDIR:-/tmp}/lanparcel-transfer-history.XXXXXX")
export TMPDIR="$work_dir/tmp"
export GOTMPDIR="$work_dir/go-tmp"
export GOCACHE="$work_dir/go-cache"
export GOPATH="$work_dir/go-path"
export GOMODCACHE="$work_dir/go-mod"
server_pid=

cleanup() {
  if [[ -n "$server_pid" ]]; then
    kill -TERM "$server_pid" 2>/dev/null || true
    wait "$server_pid" 2>/dev/null || true
  fi
  rm -rf -- "$work_dir"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

share_dir="$work_dir/share"
fixture="$work_dir/transfer-history-smoke.txt"
upload_response="$work_dir/upload.json"
download="$work_dir/downloaded.txt"
server_log="$work_dir/server.log"
file_name=$(basename "$fixture")
printf 'LanParcel transfer-history HTTP smoke fixture.\n' > "$fixture"
expected_size=$(wc -c < "$fixture" | tr -d '[:space:]')
mkdir -p "$share_dir"
mkdir -p "$TMPDIR" "$GOTMPDIR" "$GOCACHE" "$GOPATH" "$GOMODCACHE"

go build -o "$work_dir/lanparcel" .
"$work_dir/lanparcel" serve --dir "$share_dir" --port 0 > "$server_log" 2>&1 &
server_pid=$!

server_info=
for _ in $(seq 1 150); do
  server_info=$(sed -nE 's#^访问地址：(http://127\.0\.0\.1:[0-9]+)\?token=([^[:space:]]+)$#\1 \2#p' "$server_log" | head -n 1)
  [[ -n "$server_info" ]] && break
  if ! kill -0 "$server_pid" 2>/dev/null; then
    printf 'LanParcel exited before startup completed.\n' >&2
    exit 1
  fi
  sleep 0.1
done
if [[ -z "$server_info" ]]; then
  printf 'Timed out waiting for LanParcel to start.\n' >&2
  exit 1
fi
read -r base_url token <<< "$server_info"

curl --fail --silent --show-error \
  --header "X-Lanparcel-Token: $token" \
  --form "files=@$fixture;filename=$file_name" \
  --output "$upload_response" \
  "$base_url/api/upload"
EXPECTED_NAME="$file_name" EXPECTED_SIZE="$expected_size" node -e '
const { files = [] } = JSON.parse(require("node:fs").readFileSync(0, "utf8"));
const file = files.find((item) => item.name === process.env.EXPECTED_NAME);
if (!file || file.size !== Number(process.env.EXPECTED_SIZE)) process.exit(1);
' < "$upload_response" || {
  printf 'HTTP upload response did not contain the uploaded fixture.\n' >&2
  exit 1
}

recent_json=$(curl --fail --silent --show-error \
  --header "X-Lanparcel-Token: $token" \
  "$base_url/api/recent-transfers")
recent_id=$(printf '%s' "$recent_json" | EXPECTED_NAME="$file_name" EXPECTED_SIZE="$expected_size" node -e '
const { items = [] } = JSON.parse(require("node:fs").readFileSync(0, "utf8"));
const item = items.find((entry) => entry.name === process.env.EXPECTED_NAME);
if (!item || !item.exists || item.isDir || item.size !== Number(process.env.EXPECTED_SIZE)) process.exit(1);
process.stdout.write(item.id);
') || {
  printf 'Recent-transfers list did not contain the uploaded fixture.\n' >&2
  exit 1
}

curl --fail --silent --show-error \
  --header "X-Lanparcel-Token: $token" \
  --output "$download" \
  "$base_url/api/recent-transfers/$recent_id/download"
if ! cmp -s "$fixture" "$download"; then
  printf 'Authenticated download did not match the uploaded fixture.\n' >&2
  exit 1
fi

printf 'PASS: uploaded %s (%s bytes), recent ID %s, authenticated download matches.\n' \
  "$file_name" "$expected_size" "$recent_id"
