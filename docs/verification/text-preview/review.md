# 文本预览审查材料

## 完整实际补丁

`complete.patch` 是相对 `origin/main` 的可应用二进制补丁快照，覆盖本次文本预览实现、测试、媒体回归验证、浏览器截图、完整 `run.json` 和本审查材料。为避免补丁文件递归包含自身，快照仅排除 `complete.patch` 本身；可用以下命令复现其余差异：

```sh
git diff --binary origin/main -- . ':(exclude)docs/verification/text-preview/complete.patch'
```

## 上次传输修复拒绝审阅

本轮工作区是浅克隆，`.git/shallow` 将历史边界标在 `ce8dfbb`。审查时 `git log --all`、`git reflog --all` 只显示基线 `ce8dfbb`、文本预览提交 `1d6224b` 及本分支引用；`git fsck --full --no-reflogs --unreachable` 没有发现不可达对象。因此当前仓库中没有可核对的上次传输修复补丁、拒绝意见或对应评审记录，无法可靠列出“被拒差异”或归因拒绝原因；本材料不根据结果猜测原因。

现有 `docs/verification/artifacts/ci-static-transfer-recovery/` 只能证明其记录的 CLI 中文文件传输和同一接收目录重启后再次传输成功：`events.log` 记录两次发送及 SHA-256 匹配，`hashes.tsv` 保存发送端与接收端匹配值。它没有记录一次被拒的代码补丁或拒绝意见，故不能弥补上述来源证据缺口。若需完成差异级复盘，仍需提供被拒补丁或评审评论。

## 媒体断言回归审阅

- `scripts/verify-media-preview.mjs` 中 JPEG、PNG 的 HTTP 状态、MIME、实际解码尺寸检查，以及 MP3 的按需请求、Range、播放器加载、跳播、播放、下载和到期检查均保留。原来“文本不应有预览地址”的断言按新需求改为“文本有预览地址”，并新增 UTF-8 纯文本、原文一致和 `nosniff` 检查。
- `internal/server/share_test.go` 中 JPEG、PNG、MP3 的预览响应及 Range 检查未删减。原“文本不提供预览”的预期替换为 TXT、MD、JSON 文本预览与下载字节不变断言；另增不支持类型、UTF-8 截断边界、过期和已结束分享拒绝预览断言。
- 本次 `scripts/smoke_text_preview.py` 补充浏览器响应与原下载链接分享 ID/文件序号的逐项对应验证、全部预览安全响应头验证和执行步骤记录，没有放宽既有内容、截断、DOM 文本化或下载字节断言。

## 浏览器执行记录

完整记录见 `run.json`，截图见 `text-preview.png`。运行记录保存脱敏端点、Chromium 版本、每个浏览器操作、响应头、文件大小与 SHA-256；不保存真实分享 ID 或访问凭据。通过记录包含五次预览响应，均与相应原下载链接的分享及文件序号对应，全部为 UTF-8 纯文本并带 `nosniff`；还记录中文、缩进和换行原样显示、HTML 字面量未解析为 DOM、关闭后重开及切换文件、大文件 262144 字节截断，以及原下载字节与源文件一致。
