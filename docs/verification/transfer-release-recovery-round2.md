# 文件分享恢复与 CI 复核记录（Round 2）

验证日期：2026-12-20

## 原始 CI 红灯

- 失败运行：#133，运行 ID `50458633134`，完整提交 `ba9a8c4f48bde7e407f441a24a4b87716acb634f`。
- 失败步骤：工作流中的“功能测试”，命令为 `go test ./...`。
- 首个有效异常：**阻塞，未取得原始日志，不能确认异常文本或根因**。当前 `gh auth status` 因未登录退出 1，`gh run view 50458633134 --log` 退出 4；对 GitHub Actions Runs API 的未认证请求返回 HTTP 403。不能据此宣称已完成因果修复。
- 对应提交复现：在干净的 detached worktree `/tmp/lanparcel-base-repro-mGryCo/worktree`（HEAD 与失败运行 SHA 完全一致）按 `.github/workflows/ci.yml` 重跑 `test -z "$(gofmt -l .)"`、`go vet ./...`、`go test ./...`、`go test ./internal/e2e -run '^TestTransferE2E$' -count=1`，退出码依次为 `0, 0, 0, 0`；本地未复现原失败。
- 已知成功 CI：#140，运行 ID `50659457557`，对应完整提交 `75d5be1a66f1c076e8a7c7fc2613e2260d12a225`。这是既有运行记录，不是本次后续审计提交的 CI 结果；本轮未认证 API 请求同样返回 HTTP 403，无法重新读取其日志。

## 当前工作树 CI 命令

以下为 `.github/workflows/ci.yml` 的实际命令（构建矩阵变量按工作流 `env` 设置），本地全部退出码为 0：

| 工作流步骤 | 命令 | 退出码 |
| --- | --- | ---: |
| 检查 Go 格式 | `test -z "$(gofmt -l .)"` | 0 |
| 静态检查 | `go vet ./...` | 0 |
| 功能测试 | `go test ./...` | 0 |
| 命令行端到端传输测试 | `go test ./internal/e2e -run '^TestTransferE2E$' -count=1` | 0 |
| 安装浏览器验证依赖 | `npm ci` | 0 |
| 安装 Chromium | `npx playwright install --with-deps chromium` | 0 |
| 真实浏览器分享二维码冒烟 | `python3 scripts/smoke_share_qr.py` | 0 |
| 分享有效期生命周期冒烟 | `npm run test:share-lifecycle` | 0 |
| Linux AMD64 构建 | `GOOS=linux GOARCH=amd64 go build .` | 0 |
| macOS ARM64 交叉构建 | `GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build ./...` | 0 |
| Windows AMD64 构建 | `GOOS=windows GOARCH=amd64 go build .` | 0 |

浏览器冒烟实际启动 Chromium 并检查分享页、二维码、地址、剪贴板、文件列表及浏览器下载；脚本输出中的地址和访问口令已脱敏。没有把浏览器命令被拒绝记作通过。

## 文件分享下载实跑

执行命令 `python3 scripts/smoke_lanparcel_transfer_recovery.py --keep-temp-directory`，退出码 `0`。这是真实本地程序实跑，不是被拒绝的浏览器命令；脚本编译并启动本轮 Go 程序，再用脱敏形态的正式创建请求 `POST http://127.0.0.1:<临时端口>/api/upload?shareExpiresIn=10m`、`Content-Type: multipart/form-data; boundary=[自动生成]`、`X-Lanparcel-Token: [已脱敏]` 创建分享，服务返回 HTTP 201。实际 token、短链接和动态端口均未记录。

- 中文文件 `恢复后文件-重启验证.txt`：创建返回 HTTP 201，下载返回 HTTP 200，49 字节与源文件逐字节一致。
- 使用同一分享目录重启服务后，原分享再次返回 HTTP 200，下载内容仍逐字节一致。
- 将该分享过期后，文件元数据被隐藏，下载接口返回 HTTP 410，拒绝提供文件。
- 保留的真实 Linux 编译产物：`/data/factory-tmp/auto-20261220-lanparcel-transfer-release-recovery/lanparcel-smoke-transfer-recovery-yiyu1ixl/lanparcel`；临时目录为 `/data/factory-tmp/auto-20261220-lanparcel-transfer-release-recovery/lanparcel-smoke-transfer-recovery-yiyu1ixl`，大小 `9663364` 字节，SHA-256 `e6d55cba22b2b642ca8630d66d8aa92075c9cda39ecbcf80189611da0ba7d8e4`。

## 断言差异与脱敏

`scripts/smoke_share_expiry.py` 相对失败提交只有以下差异：

- 原行：`raise SmokeCheckError(f"Go build failed{':\n' + details if details else ''}")`
- 新增行：`suffix = f":\n{details}" if details else ""`
- 新行：`raise SmokeCheckError(f"Go build failed{suffix}")`

该差异只把构建错误消息的可选后缀提取到 `suffix` 变量。文件的完整 diff 只有此处；上传响应、活动分享下载、到期元数据隐藏和 HTTP 410 拒绝等断言未删除、跳过或弱化。新增的 `--keep-temp-directory` 只控制恢复实跑临时目录是否保留，默认仍使用自动清理的临时目录。

本轮运行 `gitleaks detect --source . --redact --no-banner`，退出码 `0`，扫描 2 个提交，未发现泄漏。CI 日志读取受未认证 API HTTP 403 阻塞，需取得 GitHub 只读日志权限后补录原始首个异常；在此之前不作根因结论。
