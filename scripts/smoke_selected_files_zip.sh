#!/usr/bin/env bash
set -euo pipefail

script_directory="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repository_root="$(cd "${script_directory}/.." && pwd)"
browser_cache="${PLAYWRIGHT_BROWSERS_PATH:-${HOME:-/root}/.cache/ms-playwright}"

if [[ -z "${CHROMIUM_PATH:-}" ]]; then
  for candidate in \
    "${browser_cache}"/chromium-*/chrome-linux64/chrome \
    "${browser_cache}"/chromium-*/chrome-linux/chrome; do
    if [[ -x "${candidate}" ]]; then
      CHROMIUM_PATH="${candidate}"
    fi
  done
fi

if [[ -z "${CHROMIUM_PATH:-}" || ! -x "${CHROMIUM_PATH}" ]]; then
  printf 'Chromium executable not found. Set CHROMIUM_PATH or use the installed browser cache at %s.\n' "${browser_cache}" >&2
  exit 1
fi

export CHROMIUM_PATH
cd "${repository_root}"
exec node scripts/smoke_selected_files_zip.mjs
