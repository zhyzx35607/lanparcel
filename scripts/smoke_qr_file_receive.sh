#!/usr/bin/env bash
set -Eeuo pipefail

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
REPOSITORY_ROOT=$(cd -- "$SCRIPT_DIR/.." && pwd)
TEMP_DIR=$(mktemp -d "${TMPDIR:-/tmp}/lanparcel-qr-file-receive.XXXXXX")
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
  printf 'QR file receive smoke check failed: %s\n' "$*" >&2
  exit 1
}

require_command() {
  command -v "$1" >/dev/null 2>&1 || fail "Required command not found: $1"
}

for command_name in go curl python3 mktemp; do
  require_command "$command_name"
done

LAN_IP=$(python3 - <<'PY'
import ipaddress
import socket
import sys

try:
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as route_socket:
        route_socket.connect(("192.0.2.1", 9))
        address = route_socket.getsockname()[0]
    parsed = ipaddress.ip_address(address)
    if parsed.version != 4 or not parsed.is_private or parsed.is_loopback or parsed.is_unspecified:
        raise ValueError(f"No private LAN IPv4 address was selected (got {address})")
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as bind_socket:
        bind_socket.bind((address, 0))
except (OSError, ValueError) as error:
    print(f"Could not find a bindable private LAN IPv4 address: {error}", file=sys.stderr)
    raise SystemExit(1)

print(address)
PY
) || fail 'Could not select a bindable private LAN IPv4 address'

mkdir -p -- "$SHARE_DIR"
cd -- "$REPOSITORY_ROOT"
go build -o "$BINARY" . || fail 'Go build failed'

"$BINARY" serve --dir "$SHARE_DIR" --port 0 --lan-ip "$LAN_IP" >"$SERVER_LOG" 2>&1 &
SERVER_PID=$!
LAN_URL=
for _ in {1..150}; do
  LAN_URL=$(python3 - "$SERVER_LOG" "$LAN_IP" <<'PY'
import sys
from urllib.parse import parse_qs, urlsplit

with open(sys.argv[1], encoding="utf-8", errors="replace") as log:
    for line in log:
        if not line.startswith("局域网地址："):
            continue
        candidate = line.split("：", 1)[1].strip()
        parsed = urlsplit(candidate)
        token = parse_qs(parsed.query).get("token", [""])[0]
        if parsed.scheme == "http" and parsed.hostname == sys.argv[2] and parsed.path == "/" and token:
            print(candidate)
            break
PY
) || true
  if [[ -n "$LAN_URL" ]]; then
    break
  fi
  if ! kill -0 "$SERVER_PID" 2>/dev/null; then
    fail 'Server exited during startup'
  fi
  sleep 0.1
done
[[ -n "$LAN_URL" ]] || fail 'Timed out waiting for the server LAN address'

BASE_URL=${LAN_URL%%\?*}
BASE_URL=${BASE_URL%/}
TOKEN=${LAN_URL#*\?token=}
[[ -n "$TOKEN" && "$TOKEN" != "$LAN_URL" ]] || fail 'Server startup did not provide an access token'

HOMEPAGE="$TEMP_DIR/homepage.html"
if ! curl --silent --show-error --fail --max-time 10 \
  -H "X-Lanparcel-Token: $TOKEN" -o "$HOMEPAGE" "$BASE_URL/"; then
  fail 'Authenticated homepage request failed'
fi

APP_JS="$TEMP_DIR/app.js"
if ! curl --silent --show-error --fail --max-time 10 \
  -H "X-Lanparcel-Token: $TOKEN" -o "$APP_JS" "$BASE_URL/app.js"; then
  fail 'Could not retrieve the homepage script'
fi
python3 - "$HOMEPAGE" "$APP_JS" <<'PY'
import sys

with open(sys.argv[1], encoding="utf-8") as source:
    page = source.read()
with open(sys.argv[2], encoding="utf-8") as source:
    script = source.read()

page_requirements = (
    'id="receive-address"',
    'id="receive-address-url"',
    'id="receive-address-copy"',
    'id="receive-address-qr"',
    '<script src="/app.js" defer></script>',
)
script_requirements = (
    "apiURL('/api/receive-address')",
    "$('#receive-address-url').value = receiveAddressURL;",
    "qr.src = new URL(data.qrURL, location.origin).href;",
    "$('#receive-address-copy').addEventListener('click'",
    "navigator.clipboard.writeText(receiveAddressURL)",
)
if not all(requirement in page for requirement in page_requirements):
    raise SystemExit("homepage is missing its receive-address, copy, QR, or script element")
if not all(requirement in script for requirement in script_requirements):
    raise SystemExit("homepage script does not load and copy the receive URL or display its QR")
PY

RECEIVE_RESPONSE="$TEMP_DIR/receive-address.json"
if ! curl --silent --show-error --fail --max-time 10 \
  -H "X-Lanparcel-Token: $TOKEN" -o "$RECEIVE_RESPONSE" "$BASE_URL/api/receive-address"; then
  fail 'Authenticated receive-address API request failed'
fi

python3 - "$RECEIVE_RESPONSE" "$LAN_URL" "$TEMP_DIR" <<'PY'
import json
import os
import sys
from urllib.parse import parse_qs, urlsplit

response_path, expected_url, output_dir = sys.argv[1:]
with open(response_path, encoding="utf-8") as source:
    response = json.load(source)

receive_url = response.get("url")
qr_url = response.get("qrURL")
if receive_url != expected_url:
    raise SystemExit("receive-address API URL differs from the server's emitted LAN URL")
if not isinstance(qr_url, str) or not qr_url:
    raise SystemExit("receive-address API did not include its QR URL")

receive = urlsplit(receive_url)
qr = urlsplit(qr_url)
receive_token = parse_qs(receive.query).get("token", [""])[0]
qr_token = parse_qs(qr.query).get("token", [""])[0]
if (qr.scheme, qr.netloc, qr.path, qr.fragment) != (
    receive.scheme, receive.netloc, "/api/receive-address/qr.png", ""
):
    raise SystemExit("receive-address QR URL does not point to this server's QR endpoint")
if not receive_token or qr_token != receive_token:
    raise SystemExit("receive-address QR URL does not carry the receive URL token")

for name, value in (("receive-url", receive_url), ("qr-url", qr_url)):
    with open(os.path.join(output_dir, name), "w", encoding="utf-8") as output:
        output.write(value + "\n")
PY

RECEIVE_URL=$(cat "$TEMP_DIR/receive-url")
QR_URL=$(cat "$TEMP_DIR/qr-url")
QR_PNG="$TEMP_DIR/receive-qr.png"
QR_HEADERS="$TEMP_DIR/receive-qr-headers.txt"
if ! curl --silent --show-error --fail --max-time 10 \
  -D "$QR_HEADERS" -o "$QR_PNG" "$QR_URL"; then
  fail 'Receive-address QR image request failed'
fi
python3 - "$QR_HEADERS" <<'PY'
import sys

with open(sys.argv[1], encoding="ascii", errors="replace") as source:
    headers = source.read().lower().replace("\r", "").splitlines()
if not any(line.startswith("content-type:") and "image/png" in line for line in headers):
    raise SystemExit("receive-address QR response did not have the image/png content type")
PY

cat >"$TEMP_DIR/decode-qr.go" <<'GO'
package main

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
	if _, err := os.Stdout.WriteString(decoded.GetText() + "\n"); err != nil {
		panic(err)
	}
}
GO
if ! go run "$TEMP_DIR/decode-qr.go" "$QR_PNG" >"$TEMP_DIR/decoded-url"; then
  fail 'Receive-address QR image could not be decoded'
fi
printf '%s\n' "$RECEIVE_URL" >"$TEMP_DIR/expected-url"
cmp -s "$TEMP_DIR/expected-url" "$TEMP_DIR/decoded-url" || fail 'QR code does not encode the actual LAN receive URL'

if ! curl --silent --show-error --fail --max-time 10 \
  -o /dev/null "$RECEIVE_URL"; then
  fail 'The receive URL returned an unsuccessful response'
fi

printf 'QR file receive, LAN address, homepage copy/QR wiring, and receive URL checks passed.\n'
