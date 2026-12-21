# 分享链接与多文件下载红灯复核（Round 2）

验证日期：2026-12-21

## 红灯记录与异常边界

- 本轮失败运行：[CI #146](https://github.com/zhyzx35607/lanparcel/actions/runs/50694550659)，失败 job：[test / 156429236797](https://github.com/zhyzx35607/lanparcel/actions/runs/50694550659/job/156429236797)。完整失败 SHA：`161d7d9f0f204d0055cd1f1d347cc577d3fdf94d`。
- 失败步骤是 `功能测试`，原命令为 `go test ./...`。GitHub 页面可见该步骤以 exit 1 结束，但完整日志要求登录；本地 `gh auth status` 显示未登录，未认证 Actions API 请求因共享出口 IP 达到 rate limit 返回 HTTP 403。
- **首个有效异常未知，根因未确认。** 目前只有“`功能测试` exit 1”这一摘要，没有 Go 测试失败文本、包名或栈信息；它不是可据以定位根因的异常。不得把本地成功复跑描述为原 CI 异常，也不宣称已证明因果修复。
- 在失败 SHA 的 detached worktree `/tmp/lanparcel-round2-red-161d7d9` 重跑原命令 `go test ./...`，并隔离 `GOCACHE` 确保实际重新执行而非读取测试缓存；逐包均通过、exit 0。逐包输出见 [`artifacts/current-download-ci-round2.log`](artifacts/current-download-ci-round2.log)。因此现有证据不支持继续改产品代码。

## 与前两轮逐项对照

| 轮次 / SHA | 对应工作与证据 | 对本轮 `go test ./...` 红灯的结论 |
| --- | --- | --- |
| 第一轮：恢复文件分享下载；失败运行 [#133](https://github.com/zhyzx35607/lanparcel/actions/runs/50458633134)，失败 SHA `ba9a8c4f48bde7e407f441a24a4b87716acb634f`，后续记录提交 `10ddd525fd642bb7d6d46434a40edc8ea75ca13f` | [`transfer-release-recovery-round2.md`](transfer-release-recovery-round2.md) 记录正式程序创建分享、49 字节下载、重启后再下载及到期 HTTP 410；该记录注明 `scripts/smoke_share_expiry.py` 只有错误消息格式调整，未删改分享下载断言。#133 的首个有效异常同样未取得。 | 证明下载流程实跑成功，但不能证明它修复 #146 的 Go 测试红灯。 |
| 第二轮：分享页多选 ZIP；失败运行 [#146](https://github.com/zhyzx35607/lanparcel/actions/runs/50694550659)，失败 SHA `161d7d9f0f204d0055cd1f1d347cc577d3fdf94d` | 与前一提交相比，实际改动涉及 `.github/workflows/ci.yml`、`internal/server/receive_address_test.go`、`internal/server/server.go`、`internal/server/share_test.go`、`scripts/smoke_selected_files_zip.py`、`webui/static/share.html`、`webui/static/share.js`；加入浏览器多选队列、服务端 ZIP 路径及相应测试。完整补丁可由 `git diff --binary 10ddd525fd642bb7d6d46434a40edc8ea75ca13f 161d7d9f0f204d0055cd1f1d347cc577d3fdf94d` 审阅。 | #146 失败命令在同一 SHA 本地通过，未复现红灯；因 Actions 原始失败 stdout 不可读，不能把多选实现或任一测试断言认定为根因。 |
| 本轮：增加正式分享链接下载验证；绿灯运行 [#147](https://github.com/zhyzx35607/lanparcel/actions/runs/50704444247)，提交 `fbd1fa1ac6d55fd5746f1871b214269014974e38` | 与 #146 失败 SHA 的实际补丁仅改 `.github/workflows/ci.yml`、`README.md`，新增 `scripts/smoke_lanparcel_current_download_ci.py`，无前后端产品代码改动。可直接审阅[提交比较补丁](https://github.com/zhyzx35607/lanparcel/compare/161d7d9f0f204d0055cd1f1d347cc577d3fdf94d...fbd1fa1ac6d55fd5746f1871b214269014974e38)，或运行 `git diff --binary 161d7d9f0f204d0055cd1f1d347cc577d3fdf94d fbd1fa1ac6d55fd5746f1871b214269014974e38`。 | 增加真实程序 + Chromium 的创建分享、单文件及 ZIP 下载核验；这只验证下载行为，不证明或声称修复 #146 未知的 Go 异常。 |

## 浏览器下载与 CI 绿灯

- 真实 GitHub 绿灯为 [CI #147](https://github.com/zhyzx35607/lanparcel/actions/runs/50704444247)，运行提交是 `fbd1fa1ac6d55fd5746f1871b214269014974e38`；该 PR workflow 的 `test`、`browser-smoke` 和构建矩阵均成功。`browser-smoke` job [156460640579](https://github.com/zhyzx35607/lanparcel/actions/runs/50704444247/job/156460640579) 状态成功、耗时 49 秒。
- 工作流实际步骤名为“真实浏览器分享链接下载冒烟”，对应命令见 `.github/workflows/ci.yml`：通过 Node 取得 Playwright Chromium 路径，再以锁定的 Python Playwright 环境运行 `scripts/smoke_lanparcel_current_download_ci.py`。该脚本启动正式 Go 程序，创建公开分享，再由 Chromium 打开分享页，执行单文件下载和勾选多文件 ZIP 下载。
- GitHub #147 的公开页面确认 workflow 状态 Success、`browser-smoke` succeeded（49 秒），但原始逐步 stdout 需要登录；下列可核验输出是本地按 YAML 命令在同一 SHA 上运行所得，不冒充 GitHub 隐藏日志。单文件为 49 字节，SHA-256 `4402f143e2c5ec85fe9e9b4691aadc8a922ab638d69d9ea5cd74ef1bea215d21`；ZIP 两项分别为 24 字节、SHA-256 `84af4332e0aab0aee41eda8cf09c2d42f4159188027d5281ece36bd5305accce`，以及 33 字节、SHA-256 `c6b3305c267ccfb46b0c3cd9e84f18e979f8626aad0b225e83bf43046823eb90`。脚本逐字节比对通过，创建分享 HTTP 201，浏览器 console/page errors 与 HTTP 5xx 均为 0。
- 同一绿色 workflow 也执行“真实浏览器所选文件 ZIP 冒烟”（`scripts/smoke_selected_files_zip.py`），本地 YAML 命令复跑 exit 0：单文件下载核对通过，队列选中的两项 ZIP 内容 SHA-256 分别匹配源文件；预期的失效文件 HTTP 404 被独立断言通过。完整输出见随附日志。
- 日志中 `expectedMissingFileConsoleErrors` 保留该脚本对刻意删除的 fixture 文件所观察到的真实 HTTP 404 console 行（动态端口与分享 token 脱敏）；它是预期错误路径，不计入 `browserConsoleErrors`，该 smoke 的断言通过。

### 本地复跑记录器纠偏

- 初次本地复跑中，Chromium 首个有效错误是 `Socket path too long`；当时运行目录过长，且临时记录器未启用 `pipefail`，把浏览器进程失败误记成 exit 0。该次记录明确作废，不能算绿灯，也不是 #146 的 GitHub 首个异常。
- 随后将 `TMPDIR` 设为 `/tmp`、使用短 `RUNNER_TEMP`，并以 `set -Eeuo pipefail` 重跑 YAML 全部命令；两项浏览器 smoke 均真实 exit 0。随附日志只归档纠偏后的可信输出；这一环境问题不用于解释或声称修复 #146。
- 2026-12-21 再按 `.github/workflows/ci.yml` 中全部测试、浏览器冒烟与构建命令本地复跑，逐条 exit 0，最终输出 `ALL WORKFLOW COMMANDS PASSED`。`gitleaks detect --source . --redact --no-banner` 扫描 3 个提交、未发现泄漏；提交前另以 `git diff --cached --check` 检查补丁空白错误。

## NO_OP 结论

本轮没有复现新的产品回归，原始首异常仍不可见；结论是 **NO_OP（产品代码）**。只补充这份审计记录与脱敏的真实复跑日志，不追加无关代码修改。失败 SHA 的原命令复跑和当前 `.github/workflows/ci.yml` 全部命令均为 exit 0；绿色 Actions #147 的 `browser-smoke` job 成功。
