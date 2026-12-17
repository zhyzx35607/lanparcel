#!/usr/bin/env bash
set -Eeuo pipefail

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
REPOSITORY_ROOT=$(cd -- "$SCRIPT_DIR/.." && pwd)

cd -- "$REPOSITORY_ROOT"

printf '检查 Go 格式...\n'
test -z "$(gofmt -l .)"

printf '运行静态检查...\n'
go vet ./...

printf '运行 Go 测试...\n'
go test ./...

printf '运行 CLI 端到端测试...\n'
go test ./internal/e2e -run '^TestTransferE2E$' -count=1

printf '交叉构建 macOS ARM64 所有 Go 包...\n'
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build ./...

printf 'Go 检查及 macOS ARM64 构建全部通过。\n'
