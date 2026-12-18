# 分享二维码浏览器实跑记录

实跑日期：2026-12-18 UTC。运行环境为 Ubuntu、Go 1.22.2、Node.js 22.23.1、Python 3.12.3 和 Playwright 1.65.2。

按 `.github/workflows/ci.yml` 中浏览器 job 的顺序执行：

```sh
npm ci
npx playwright install --with-deps chromium
python3 scripts/smoke_share_qr.py
```

冒烟脚本构建并启动真实 Go 服务，使用带访问 token 的工作台接口上传样例文件，再让 headless Chromium 从上传响应中的分享短链打开分享入口。浏览器等待二维码图片实际加载，对图片元素截图，并用 Go QR 解码器解码该截图；解码结果与本次上传生成的分享短链逐字相等。页面地址输入框及点击“复制链接”后读取的剪贴板内容也分别与当前短链逐字相等。浏览器还确认分享列表仅显示上传的样例文件，下载文件名和字节与上传内容一致；独立 HTTP 下载检查同样通过。浏览器页面没有 JavaScript 错误。

实跑通过，脚本输出如下。唯一分享 ID 已脱敏；地址相等断言是在完整短链上执行的，临时服务、截图和下载文件均在脚本退出时清理。

```json
{
  "sharePage": "opened from the uploaded short URL",
  "renderedQRCode": "decoded and matches current share URL",
  "displayedAddress": "matches current share URL",
  "clipboardAddress": "matches current share URL",
  "fileList": "one uploaded file shown",
  "browserDownload": "matches uploaded file",
  "httpDownload": "matches uploaded file",
  "shareURL": "http://127.0.0.1:39733/s/[redacted]",
  "workbenchToken": "redacted"
}
```
