# 大文件下载中断续传实测

运行 `python3 examples/resume_download/run_demo.py` 可启动 Lanparcel 服务，创建临时分享，并对下载连接实施限速与超时中断。演示保留中断后的本地文件，再用 curl `-C -` 从现有文件长度续传；源文件和最终文件均计算 SHA-256。服务使用随机端口，演示结束后停止并清理临时文件。当前 `serve` 默认监听所有网卡，因此请勿在不可信网络运行此演示。

## 实测记录

- 日期：2026-12-13（UTC）
- 环境：Go 1.22.2（linux/amd64）、Python 3.12.3、curl 8.5.0
- 源文件：16,777,216 字节；源文件 SHA-256：`fe645ddbb6736c7b61530d735070b2e811c7ea76936cc394a2df91c9425dc773`
- 人为中断：curl 限速 `128K` 并设置 1 秒超时；两次初始请求均为 HTTP 200，curl 以超时退出码 28 结束，并在磁盘留下部分文件。

| 下载入口 | 中断前本地字节数 | 中断响应 / 收到字节数 | 中断后本地字节数 | 续传响应 / 收到字节数 | 最终文件字节数 | 最终 SHA-256 |
| --- | ---: | --- | ---: | --- | ---: | --- |
| 分享单文件直链 | 0 | HTTP 200 / 200,704 | 200,704 | HTTP 206 / 16,576,512 | 16,777,216 | `fe645ddbb6736c7b61530d735070b2e811c7ea76936cc394a2df91c9425dc773` |
| 原工作台 `/api/download` 入口 | 0 | HTTP 200 / 158,976 | 158,976 | HTTP 206 / 16,618,240 | 16,777,216 | `fe645ddbb6736c7b61530d735070b2e811c7ea76936cc394a2df91c9425dc773` |

两条入口的最终文件哈希均与源文件一致。原下载入口的实测结论：支持真实中断后的断点续传；首次请求返回 HTTP 200，curl `-C -` 使用已有文件长度发起 Range 请求后返回 HTTP 206，并补齐剩余字节。此结论针对上述构建与本机服务实测，不代表尚未验证的其他版本或代理环境。

## 来源变化回归

上面的演示保持源文件不变，只验证同一版本的 Range 续传。针对下载中途替换文件的回归测试还验证了版本校验差异（2026-12-13 UTC）：

```text
$ go test ./internal/server -run 'Test(PublicShareDownloadResumesRangeAndRejectsChangedSource|PrivateDownloadRangeHasNoVersionValidation)$' -count=1 -v
分享直链来源变化回归：旧版本 ETag，HTTP 412，无 Content-Range，正文未包含任一版本内容
分享直链来源变化回归：不携带 If-Range，HTTP 412，无 Content-Range，正文未包含任一版本内容
分享直链初始 Range：HTTP 206，Content-Range="bytes 0-7/23"；携带旧 ETag 续传：HTTP 206
原工作台入口初始 Range：HTTP 206，Content-Range="bytes 0-7/19"；文件替换后携带旧 If-Range：HTTP 206，Content-Range="bytes 8-18/19"，返回替换版本分段
PASS
ok  github.com/zhyzx35607/lanparcel/internal/server  0.082s
```

断言含义：分享单文件直链使用分享创建时保存的 SHA-256；文件即使保持同大小、同修改时间，携带旧 `If-Range` 也不会返回可与旧片段拼接的 `206`，不带 `If-Range` 的请求同样返回 `412`。原工作台 `/api/download` 只有 `Last-Modified`，没有来源快照 `ETag`，同样条件下携带旧 `If-Range` 仍会返回替换版本的 `206` 分段。

普通 `curl -C -` 只发送本地文件长度对应的 `Range`，不会自动发送 `If-Range` 或 `ETag`。因此它不能独立完成来源版本校验：分享单文件直链仍会由服务端哈希检查拒绝变化；原工作台入口则可能把新旧版本拼在一起。源文件可能变化时，请删除未完成文件后重新完整下载。

## CI 状态

`.github/workflows/ci.yml` 配置了 `push` 与 `pull_request` 触发器，测试与构建 job 均设有 6 分钟超时。2026-12-13 推送提交 `f4ac698bf1ea22dbe0c79987834372ba7e52439b` 后，GitHub Actions CI 第 36 次运行显示 `completed successfully`，总耗时 37 秒；对应运行编号为 `49080164005`。本地工作流命令也全部通过。
