# Lanparcel：局域网文件传输

`lanparcel` 是一个独立开源的局域网文件传输工具。电脑启动服务后，手机扫描终端里的二维码即可打开网页，在指定目录中浏览、上传和下载文件；不需要安装手机客户端、注册账户或连接云服务。

## 功能

- 浏览分享目录和子目录，按文件名搜索。
- 从手机或电脑一次选择、拖放并上传多个文件；页面显示进度和结果，失败的文件可以手动重试。
- 下载单个文件，或将选中的多个文件打包为 ZIP 下载。
- 创建限时上传请求并分享访客链接；访客无需查看分享目录即可批量上传文件。
- 在请求管理页面查看收到的文件名、大小和上传时间，并直接打开或下载文件。
- 通过网页或 CLI 管理请求，可设置有效期和接收目录，也可提前关闭请求。
- 每次启动生成新的访问口令，二维码链接会携带口令。
- 上传遇到同名文件时自动另存，不覆盖已有文件。
- 网页资源随程序内嵌；服务可在没有外部服务的环境中运行。
- MIT 许可证，可在 Windows、macOS 和 Linux 上运行。

## 一键运行

需要安装 Go。打开终端，在电脑上运行：

```sh
go run github.com/zhyzx35607/lanparcel@latest serve --dir ./share
```

分享目录不存在时会自动创建。服务启动后，终端会显示访问二维码和局域网网址，例如：

```text
分享目录：/当前路径/share
局域网地址：http://192.168.1.23:8080/?token=...
请用手机扫描下方二维码，或在浏览器打开局域网地址。
```

电脑和手机连接同一个局域网后，用手机相机或扫码应用扫描二维码，即可在手机浏览器中上传照片；也可以在网页中浏览电脑里的文件并下载到手机。也可以在电脑浏览器打开终端显示的网址。

默认端口为 `8080`。可以指定端口；电脑有多个网络接口时，也可以选择要展示的局域网地址：

```sh
go run github.com/zhyzx35607/lanparcel@latest serve --dir ./share --port 9000
```

若电脑有多个局域网地址，可用 `--lan-ip` 选择要展示的地址，也可用 `--interface` 指定网卡：

```sh
go run github.com/zhyzx35607/lanparcel@latest serve --dir ./share --port 9000 --lan-ip 192.168.1.23
```

```sh
go run github.com/zhyzx35607/lanparcel@latest serve --dir ./share --interface wlan0
```

手机需要能够访问该地址；访客网络隔离、不同 Wi-Fi 或防火墙规则可能会阻止设备互通。

## 可执行程序

也可以先构建独立可执行文件，再在终端中启动。项目使用 Go 标准构建工具，不需要额外运行时服务。以下命令分别生成常见的 Windows、macOS 和 Linux 64 位程序：

```sh
# Windows（在 PowerShell 或命令提示符中运行）
go build -o lanparcel.exe .
lanparcel.exe serve --dir .\share

# macOS（Apple 芯片）
GOOS=darwin GOARCH=arm64 go build -o lanparcel .
./lanparcel serve --dir ./share

# Linux（amd64）
GOOS=linux GOARCH=amd64 go build -o lanparcel .
./lanparcel serve --dir ./share
```

如果在目标系统本机编译，通常只需运行 `go build -o lanparcel .`（Windows 将输出名改为 `lanparcel.exe`）。将生成的程序放入 `PATH` 中的目录后，可从任意目录执行 `lanparcel serve --dir ./share`。如需为其他处理器架构构建，请将 `GOARCH` 改为对应架构。

## 使用说明

启动时生成的访问口令只对本次服务有效。分享目录是网页可浏览和操作的文件范围；选择上传目录中的子目录后，文件会写入当前目录。下载链接也需要使用启动时提供的访问口令。停止服务可在启动服务的终端按 `Ctrl+C`。

局域网传输受所在网络和电脑防火墙设置影响。请确保手机和电脑接入同一个可互相访问的局域网，并允许所选端口的本机入站连接。不要将服务端口转发到公网或在不可信网络中分享访问二维码。

## 限时上传请求

启动 `serve` 后，在浏览器打开终端显示的访问地址（该地址包含本次启动的访问口令），即可在“限时上传请求”区域创建和管理请求。选择有效期并填写接收目录后创建，页面会提供可复制的访客链接。有效期从创建时开始计算，到期后访客不能再上传；也可以随时关闭请求。访客链接只允许上传到该请求，访客不会看到分享目录或请求管理页面。

接收目录相对于 `serve --dir` 指定的分享目录。留空时文件直接保存到分享目录根目录；例如填写 `收件/项目A`，文件就会保存到 `./share/收件/项目A`。目录不存在时会自动创建。访客可以一次选择或拖放多个文件。请求管理页面会列出已收到的文件名、大小和上传时间，并提供打开或下载入口。上传请求记录保存在服务进程内存中，重启服务后旧请求链接失效；已上传的文件仍保留在接收目录中。

也可以在另一个终端通过 CLI 管理请求。先启动服务：

```sh
lanparcel serve --dir ./share --port 8080
```

CLI 默认连接 `http://127.0.0.1:8080`。若服务使用了其他端口或地址，请在运行 CLI 前设置 `LANPARCEL_URL`；用 `LANPARCEL_TOKEN` 设置服务启动时终端打印的访问口令。也可以将 `LANPARCEL_URL` 设为服务打印的完整访问地址（包含 `?token=...`），此时无需单独设置口令。CLI 创建和查看命令会按 `LANPARCEL_URL` 生成访客链接；默认使用本机地址时，会自动替换为检测到的局域网 IPv4 地址。设置环境变量的示例：

```sh
export LANPARCEL_URL='http://127.0.0.1:8080'
export LANPARCEL_TOKEN='替换为服务启动时显示的访问口令'
```

在第二个终端创建、查看、列出或关闭请求；运行 `lanparcel request --help` 可查看命令说明：

```sh
lanparcel request create --expires 24h --dir ./some-subdir
lanparcel request list
lanparcel request show <请求 ID>
lanparcel request close <请求 ID>
```

`--expires` 使用 Go 时长格式，例如 `1h`、`24h` 或 `72h`；`--dir` 是相对于分享目录的接收路径，留空时使用分享目录根目录。创建命令会显示请求 ID 和访客链接。把访客链接发给对方即可；这个链接本身就是上传凭据，请只分享给预期的接收者。请求到期或关闭后，链接不再接受上传。

在仓库源码目录中，也可以将上述 CLI 命令中的 `lanparcel` 替换为 `go run .`，例如：

```sh
go run . request list
```

## 从源码验证

```sh
go test ./...
go vet ./...
```

## 许可证

本项目按 [MIT 许可证](LICENSE) 发布。
