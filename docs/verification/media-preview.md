# 媒体预览浏览器验收

本步骤通过实际 Go 分享服务和浏览器验证 JPEG、PNG、WebP 图片图库的按需加载、MP3 预览，以及其它文件类型的下载行为。

## 样例文件

- [JPEG 风景图](media-preview/landscape.jpg)
- [PNG 风景图](media-preview/landscape.png)
- [MP3 试听音频](media-preview/tone.mp3)，时长约 4.5 秒
- [文本下载样例](media-preview/note.txt)

分享页也支持 `.webp` 图片。仓库当前没有 WebP 样例文件，取得 WebP 文件后可与 JPEG、PNG 一起上传，并按相同的图库步骤验收。

## 实际分享链接验收

1. 在仓库根目录运行 `go run . serve --dir ./share`。服务会在终端输出工作台访问地址和访问口令。
2. 在浏览器打开工作台地址，上传上述 JPEG、PNG、MP3 和文本样例。设置分享有效期后勾选这些文件，点击“创建分享链接”。
3. 在接收端浏览器打开刚创建的真实分享链接。确认 JPEG 和 PNG 的文件行显示“预览图片”，打开分享页时不会直接加载大图。
4. 点击 JPEG 文件旁的“预览图片”。确认浏览器此时才请求原图，响应状态为 HTTP 200、`Content-Type` 为 `image/jpeg`，并且图片已成功解码（`naturalWidth` 和 `naturalHeight` 大于 0）。确认图库显示大图、文件名和当前位置（例如“1 / 2”），首张图片的“上一张”处于禁用状态，“下一张”可以点击。点击“下一张”切换到 PNG，确认响应为 `image/png`，图片成功解码，文件名、当前位置和大图同步更新；点击“上一张”返回 JPEG，再点击“关闭预览”回到文件列表。
5. 在图库中点击“下载图片”保存当前图片，分别对 JPEG 和 PNG 下载结果运行 `cmp docs/verification/media-preview/landscape.jpg <JPEG 下载路径>` 与 `cmp docs/verification/media-preview/landscape.png <PNG 下载路径>`，确认下载的是原图。若加入了 WebP 文件，也应通过图库的“下载图片”下载并与源文件比较。
6. 在 MP3 文件旁点击“加载音频播放器”，确认播放器可以启动播放；将播放条拖到音频后半段，确认时间跳转且能继续播放。
7. 点击文本文件原有的下载按钮，保存后运行 `cmp docs/verification/media-preview/note.txt <下载后的文件路径>`，确认下载内容与原文件逐字节一致。其它未支持的文件类型应继续显示直接下载操作。

验收应从分享链接进入详情页，而不是直接访问文件接口；音频跳播也应在分享详情页的播放器中完成。
