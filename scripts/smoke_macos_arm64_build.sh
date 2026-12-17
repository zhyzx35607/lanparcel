#!/usr/bin/env bash
set -Eeuo pipefail

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
REPOSITORY_ROOT=$(cd -- "$SCRIPT_DIR/.." && pwd)
TEMP_DIR=$(mktemp -d "${TMPDIR:-/tmp}/lanparcel-macos-arm64.XXXXXX")
BINARY="$TEMP_DIR/lanparcel"

cleanup() {
  local result=$?
  trap - EXIT INT TERM
  rm -rf -- "$TEMP_DIR"
  exit "$result"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

command -v go >/dev/null 2>&1 || { printf '冒烟验证失败：找不到 go 命令\n' >&2; exit 1; }
command -v grep >/dev/null 2>&1 || { printf '冒烟验证失败：找不到 grep 命令\n' >&2; exit 1; }

printf '交叉构建 macOS ARM64 版本...\n'
(
  cd -- "$REPOSITORY_ROOT"
  CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -o "$BINARY" .
)

BUILD_INFO=$(go version -m "$BINARY")
printf '%s\n' "$BUILD_INFO"
printf '%s\n' "$BUILD_INFO" | grep -Eq '^[[:space:]]*build[[:space:]]+GOOS=darwin$' \
  || { printf '冒烟验证失败：构建产物目标系统不是 darwin\n' >&2; exit 1; }
printf '%s\n' "$BUILD_INFO" | grep -Eq '^[[:space:]]*build[[:space:]]+GOARCH=arm64$' \
  || { printf '冒烟验证失败：构建产物目标架构不是 arm64\n' >&2; exit 1; }

printf 'macOS ARM64 构建检查通过。该产物需在 macOS Apple 芯片设备上运行。\n'
