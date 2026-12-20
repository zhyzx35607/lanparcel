# Go CI 红灯复核与本地验证

复核日期：2026-12-20 UTC。

## 官方失败记录

- [官方失败运行 #133](https://github.com/zhyzx35607/lanparcel/actions/runs/50458633134)，运行 ID `50458633134`，对应提交 `ba9a8c4f48bde7e407f441a24a4b87716acb634f`。
- `test` job 的“功能测试”步骤运行 `go test ./...` 失败；[失败步骤](https://github.com/zhyzx35607/lanparcel/actions/runs/50458633134/job/155692830285#step:6:17)可见的关键错误只有 `Process completed with exit code 1`。页面没有给出失败断言、包名或堆栈，因而无法据此确定 CI 当时的底层原因；不把未知原因写成已修复。
- 该提交之后的 `1a37f7c` 只增加 README 验证说明，`3b55427` 只更新根目录 `lanparcel.exe`。两者都没有改 Go 源码、Go 测试或工作流；`go test ./...` 不消费 README 或此 exe。它们与该 Go 失败没有直接修复关系。
- 在失败提交 `ba9a8c4` 的干净归档副本和当前工作树分别运行同一条 `go test ./...` 均通过。因此这个官方失败在当前环境不可复现；本次复核确认了本地绿色，但没有推断或声称已修复一个未能复现的 Go 缺陷。

## Windows 可执行文件

`lanparcel.exe` 更新不是 Go CI 的必要夹具修复：`ci.yml` 的 Go 测试及端到端步骤从源码构建，工作流也没有读取根目录这个已跟踪 exe。更新它的产品价值是让仓库内的 Windows 独立程序跟上当时源码；旧文件的 Go build info 指向 `9eacfe4` 且 `vcs.modified=true`，新文件指向 `1a37f7c` 且工作树干净。

新文件 SHA-256 为 `a434ad24996245a4d0761b8d0b281397aba162722d884aae370f3c5dd360cdbd`。`go version -m lanparcel.exe` 显示 Go 1.22.2、Windows/amd64、`CGO_ENABLED=0`、`GOAMD64=v1`、VCS revision `1a37f7c780b288d849aa31528bbb6c4031c291f6`。与该来源匹配的构建命令为：

```sh
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -o lanparcel.exe .
```

这是从源码重建该 Windows 程序的方法；不宣称不同环境能逐字节复现已提交文件。

## 本地 CI 命令

以下 Go 与浏览器命令对应 `.github/workflows/ci.yml` 中的 `run` 步骤：

```sh
test -z "$(gofmt -l .)"
go vet ./...
go test ./...
go test ./internal/e2e -run '^TestTransferE2E$' -count=1
npm ci
npx playwright install --with-deps chromium
python3 scripts/smoke_share_qr.py
npm run test:share-lifecycle
```

构建矩阵命令也保持工作流原样；在临时源码目录执行，避免把构建产物写到仓库：

```sh
build_dir=$(mktemp -d)
git archive HEAD | tar -x -C "$build_dir"
(
  cd "$build_dir"
  GOOS=linux GOARCH=amd64 go build .
  GOOS=windows GOARCH=amd64 go build .
  CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build ./...
)
```

## 实跑结果

2026-12-20 在 Linux、Go 1.22.2、Node.js 22.23.1、Playwright 1.65.2 环境执行上述全部命令，结果如下：

- 格式检查、`go vet ./...`、当前工作树 `go test ./...` 和 CLI 端到端测试均通过；失败提交的归档副本 `go test ./...` 也通过。
- `npm ci` 安装成功且报告 0 vulnerabilities；Chromium 安装、二维码浏览器冒烟和分享生命周期冒烟均通过。
- 二维码冒烟从真实上传响应打开分享短链，验证渲染二维码解码值、页面地址、剪贴板链接均匹配该次分享链接，并成功下载上传文件；生命周期冒烟验证分享有效与过期路径，过期下载返回 HTTP 410。
- Linux/amd64、Windows/amd64、macOS/arm64 三个工作流构建命令均通过。
- `gitleaks detect --no-git --source . --redact --no-banner` 未发现泄漏；`git diff --check` 通过。

该工作流仅在推送 `main` 或目标为 `main` 的 PR 上触发。仅推送任务分支不会产生官方 CI 运行；本地全绿不等于最终提交已有官方绿色状态，只有目标分支/PR 触发后对应最终提交的官方结果才能确认这一点。
