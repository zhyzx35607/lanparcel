# 构建矩阵恢复与真实文件收发验证

## 结论范围

官方 CI 运行 #107（2026-12-18 07:30:38–07:31:35 UTC）对应提交 `645acf580e28b1a168f7d94c67e409c330647d45`，结论为成功。该结论证明这次运行中的既有测试、静态检查和三个构建矩阵任务都通过；它不证明 macOS 或 Windows 二进制已在目标系统上运行，也不解释前一运行的端到端测试失败根因。

- [官方运行 #107](https://github.com/zhyzx35607/lanparcel/actions/runs/50248681580)：PR 事件，4 个任务均成功，3 个构建任务均完成。
- [先前失败运行 #92](https://github.com/zhyzx35607/lanparcel/actions/runs/50112228939)：对应提交 `c362b5ff2d372c3d61e8fd393cc7408d16a9df46`，仅 `test` 任务失败。
- 本地完整命令输出保存在 [artifacts/build-matrix-recovery/local-ci.log](artifacts/build-matrix-recovery/local-ci.log)。本地使用 Go `go1.22.2 linux/amd64`；执行环境为 Linux/amd64。

## 官方运行 #107 逐任务结果

以下状态来自该运行的任务/步骤元数据。由于本环境无法读取该运行的工作流日志，步骤 stdout/stderr 不在此冒充为已取得的官方原始日志。

| 任务 | 步骤结果（按官方步骤号） | 任务结论 |
| --- | --- | --- |
| `test` | 1 Set up job=`success`; 2 checkout=`success`; 3 setup-go=`success`; 4 格式检查=`success`; 5 `go vet ./...`=`success`; 6 `go test ./...`=`success`; 7 CLI E2E=`success`; 13 setup-go 清理=`success`; 14 checkout 清理=`success`; 15 Complete job=`success` | `success` |
| `build (linux, amd64)` | 1 Set up job=`success`; 2 checkout=`success`; 3 setup-go=`success`; 4 目标构建=`success`; 5 macOS 交叉构建=`skipped`; 6 HTTP smoke=`success`; 11 setup-go 清理=`success`; 12 checkout 清理=`success`; 13 Complete job=`success` | `success` |
| `build (ubuntu-latest, darwin, arm64)` | 1 Set up job=`success`; 2 checkout=`success`; 3 setup-go=`success`; 4 普通目标构建=`skipped`; 5 macOS ARM64 交叉构建=`success`; 6 HTTP smoke=`skipped`; 11 setup-go 清理=`success`; 12 checkout 清理=`success`; 13 Complete job=`success` | `success` |
| `build (windows, amd64)` | 1 Set up job=`success`; 2 checkout=`success`; 3 setup-go=`success`; 4 Windows 目标构建=`success`; 5 macOS 交叉构建=`skipped`; 6 HTTP smoke=`skipped`; 11 setup-go 清理=`success`; 12 checkout 清理=`success`; 13 Complete job=`success` | `success` |

构建矩阵和运行边界：

- Linux/amd64 在 Ubuntu Runner 上构建，并在同一 Linux 主机实际启动当前平台产物，执行 HTTP 文件收发 smoke。
- macOS ARM64 在 Ubuntu Runner 上以 `CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build ./...` 交叉构建；没有在 macOS 上启动或运行。
- Windows/amd64 在 Ubuntu Runner 上以 `GOOS=windows GOARCH=amd64 go build .` 交叉构建；没有在 Windows 上启动或运行。

## 覆盖未缩减

本轮 `.github/workflows/ci.yml` 的差异只把 push 分支过滤由 `main` 扩展为 `**`；PR 仍过滤 `main`。`test` 中格式检查、静态检查、完整 Go 测试和指定 CLI E2E 均保留；构建矩阵中的 Linux/amd64、macOS/arm64、Windows/amd64 三个目标及 Linux HTTP smoke 条件均保留。官方运行 #107 对应提交 `645acf580e28b1a168f7d94c67e409c330647d45`，四个任务和每个报告步骤的结论与上述矩阵一致，没有通过删任务、删命令或放宽条件来换取全绿。

本轮没有新增或修改多文件 ZIP 打包下载实现。该功能已存在于基线 `origin/main`（`2970ce383352f2a7f903ac53d8adaa5e25a4be7d`）；本轮变更仅涉及 CI push 触发条件和验证记录，不把 ZIP 功能混入此修复。

## 原失败步骤：保留诊断阻塞

| 项目 | 可核实事实 |
| --- | --- |
| 官方失败 | 运行 #92，提交 `c362b5ff2d372c3d61e8fd393cc7408d16a9df46`，`test` 任务的步骤 7 `go test ./internal/e2e -run '^TestTransferE2E$' -count=1` 为 `failure`；可见步骤注释只有 `Process completed with exit code 1.`。步骤 1–6 成功；其他三个构建任务成功。 |
| 原始日志 | 曾尝试下载原运行日志，GitHub 返回 HTTP 403 `Must have admin rights to Repository.`；2026-12-18 07:57 UTC 再次请求日志和任务 API，也都返回 HTTP 403，日志 API 报 API rate limit exceeded。经脱敏的请求结果见 [run-92-log-access.txt](artifacts/build-matrix-recovery/run-92-log-access.txt)。失败步骤完整 stdout/stderr 仍不可得，因此具体内部报错未知。 |
| 本地复现 | 在该提交的隔离 worktree、Go `go1.22.2 linux/amd64` 下重跑同一命令，结果通过（27.616 秒）；完整输出见 [failed-e2e-local-reprobe.log](artifacts/build-matrix-recovery/failed-e2e-local-reprobe.log)。本地未复现官方失败。 |
| 报错—代码差异—依据 | 唯一可见报错是步骤退出码 1，没有断言、panic、网络错误或其他详细 stderr 可供定位；同一命令在失败提交本地通过。因而没有可证实的最小代码差异或修复依据，本轮不修改 E2E 代码，也不声称修复了根因。 |

因此，**运行 #107 全绿，但运行 #92 的 E2E 根因诊断仍阻塞**。本记录不宣称根因已修复；需要有权限者提供运行 #92 的完整步骤日志，或后续取得稳定复现后，才能按“报错—代码差异—修复依据”闭环。

## 本地完整验证输出

本地 Linux/amd64 按 `.github/workflows/ci.yml` 逐条执行的完整命令与输出见 [local-ci.log](artifacts/build-matrix-recovery/local-ci.log)，其中包含本机构建程序后启动、HTTP 上传、匿名读取分享详情和逐字节下载比较的完整 smoke 输出。macOS ARM64 与 Windows/amd64 均仅交叉构建，未在目标操作系统运行；Linux/amd64 smoke 才实际在 Linux 上执行。
