#!/usr/bin/env bash

set -Eeuo pipefail

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
repository_root=$(cd -- "$script_dir/.." && pwd)
source_tmpdir=${TMPDIR:-/tmp}
temporary_directory=$(mktemp -d "$source_tmpdir/lanparcel-current-head-transfer.XXXXXX")

cleanup() {
  local status=$?
  trap - EXIT HUP INT TERM
  rm -rf -- "$temporary_directory"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

for command_name in go node npm find sort; do
  if ! command -v "$command_name" >/dev/null 2>&1; then
    printf '冒烟验证失败：找不到必需命令 %s\n' "$command_name" >&2
    exit 1
  fi
done

browser_cache=${PLAYWRIGHT_BROWSERS_PATH:-"$HOME/.cache/ms-playwright"}
if [[ ! -d "$browser_cache" ]]; then
  printf '冒烟验证失败：找不到 Chromium 缓存目录：%s\n' "$browser_cache" >&2
  exit 1
fi
chromium_executable=$(find "$browser_cache" -type f -path '*/chrome-linux64/chrome' -print | sort -V | tail -n 1)
if [[ -z "$chromium_executable" ]]; then
  printf '冒烟验证失败：缓存中没有 Chromium；请先按开发环境说明安装浏览器。\n' >&2
  exit 1
fi

playwright_version=$(node -p "require('$repository_root/package-lock.json').packages['node_modules/playwright'].version")
dependency_directory="$temporary_directory/dependencies"
dependency_cache_directory="$source_tmpdir/lanparcel-current-head-transfer-npm-cache"
mkdir -p -- "$dependency_directory"
printf '安装隔离的浏览器验证依赖 Playwright %s……\n' "$playwright_version"
npm install \
  --prefix "$dependency_directory" \
  --no-save \
  --package-lock=false \
  --ignore-scripts \
  --no-audit \
  --no-fund \
  --cache "$dependency_cache_directory" \
  "playwright@$playwright_version"

printf '使用缓存 Chromium：%s\n' "$chromium_executable"
(
  cd -- "$source_tmpdir"
  TMPDIR=. \
  PLAYWRIGHT_TMPDIR=. \
  PLAYWRIGHT_BROWSERS_PATH="$browser_cache" \
  PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH="$chromium_executable" \
  PLAYWRIGHT_REQUIRE_FROM="$dependency_directory/smoke-entry.cjs" \
  GOCACHE="$source_tmpdir/lanparcel-current-head-transfer-go-cache" \
  node "$repository_root/scripts/verify-recent-transfers.mjs"
)
