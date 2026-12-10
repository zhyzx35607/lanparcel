# Lanparcel：局域网文件与文字传输

Lanparcel 是一个开源的局域网传输工具。电脑启动服务后，手机或另一台电脑打开网页即可浏览、上传和下载文件，也可以互发文字、代码片段和链接。网页随 Go 程序内嵌，无需安装手机应用、注册账号或连接云服务。

## 功能

- 浏览分享目录及子目录，搜索、上传和下载文件，也可将多个文件打包为 ZIP 下载。
- 一次选择或拖放多个文件，查看上传进度和处理结果。普通文件遇到重名时会另存副本，不会覆盖已有文件。
- 一次选择整个文件夹，保留所选文件夹名称和多层相对路径。页面会显示目录树、文件数量、总大小、整体进度及逐文件结果。
- 文件夹上传前可选择跳过已有同名文件，或另存副本。不同目录中的同名文件会分别保存。浏览器不提供空目录，因此空目录不会上传或保留。
- 在电脑和手机之间发送文字、代码片段和链接。便签显示来源设备和时间，保存在服务所在电脑，重启后仍可查看。
- 创建限时上传请求并分享访客链接。访客可上传文件到指定目录，但不能浏览分享目录。
- 每次启动生成新的访问口令，网页和二维码链接均使用该口令。

## 快速开始

需要安装 Go 1.22.2 或更高版本。在终端运行以下命令，即可启动服务并创建 `./share` 分享目录：

```sh
go run github.com/zhyzx35607/lanparcel@latest serve --dir ./share
```

也可以先安装命令行程序，再从任意目录运行：

```sh
go install github.com/zhyzx35607/lanparcel@latest
lanparcel serve --dir ./share
```

终端会显示二维码和局域网访问地址。让设备连接到可互相访问的局域网，然后用手机扫码或在浏览器打开该地址。

默认监听端口为 `8080`。可用 `--port` 指定端口；电脑有多个网络接口时，可用 `--lan-ip` 指定访问地址，或用 `--interface` 选择网卡：

```sh
go run github.com/zhyzx35607/lanparcel@latest serve --dir ./share --port 9000
go run github.com/zhyzx35607/lanparcel@latest serve --dir ./share --lan-ip 192.168.1.23
go run github.com/zhyzx35607/lanparcel@latest serve --dir ./share --interface wlan0
```

运行 `lanparcel serve --help` 可查看服务选项。退出服务时，在终端按 `Ctrl+C`。

## 上传文件夹

在网页中先打开接收文件的目标目录，再选择“选择文件夹”并选中本地目录。Lanparcel 会保留所选目录名称及其内部的多层相对路径，因此不同子目录中的同名文件不会冲突。确认目录树、文件数和总大小后，选择重名处理方式并上传。上传过程中页面显示整体进度，完成后逐一列出成功、跳过或失败的文件。

文件夹选择需要浏览器提供文件的相对路径。浏览器不支持目录选择时，网页会提示改用“选择文件”进行普通多文件上传。浏览器不会将空目录作为文件提交，所以接收端不会创建空目录。

上传文件只会写入网页当前打开的分享目录或其子目录。普通多文件上传遇到重名时自动另存；文件夹上传则按用户选择跳过或另存副本。

## 收发文字

打开同一个服务地址，在“文字便签”区域填写设备名称和要发送的文字、代码或链接，然后发送。另一台设备打开或刷新页面即可查看。便签保存在服务所在电脑，服务重启后仍可查看；可展开、复制或手动删除便签。Lanparcel 不读取系统剪贴板，只传输用户在页面中主动输入并发送的内容。

## 限时上传请求

在工作台的“限时上传请求”区域创建请求，设置有效期和接收目录，然后将生成的访客链接发给对方。接收目录是相对于分享目录的路径，留空时使用分享目录根目录；例如填写 `收件/项目A`，文件会保存到 `./share/收件/项目A`。请求到期或关闭后，访客链接不再接受上传。请求记录保存在服务进程内存中，服务重启后旧链接失效，已接收的文件仍保留在磁盘上。

也可以通过 CLI 管理请求。先在一个终端启动服务：

```sh
lanparcel serve --dir ./share --port 8080
```

CLI 默认连接 `http://127.0.0.1:8080`。设置 `LANPARCEL_URL` 指定地址，并设置 `LANPARCEL_TOKEN` 为服务启动时显示的访问口令。也可以将 `LANPARCEL_URL` 设为终端显示的完整访问地址（含 `?token=...`）：

```sh
export LANPARCEL_URL='http://127.0.0.1:8080'
export LANPARCEL_TOKEN='替换为服务启动时显示的访问口令'
```

然后在另一个终端创建、列出、查看或关闭请求：

```sh
lanparcel request create --expires 24h --dir ./some-subdir
lanparcel request list
lanparcel request show <请求编号>
lanparcel request close <请求编号>
```

`--expires` 使用 Go 时长格式，例如 `30m`、`24h` 或 `72h`。`--dir` 是相对于分享目录的接收路径。运行 `lanparcel request --help` 查看命令说明。访客链接本身是上传凭据，请只发送给预期的接收者。

## 构建可执行程序

在项目源码目录中运行以下命令，当前操作系统会生成可执行程序：

```sh
go build -o lanparcel .
./lanparcel serve --dir ./share
```

Windows 请将输出名改为 `lanparcel.exe`，并运行 `lanparcel.exe serve --dir .\share`。如需交叉编译，可设置 `GOOS` 和 `GOARCH`，例如：

```sh
GOOS=darwin GOARCH=arm64 go build -o lanparcel .
GOOS=linux GOARCH=amd64 go build -o lanparcel .
```

## 开发与验证

```sh
go test ./...
go vet ./...
```

真实浏览器验证文件夹上传流程需要 Node.js、npm 和 Chromium。安装 Node 依赖后运行：

```sh
npm ci
npx playwright install chromium
npm run test:browser
```

浏览器测试会在系统临时目录创建样例文件、构建并启动服务，验证多层目录、文件内容、进度以及重名跳过和另存行为。

## 许可证

本项目按 [MIT 许可证](LICENSE) 发布。
