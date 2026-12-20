# CI 修复与文件分享交付验证（Round 3）

验证日期：2026-12-20（UTC）

## 结论与阻塞项

本机 Linux amd64（Go 1.22.2、Node.js 22.23.1）按 `.github/workflows/ci.yml` 中的命令逐项执行，格式、静态检查、Go 测试、浏览器分享检查、生命周期检查及三项构建矩阵均退出码为 `0`。候选及本轮拟提交差异均未修改 Go 源码，因此没有可归因于历史 Go 测试失败的代码修复。这证明当前代码在本机检查通过，不证明历史失败已修复。

失败运行 `50458633134` 的 head SHA 为 `ba9a8c4f48bde7e407f441a24a4b87716acb634f`，失败步骤为“功能测试”（`go test ./...`）。本轮无法取得该步骤原始日志，因而**首个有效错误未知，历史根因与最小修复仍受阻**。未找到可归因于该失败的 Go 代码修复，也不将本机通过表述为该次 CI 已修复。已记录的 GitHub API 查询于 2026-12-20 10:11:26 UTC 返回 HTTP 403、剩余请求额度为 0；未认证的运行页面请求 30 秒内无响应。取得原始失败日志前，此项保持受阻。

## 修复前后对照

| 检查 | 基线 `ba9a8c4` | 候选 `5b293e5` 工作树 | 结论 |
| --- | ---: | ---: | --- |
| `test -z "$(gofmt -l .)"` | 0 | 0 | 两边通过 |
| `go vet ./...` | 0 | 0 | 两边通过 |
| `go test ./...` | 0 | 0 | 两边通过；候选测试日志列出所有 Go 包结果 |
| `go test ./internal/e2e -run '^TestTransferE2E$' -count=1` | 0 | 0 | 两边真实运行 CLI 端到端传输测试 |

上述基线与候选运行只能说明相同本机环境下未复现失败，不能替代失败运行的首错日志。基线和候选对应的本地记录为 `/tmp/lanparcel-evidence-round3/base/` 与 `/tmp/lanparcel-evidence-round3/current/`；本轮终次复跑的命令、退出码、状态表和脱敏输出保存在 `/tmp/lanparcel-evidence-round3/final/`，其中 `status.tsv` 中每条命令均为退出码 `0`。

## 当前检查记录

以下命令均在候选代码工作树执行，且退出码为 `0`：

| 命令 | 退出码 | 关键结果 |
| --- | ---: | --- |
| `test -z "$(gofmt -l .)"` | 0 | 无未格式化 Go 文件 |
| `go vet ./...` | 0 | 无诊断 |
| `go test ./...` | 0 | 根包、`internal/e2e`、`internal/server`、`qr_share`、`recent_transfers`、`text_transfer` 均通过；无测试文件的包正常报告 |
| `go test ./internal/e2e -run '^TestTransferE2E$' -count=1` | 0 | CLI 端到端传输通过 |
| `npm ci` | 0 | 锁定依赖安装完成 |
| `npx playwright install --with-deps chromium` | 0 | Chromium 安装完成 |
| `python3 scripts/smoke_share_qr.py` | 0 | 浏览器打开分享页；二维码、显示地址及剪贴板地址相符；浏览器和 HTTP 下载字节均与上传文件相符 |
| `npm run test:share-lifecycle` | 0 | 有效期内文字分享可读；模拟到期后正文不再返回、页面显示失效状态、详情脱敏且下载为 HTTP 410 |
| `env GOOS=linux GOARCH=amd64 go build .` | 0 | Linux amd64 构建通过 |
| `env GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build ./...` | 0 | macOS ARM64 交叉构建通过 |
| `env GOOS=windows GOARCH=amd64 go build .` | 0 | Windows amd64 构建通过 |
| `python3 scripts/smoke_lanparcel_ci_recovery.py` | 0 | 正式 Go 程序在临时目录启动；上传返回 HTTP 201；有效分享页与下载为 HTTP 200，下载字节与临时源文件相同；短期分享自然到期后下载为 HTTP 410、元数据脱敏；24 小时分享仍可访问和下载 |
| `python3 scripts/smoke_share_expiry.py` | 0 | 旧入口兼容通过；短期到期返回 HTTP 410，长期分享仍可访问和下载 |

该检查中的短期分享标识、启动令牌、随机本机端口和临时绝对路径未写入记录。两个正式程序冒烟测试使用临时分享目录，并在退出时清理进程与临时文件。

## 范围与差异审计

- `.github/workflows/ci.yml` 相对基线 `ba9a8c4` 无差异；格式、`go vet`、完整 `go test`、指定 CLI E2E、浏览器依赖安装、Chromium 安装、二维码冒烟、分享生命周期测试及构建矩阵均保留。
- 平台矩阵仍为 Linux amd64、macOS ARM64 和 Windows amd64；只有 macOS ARM64 交叉构建设置 `CGO_ENABLED=0`。README 已修正为与 YAML 一致，并明确恢复脚本不替代完整 CI。
- `scripts/smoke_lanparcel_ci_recovery.py` 与基线提交 `ba9a8c4` 中的 `scripts/smoke_share_expiry.py` 逐字节相同（两者 SHA-256 均为 `5a72965a80fd3b07d5b3d5b03d00cc121f9c20421245d8e091b69e79360ca5b7`）；当前旧路径仅作兼容入口并调用同一 `main()`。因此原测试、断言及检查范围完整保留，且新旧入口均已实跑通过。
- 撤回了不必要的 `lanparcel.exe` 变更：回到基线二进制 SHA-256 `d0da8989ef027bfeedddd4a6a37db6a004d97cacfc1ec0a7310c0be155df85db`。Windows 构建只用于 CI 矩阵验证，不需要将本地构建产物作为源码修复提交；最终变更不依赖或宣称该二进制更新。

## 最终状态

本地 CI 命令全部通过；脚本检查范围、工作流和平台矩阵未缩减；正式程序分享交付及过期流程已实测。**历史失败运行的根因仍未确定，须在取得运行 `50458633134` 的原始失败日志、首个有效错误并完成对应提交复现前，维持 RCA 受阻，不得宣称历史 CI 故障已修复。**

最终文本差异及终次日志的高置信凭据模式扫描无命中；扫描摘要保存在 `/tmp/lanparcel-evidence-round3/final/secret-scan.log`。`git diff --cached --check` 通过。
