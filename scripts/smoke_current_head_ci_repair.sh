#!/usr/bin/env bash

set -Eeuo pipefail

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
repository_root=$(cd -- "$script_dir/.." && pwd)
temporary_directory=$(mktemp -d "${TMPDIR:-/tmp}/lanparcel-ci-repair.XXXXXX")
trap 'rm -rf -- "$temporary_directory"' EXIT

cd -- "$repository_root"
printf 'Git HEAD：%s\n' "$(git rev-parse HEAD)"
if git diff --quiet && git diff --cached --quiet && [[ -z "$(git ls-files --others --exclude-standard)" ]]; then
  printf '工作区：干净\n'
else
  printf '工作区：包含未提交改动（检查基于当前工作区）\n'
fi

test -z "$(gofmt -l .)"
go vet ./...
go test ./...
go test ./internal/e2e -run '^TestTransferE2E$' -count=1
go build -o "$temporary_directory/lanparcel" .
GOOS=windows GOARCH=amd64 go build -o "$temporary_directory/lanparcel-windows-amd64.exe" .
GOOS=darwin GOARCH=arm64 go build -o "$temporary_directory/lanparcel-darwin-arm64" .
bash "$script_dir/smoke_ci_transfer_recovery.sh"

printf 'Go 检查、Linux/Windows amd64/macOS ARM64 构建及真实 CLI 冒烟验证通过。\n'
