# LanVault HTTP 接口

给脚本用的简明接口说明。AI 智能体请优先用内置的 MCP 接口（见 README「给 AI 智能体用」一节）：它已经处理好路径编码、版本冲突和大文件传输。

## 通用约定

- 地址：`http://服务器:8080`。路径参数 `path` 都相对共享根目录，用 `/` 分隔，需要做 URL 编码（把中文等字符转成 `%xx` 形式）。
- 密码：服务器设了密码时，所有请求都要带 HTTP Basic 认证（用户名随意），例如 `curl -u x:密码 …`。
- 写操作（PUT / POST）必须带请求头 `X-Lanvault: 1`，用来防止网页跨站伪造请求。
- 署名：写操作的 `user` 参数会记进版本历史；`note` 是修改说明。
- 返回 JSON（一种数据格式）；出错时为 `{"error": "原因"}`，状态码 400 / 404 / 409。

## 读取

| 请求 | 作用 |
|---|---|
| `GET /api/list?path=目录` | 一层文件夹：名称、大小、修改时间、版本数、最后修改人和说明 |
| `GET /api/tree?path=目录` | 目录下全部文件（含内容哈希值 `hash`）和文件夹 |
| `GET /f/路径` | 下载当前版本；加 `?dl=1` 作为附件下载 |
| `GET /api/history?path=文件` | 全部版本（`v` 是版本编号，`current` 标出当前版本） |
| `GET /api/version?path=文件&v=版本编号` | 下载某个旧版本 |
| `GET /api/zip?path=目录` | 整个文件夹打包为 zip 下载 |
| `GET /api/activity` | 最近动态（新的在前） |
| `GET /api/trash` | 回收站 |
| `GET /api/notice` | 文件管理规范 |

## 写入

| 请求 | 作用 |
|---|---|
| `PUT /api/upload?path=文件&user=&note=` | 请求体就是文件内容，保存为新版本；内容没变时返回 `{"changed":false}` |
| `…&base=哈希值` | 只在服务器当前内容的哈希值等于 `base` 时才写入，否则 409；`base=`（空值）表示文件必须还不存在。哈希值来自 `/api/tree` |
| `POST /api/mkdir?path=目录` | 新建文件夹 |
| `POST /api/delete?path=路径` | 移到回收站 |
| `POST /api/restore?path=文件&v=版本编号` | 恢复旧版本（作为新版本保存） |
| `POST /api/undelete?path=文件` | 从回收站恢复 |

## 示例

上传，并防止覆盖别人的新版本（成功时输出 `{"changed":true}`，否则输出 `{"error":"原因"}`）：

```
curl -sS -T - -H "X-Lanvault: 1" \
  "http://192.168.1.23:8080/api/upload?path=%E6%8A%A5%E4%BB%B7%E5%8D%95.xlsx&user=script&note=nightly&base=<hash>" < 报价单.xlsx
```

下载当前版本：

```
curl -fsS "http://192.168.1.23:8080/f/%E6%8A%A5%E4%BB%B7%E5%8D%95.xlsx" > 报价单.xlsx
```

这两条命令在 Linux、macOS 的终端和 Windows 的 Git Bash（Git for Windows 自带的命令行）里都能用。本地文件由命令行打开（`<`、`>`），而不是作为参数交给 curl：Windows 上的 curl.exe 按系统代码页（code page，旧式字符编码设置）读参数，在很多电脑上打不开中文路径。

Windows PowerShell 里请用它自带的命令：

```
Invoke-RestMethod -Method Put -Headers @{'X-Lanvault'='1'} -Uri '上面的上传地址' -Body ([IO.File]::ReadAllBytes("$PWD\报价单.xlsx"))
[IO.File]::WriteAllBytes("$PWD\报价单.xlsx", (Invoke-WebRequest -UseBasicParsing -Uri '上面的下载地址').RawContentStream.ToArray())
```
