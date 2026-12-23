# CLI 下载断点续传示例

`lanparcel transfer download` 会逐块下载文件，并在本地记录传输状态。网络中断或手动停止后，可以用 CLI 输出的下载编号继续。

## 开始下载

先确认 Lanparcel 服务正在运行，并设置服务地址和访问口令。下载 URL 必须指向受保护的 `/api/download` 接口，`path` 是相对于分享目录的文件路径，需要进行 URL 编码。

```sh
export LANPARCEL_TOKEN='替换为服务启动时显示的访问口令'

lanparcel transfer download 'http://127.0.0.1:8080/api/download?path=%E6%94%B6%E4%BB%B6%2F%E9%A1%B9%E7%9B%AEA%2F%E5%A4%A7%E5%9E%8B%E5%BD%92%E6%A1%A3.zip' --output ./大型归档.zip
```

CLI 会输出 `下载编号` 并显示已接收字节数。记下下载编号。按 Ctrl+C 可停止下载，之后仍可使用该编号恢复。

## 恢复下载

在同一台电脑上运行恢复命令，并将示例中的编号替换为 CLI 输出的实际下载编号：

```sh
DOWNLOAD_ID='替换为 CLI 输出的下载编号'
lanparcel transfer resume download "$DOWNLOAD_ID"
```

CLI 默认把恢复状态保存在 `$HOME/.lanparcel/transfers`。保留该目录和对应的输出文件，恢复时即可从已记录的偏移继续。若首次下载时指定了其他状态目录，恢复命令也必须指定同一个目录：

```sh
TRANSFER_STATE_DIR="$HOME/.lanparcel/resumable-download"
lanparcel transfer download 'http://127.0.0.1:8080/api/download?path=%E6%94%B6%E4%BB%B6%2F%E9%A1%B9%E7%9B%AEA%2F%E5%A4%A7%E5%9E%8B%E5%BD%92%E6%A1%A3.zip' --output ./大型归档.zip --state-dir "$TRANSFER_STATE_DIR"
DOWNLOAD_ID='替换为 CLI 输出的下载编号'
lanparcel transfer resume download "$DOWNLOAD_ID" --state-dir "$TRANSFER_STATE_DIR"
```

可从任意终端恢复，但必须保留同一状态目录，且服务端文件仍可访问。续传时 CLI 会用已记录的 ETag 发出 `If-Range` 请求。源文件版本变化时，服务端会返回完整的 `200` 响应；CLI 会先截断部分输出，再从文件开头写入响应内容。CLI 仍会校验已记录的文件大小和 SHA-256，源文件变化后校验失败时，请为新版本创建新的下载任务。公开分享 URL 只接受 GET，CLI 续传所需的 HEAD 请求不可用，因此请使用 `/api/download?path=...`。

## 使用 curl 分两次下载

下面的示例用 16 字节测试文件演示两次 Range GET。先在一个终端创建测试文件并启动服务：

```sh
SHARE_DIR="$(mktemp -d)"
printf '0123456789abcdef' > "$SHARE_DIR/resume-demo.txt"
printf '共享目录：%s\n' "$SHARE_DIR"
go run . serve --dir "$SHARE_DIR" --port 8080
```

复制服务输出中的访问口令，在另一个终端设置它并请求前 8 字节。此请求必须返回 `206` 和 `Content-Range: bytes 0-7/16`；命令也会从响应头中保留带双引号的 ETag：

```sh
LANPARCEL_TOKEN='替换为服务启动时显示的访问口令'
DOWNLOAD_URL='http://127.0.0.1:8080/api/download?path=resume-demo.txt'

first_status=$(curl -sS -D resume-demo-first.headers -o resume-demo-first.part \
  -w '%{http_code}' \
  -H "X-Lanparcel-Token: $LANPARCEL_TOKEN" \
  -H 'Range: bytes=0-7' "$DOWNLOAD_URL")
first_range=$(awk 'tolower(substr($0, 1, 14)) == "content-range:" { sub(/^[^:]*:[[:space:]]*/, ""); sub(/\r$/, ""); print; exit }' resume-demo-first.headers)
etag=$(awk 'tolower(substr($0, 1, 5)) == "etag:" { sub(/^[^:]*:[[:space:]]*/, ""); sub(/\r$/, ""); print; exit }' resume-demo-first.headers)

if [ "$first_status" != '206' ] || [ "$first_range" != 'bytes 0-7/16' ] || [ -z "$etag" ]; then
  printf '首个分片响应不符合预期：HTTP %s，Content-Range: %s\n' "$first_status" "$first_range" >&2
  exit 1
fi
```

再请求剩余字节。先保存到另一个临时响应文件，并检查状态码和 `Content-Range`，确认是预期分片后才拼接：

```sh
second_status=$(curl -sS -D resume-demo-second.headers -o resume-demo-second.part \
  -w '%{http_code}' \
  -H "X-Lanparcel-Token: $LANPARCEL_TOKEN" \
  -H 'Range: bytes=8-' \
  -H "If-Range: $etag" "$DOWNLOAD_URL")
second_range=$(awk 'tolower(substr($0, 1, 14)) == "content-range:" { sub(/^[^:]*:[[:space:]]*/, ""); sub(/\r$/, ""); print; exit }' resume-demo-second.headers)

case "$second_status" in
  206)
    if [ "$second_range" != 'bytes 8-15/16' ]; then
      printf '续传分片范围不符合预期：%s\n' "$second_range" >&2
      exit 1
    fi
    cat resume-demo-first.part resume-demo-second.part > resume-demo.download
    ;;
  200)
    mv resume-demo-second.part resume-demo.download
    printf '源文件版本已变化，已将完整响应保存为 resume-demo.download。\n'
    ;;
  410)
    printf '文件或分享已过期，请联系分享创建者。\n' >&2
    exit 1
    ;;
  416)
    printf 'Range 已超出当前文件长度，响应头中的 Content-Range 会给出当前总长度。请按下文核对进度。\n' >&2
    exit 1
    ;;
  *)
    printf '续传请求失败：HTTP %s\n' "$second_status" >&2
    exit 1
    ;;
esac
```

若返回 `200`，服务端因 `If-Range` 不匹配而发送了整个当前文件，保存该响应即可，不要附加旧的首段。若返回 `410`，该文件已到期，或分享已结束。若返回 `416`，读取 `Content-Range: bytes */<当前总长度>`，将它与本地已保存偏移核对；偏移等于总长度时先验证本地文件是否完整，偏移大于总长度或 ETag 改变时则丢弃旧分片并从新的 ETag 和偏移重新开始。

对于公开分享文件，将 `DOWNLOAD_URL` 改为 `http://127.0.0.1:8080/api/public-share/<分享ID>/download/<文件序号>`，例如 `.../download/0`，并从两条 `curl` 命令中移除 `X-Lanparcel-Token` 请求头。Range 与 `If-Range` 请求流程相同。
