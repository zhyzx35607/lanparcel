#!/bin/sh
set -eu

SCRIPT_DIR=$(CDPATH= cd "$(dirname "$0")" && pwd)
REPOSITORY_ROOT=$(CDPATH= cd "$SCRIPT_DIR/.." && pwd)
TEMP_DIR=$(mktemp -d "${TMPDIR:-/tmp}/lanparcel-transfer-qr.XXXXXX")
SHARE_DIR=$TEMP_DIR/share
BINARY=$TEMP_DIR/lanparcel
SERVER_LOG=$TEMP_DIR/server.log
SERVER_PID=

cleanup() {
  result=$?
  trap - 0 HUP INT TERM
  if [ -n "$SERVER_PID" ]; then
    kill -TERM "$SERVER_PID" 2>/dev/null || true
    wait "$SERVER_PID" 2>/dev/null || true
  fi
  rm -rf "$TEMP_DIR"
  exit "$result"
}
trap cleanup 0
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

fail() {
  printf 'Transfer QR smoke check failed: %s\n' "$*" >&2
  exit 1
}

require_command() {
  command -v "$1" >/dev/null 2>&1 || fail "Required command not found: $1"
}

for command_name in go curl python3 mktemp sed grep cmp wc tr; do
  require_command "$command_name"
done

mkdir -p "$SHARE_DIR"
cd "$REPOSITORY_ROOT"
printf 'Building Lanparcel...\n'
go build -o "$BINARY" . || fail 'Go build failed'

"$BINARY" serve --dir "$SHARE_DIR" --port 0 >"$SERVER_LOG" 2>&1 &
SERVER_PID=$!
ACCESS_URL=
attempt=0
while [ "$attempt" -lt 150 ]; do
  ACCESS_URL=$(sed -n '/^访问地址：http:\/\/127\.0\.0\.1:/ { s/^访问地址：//; p; q; }' "$SERVER_LOG" 2>/dev/null || true)
  case "$ACCESS_URL" in
    http://127.0.0.1:*'?token='*) break ;;
  esac
  if ! kill -0 "$SERVER_PID" 2>/dev/null; then
    fail 'Server exited during startup'
  fi
  attempt=$((attempt + 1))
  sleep 0.1
done
case "$ACCESS_URL" in
  http://127.0.0.1:*'?token='*) ;;
  *) fail 'Timed out waiting for the server address' ;;
esac
BASE_URL=${ACCESS_URL%%\?*}
TOKEN=${ACCESS_URL#*'?token='}
[ -n "$TOKEN" ] || fail 'Server startup did not provide an access token'
if ! curl --silent --show-error --fail --max-time 5 \
  -H "X-Lanparcel-Token: $TOKEN" -o /dev/null "$BASE_URL/"; then
  fail 'Server health check failed'
fi

FILE_NAME=smoke-transfer.txt
SOURCE_FILE=$TEMP_DIR/$FILE_NAME
UPLOAD_RESPONSE=$TEMP_DIR/upload-response.json
printf 'Smoke test file for upload, short link, QR, and download.\n' >"$SOURCE_FILE"
if ! UPLOAD_STATUS=$(curl --silent --show-error --max-time 20 \
  -H "X-Lanparcel-Token: $TOKEN" \
  -F "files=@$SOURCE_FILE;filename=$FILE_NAME" \
  -o "$UPLOAD_RESPONSE" -w '%{http_code}' \
  "$BASE_URL/api/upload"); then
  fail 'Multipart upload request failed'
fi
[ "$UPLOAD_STATUS" = 201 ] || fail "Multipart upload returned HTTP $UPLOAD_STATUS"

python3 - "$UPLOAD_RESPONSE" "$BASE_URL" "$TEMP_DIR" "$FILE_NAME" "$(wc -c <"$SOURCE_FILE" | tr -d '[:space:]')" <<'PY'
import json
import os
import sys
from urllib.parse import urlsplit

response_path, base_url, output_dir, file_name, file_size = sys.argv[1:]
with open(response_path, encoding="utf-8") as source:
    response = json.load(source)

share_id = response.get("shareId")
short_url = response.get("shortURL")
share_url = response.get("shareURL")
qr_url = response.get("qrURL")
files = response.get("files")
if not isinstance(share_id, str) or not share_id or not isinstance(files, list) or len(files) != 1:
    raise SystemExit("upload response did not include a share id and one file")
if not all(isinstance(value, str) and value for value in (short_url, share_url, qr_url)):
    raise SystemExit("upload response did not include its share and QR URLs")
if short_url != share_url:
    raise SystemExit("upload response share URL fields do not agree")
uploaded_file = files[0]
if uploaded_file.get("name") != file_name or uploaded_file.get("size") != int(file_size):
    raise SystemExit("upload response file metadata does not match the source")

base = urlsplit(base_url)
short = urlsplit(short_url)
qr = urlsplit(qr_url)
if (short.scheme, short.netloc, short.path, short.query, short.fragment) != (
    base.scheme, base.netloc, f"/s/{share_id}", "", ""
):
    raise SystemExit("share URL does not point to this service's public short-link page")
if (qr.scheme, qr.netloc, qr.path, qr.query, qr.fragment) != (
    base.scheme, base.netloc, f"/api/share/{share_id}/qr.png", "", ""
):
    raise SystemExit("QR URL does not point to this service's public QR endpoint")

for name, value in (("share-id", share_id), ("short-url", short_url), ("qr-url", qr_url)):
    with open(os.path.join(output_dir, name), "w", encoding="utf-8") as output:
        output.write(value + "\n")
PY

SHARE_ID=$(cat "$TEMP_DIR/share-id")
SHORT_URL=$(cat "$TEMP_DIR/short-url")
QR_URL=$(cat "$TEMP_DIR/qr-url")
PAGE_HTML=$TEMP_DIR/share-page.html
PAGE_HEADERS=$TEMP_DIR/share-page-headers.txt
if ! curl --silent --show-error --fail --max-time 10 \
  -D "$PAGE_HEADERS" -o "$PAGE_HTML" "$SHORT_URL"; then
  fail 'Public short-link page request failed'
fi
grep -qi '^Content-Type: text/html' "$PAGE_HEADERS" || fail 'Short link did not return an HTML page'

SHARE_JS=$TEMP_DIR/share.js
if ! curl --silent --show-error --fail --max-time 10 \
  -o "$SHARE_JS" "$BASE_URL/share.js"; then
  fail 'Could not retrieve the public share page script'
fi
python3 - "$PAGE_HTML" "$SHARE_JS" <<'PY'
import sys

with open(sys.argv[1], encoding="utf-8") as source:
    page = source.read()
with open(sys.argv[2], encoding="utf-8") as source:
    script = source.read()

page_requirements = ('id="public-share-url"', 'id="copy-public-share"', 'id="public-share-qr"', 'src="/share.js"')
script_requirements = (
    "$('#public-share-url').value = shortURL;",
    "await navigator.clipboard.writeText(input.value);",
    "$('#copy-public-share').addEventListener('click', copyLink);",
)
if not all(value in page for value in page_requirements):
    raise SystemExit("share page is missing its link, copy, QR, or script element")
if not all(value in script for value in script_requirements):
    raise SystemExit("share page script does not populate and copy the short link")
PY

PUBLIC_SHARE=$TEMP_DIR/public-share.json
if ! curl --silent --show-error --fail --max-time 10 \
  -o "$PUBLIC_SHARE" "$BASE_URL/api/public-share/$SHARE_ID"; then
  fail 'Public share details request failed'
fi
python3 - "$PUBLIC_SHARE" "$TEMP_DIR" "$SHARE_ID" "$FILE_NAME" <<'PY'
import json
import os
import sys
from urllib.parse import urlsplit

response_path, output_dir, expected_id, expected_name = sys.argv[1:]
with open(response_path, encoding="utf-8") as source:
    response = json.load(source)
files = response.get("files")
if response.get("id") != expected_id or response.get("shareId") != expected_id:
    raise SystemExit("public share details returned the wrong share id")
if not isinstance(files, list) or len(files) != 1 or files[0].get("name") != expected_name:
    raise SystemExit("public share details did not include the uploaded file")
download_url = files[0].get("downloadURL")
parsed = urlsplit(download_url or "")
if parsed.scheme or parsed.netloc or parsed.path != f"/api/public-share/{expected_id}/download/0" or parsed.query or parsed.fragment:
    raise SystemExit("public share download URL is invalid")
with open(os.path.join(output_dir, "download-path"), "w", encoding="utf-8") as output:
    output.write(parsed.path + "\n")
PY

DOWNLOADED_FILE=$TEMP_DIR/downloaded.txt
DOWNLOAD_PATH=$(cat "$TEMP_DIR/download-path")
if ! curl --silent --show-error --fail --max-time 10 \
  -o "$DOWNLOADED_FILE" "$BASE_URL$DOWNLOAD_PATH"; then
  fail 'Anonymous share download request failed'
fi
cmp -s "$SOURCE_FILE" "$DOWNLOADED_FILE" || fail 'Downloaded file content differs from the uploaded file'

QR_PNG=$TEMP_DIR/share-qr.png
QR_HEADERS=$TEMP_DIR/qr-headers.txt
if ! curl --silent --show-error --fail --max-time 10 \
  -D "$QR_HEADERS" -o "$QR_PNG" "$QR_URL"; then
  fail 'Public QR image request failed'
fi
grep -qi '^Content-Type: image/png' "$QR_HEADERS" || fail 'QR response did not have the image/png content type'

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
  fail 'QR image could not be decoded'
fi
printf '%s\n' "$SHORT_URL" >"$TEMP_DIR/expected-url"
cmp -s "$TEMP_DIR/expected-url" "$TEMP_DIR/decoded-url" || fail 'QR code does not encode the public short URL'

printf 'Transfer, public link, QR decode, copy-link wiring, and download checks passed.\n'
