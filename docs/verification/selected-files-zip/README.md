# 接收页多文件打包下载验证

验证日期：2026-12-14。使用 `bash scripts/smoke_selected_zip.sh` 在真实 Chromium 浏览器中启动本地服务并执行端到端冒烟，结果为通过，退出码为 `0`。

- 从 5 个分享文件中勾选 4 个文件（共 `115 B`），确认空选择会显示提示，未勾选的 `未选择 文件.txt` 不进入 ZIP。
- 浏览器下载的 ZIP 只包含所选 4 个相对路径；脚本逐文件校验 SHA-256，且浏览器控制台、页面错误、HTTP 错误响应及失败请求均为空。
- `selected-files.png` 展示接收页所选状态；截图在生成前移除了含分享链接、二维码的面板。
- `results.json` 保留所选项、归档清单、哈希和浏览器诊断；`execution.log` 保留执行日志。两者均不记录分享编号、接收地址或访问口令。
- `selected-files.zip` 是本次真实浏览器下载产物；`exit-code.txt` 记录脚本退出码。

产物：`selected-files.png`、`selected-files.zip`、`results.json`、`execution.log`、`exit-code.txt`。
