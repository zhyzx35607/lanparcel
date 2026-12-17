# 手机一次上传多个文件并查看逐项结果：页面审计

## 复现

在仓库根目录运行 `bash scripts/smoke_multi_file_upload.sh`。脚本会构建并启动真实 `lanparcel serve` 命令行程序，在 Playwright 的 390 × 844 移动端视口打开其真实首页 `/`，通过首页文件选择控件一次提交三个 fixture 文件。

## 核验结果

- 页面分别显示成功文件、注入一次临时 HTTP 503 的失败文件，以及重名上传文件的逐项状态；首轮每个文件恰有一个上传请求。
- 点击失败项的重试后，该文件上传请求增至两次，另外两项仍各一次；成功项没有被重新上传。
- 成功文件经网页下载并与 fixture 逐字节比较；下载重名副本和原文件也分别与各自 fixture 逐字节比较。
- 上传重名文件时，既有 `sample-collision.txt` 内容保持不变，新文件另存为 `sample-collision (1).txt`；网页列表和下载链接均可见，不存在静默覆盖。
- 截图在首轮逐项状态可见时生成；访问口令与分享 ID 在 DOM 文本、属性和输入值中脱敏，二维码元素经计算样式检查后均不可见。

## 证据

- 冒烟机读结果：`docs/verification/artifacts/multi-file-upload/run.json`，含逐项请求次数、重复文件名处理结果、下载字节 SHA-256 和截图 SHA-256。
- 移动端脱敏截图：`docs/verification/artifacts/multi-file-upload/mobile-results.png`（390 × 3928 PNG；视口宽度 390 px，页面全长截图）。
- 可执行审计断言：`scripts/verify_multi_file_upload.mjs`；快捷入口：`scripts/smoke_multi_file_upload.sh`。

## CI 端到端失败修复

命令行端到端测试在验证短有效期文件时，原先先启动两秒有效期的文件夹上传验证，再下载最初设置为两秒有效期的文件；文件夹流程耗尽了前一个文件的有效期，导致仍有效期内下载的断言不稳定。现在先完成文件夹有效期验证，再上传五秒有效期文件，并在上传响应后立即验证下载，再检查列表有效期，最后验证到期后拒绝下载。该调整保留到期前、到期后两项行为断言，没有跳过或放宽测试。
