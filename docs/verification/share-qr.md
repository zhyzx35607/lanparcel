# 分享二维码浏览器实跑记录

实跑日期：2026-12-22 UTC。运行环境为 Ubuntu、Go 1.22.2、Node.js 22.23.1、Python 3.12.3 和 Playwright 1.65.2。

按 `.github/workflows/ci.yml` 执行全部 CI job。Go 检查包括格式、`go vet ./...`、`go test ./...`、分享有效期冒烟、传输 E2E；浏览器 job 执行 `npm ci`、Chromium/绑定安装、所有浏览器冒烟和分享生命周期测试；构建 job 通过 Linux amd64、Windows amd64 和 macOS arm64 交叉构建。

二维码浏览器冒烟按工作流执行：

```sh
npm ci
npx playwright install --with-deps chromium
python3 scripts/smoke_share_qr.py
```

冒烟脚本构建并启动真实 Go 服务，使用带访问 token 的工作台接口上传样例文件，再让 headless Chromium 从本次上传生成的新分享短链打开内嵌分享页，避免依赖旧地址。浏览器等待二维码图片加载并截图，用 Go QR 解码器解码截图；解码出的地址、页面地址框内容和点击“复制链接”后读取的剪贴板内容均与本次当前分享短链逐字相等。

另外，浏览器拦截二维码图片请求以模拟二维码加载失败，并确认页面仍显示当前文本地址、隐藏不可用的二维码下载链接、给出清晰回退提示，且“复制链接”仍可将同一地址写入剪贴板。正常路径中分享列表仅显示上传的样例文件，浏览器下载和独立 HTTP 下载均与上传内容一致；页面没有 JavaScript 错误。

所有工作流命令及二维码端到端冒烟均实跑通过。脚本输出如下。唯一分享 ID 和工作台 token 已脱敏；地址相等断言是在完整短链上执行的，临时服务、截图和下载文件均在脚本退出时清理。

```json
{
  "sharePage": "opened from the uploaded short URL",
  "renderedQRCode": "decoded and matches current share URL",
  "displayedAddress": "matches current share URL",
  "clipboardAddress": "matches current share URL",
  "qrFailureFallback": "address remains visible and copyable",
  "fileList": "one uploaded file shown",
  "browserDownload": "matches uploaded file",
  "httpDownload": "matches uploaded file",
  "shareURL": "http://127.0.0.1:39733/s/[redacted]",
  "workbenchToken": "redacted"
}
```
