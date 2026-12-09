# lanparcel

`lanparcel` 是一个独立开源的局域网文件传输工具。电脑启动服务后，手机扫描终端里的二维码即可打开网页，在指定目录中浏览、上传和下载文件；不需要安装手机客户端、注册账户或连接云服务。

## 功能

- 浏览分享目录和子目录，按文件名搜索。
- 从手机或电脑一次选择、拖放并上传多个文件；页面显示进度和结果，失败的文件可以手动重试。
- 下载单个文件，或将选中的多个文件打包为 ZIP 下载。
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

若电脑有多个局域网地址，可用 `--lan-ip` 选择要展示的地址：

```sh
go run github.com/zhyzx35607/lanparcel@latest serve --dir ./share --port 9000 --lan-ip 192.168.1.23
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

## 从源码验证

```sh
go test ./...
go vet ./...
```

## 许可证

本项目按 [MIT 许可证](LICENSE) 发布。
