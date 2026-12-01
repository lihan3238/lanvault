# LanVault · 局域网共享盘

**一个程序，把一台电脑变成团队的共享盘：每次保存自动留版本，同事打开浏览器就能用。**

*One executable turns any PC into a versioned file share for your LAN — teammates just open a browser. [English](#english)*

[![CI](https://github.com/lihan3238/lanvault/actions/workflows/ci.yml/badge.svg)](https://github.com/lihan3238/lanvault/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/lihan3238/lanvault)](https://github.com/lihan3238/lanvault/releases)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

![同事看到的页面](docs/screenshot-web.png)

## 解决什么问题

小团队在局域网里传文件，常见做法是 U 盘、聊天软件、Windows 共享文件夹。结果往往是：

- 「方案_最终版_改3_真的最终.docx」到处都是，不知道哪个是最新的；
- 同事一覆盖，你昨天改的内容就找不回来了；
- 误删了文件，没有回收站。

LanVault 只解决这一件事：**大家把文件放在同一个地方，每次覆盖都自动留下旧版本，谁、什么时候、为什么改都记着，删了也能找回。**

## 三个特点

- **开箱即用**：一个约 7 MB 的程序，双击运行。不用装数据库、运行环境或 Docker（容器部署工具），不用注册账号，也不用写配置文件。
- **同事零安装**：同事只需要浏览器。上传文件和文件夹（直接拖进网页）、下载、查看历史、恢复旧版本，全在网页上完成。
- **傻瓜式**：没有「提交」「分支」「合并」这些概念。上传同名文件就是新版本，点「恢复为此版本」就回到过去；内容没变的文件不会重复记版本。

## 30 秒上手

1. 从 [Releases](https://github.com/lihan3238/lanvault/releases) 下载对应系统的程序。Windows 选 `lanvault-windows-amd64.exe`。
2. 放到一台常开的电脑上，双击运行。在 Windows 上它会在后台运行（没有窗口），并自动打开本机的管理页面 `http://localhost:8080`。
3. 管理页面最下面有「同事访问地址」（如 `http://192.168.1.23:8080`），发给同事即可。Windows 第一次运行时如果弹出防火墙提示，请选「允许访问」。

再次双击只会打开管理页面，不会重复启动；要停止服务，点管理页面最下面的「停止服务」。运行信息记录在程序旁边的 `lanvault.log`。在命令行里运行时则和以前一样在前台运行，按 Ctrl+C 停止。macOS 和 Linux 上请用系统自带的方式放到后台，例如 `nohup ./lanvault-linux-amd64 > lanvault.log 2>&1 &`，或配置成 systemd 服务。

文件存放在程序旁边的 `shared` 文件夹里，都是普通文件，随时可以直接打开、复制、备份。

## 功能

### 同事：浏览器里就能用

| 功能 | 说明 |
|---|---|
| 上传 | 按钮或直接把文件、文件夹拖进网页，保持原目录结构 |
| 下载 | 单个文件直接下载；文件夹打包成 zip（压缩包）下载 |
| 自动版本 | 上传同名文件即生成新版本，可写一句修改说明；内容没变的不产生新版本 |
| 版本历史 | 每个文件都能看到谁、何时、为什么改；任意旧版本可下载或一键恢复 |
| 回收站 | 删除的文件和文件夹可以整批或单个恢复 |
| 最近动态 | 所有人的上传、恢复、删除记录 |
| 文件管理规范 | 页面顶部醒目显示管理员发布的规范，修改后约 20 秒内自动更新到所有人 |

### 管理员：在服务器本机打开 `http://localhost:8080`

![管理员页面](docs/screenshot-admin.png)

只有在服务器这台电脑上打开时才有这些功能，同事的电脑访问不到：

- **文件夹直接下载、直接上传，不打包**：选一个「本地映射目录」（默认 `用户目录\LanVault`，可以点「选择…」用文件夹浏览器选），文件夹按原结构直接写进去；本地改完点「上传」，只上传改过的文件。
- **状态一目了然**：每一行显示「已同步 / 服务器有更新 / 本地有修改 / 冲突」。按钮需要操作时变蓝（下载）或橙（上传）并带数量，已经一致时变灰。
- **冲突好处理**：本地和服务器两边都改了同一个文件时标为「冲突」。可以在那一行选保留哪一份；也可以直接点「下载」，以服务器版本为准——你本地的那份先自动备份到 `本地映射目录\.lanvault\本地备份`，页面顶部会弹出一条几秒后自动消失的提示，告诉你哪些文件被覆盖了。上传则永远不会覆盖同事在服务器上的新版本。
- **发布文件管理规范**：在页面顶部编辑，同事页面自动显示。
- **彻底清理回收站**：释放硬盘空间，只有管理员能做。

![版本历史](docs/screenshot-history.png)

## 自动更新

LanVault 默认每天检查一次 GitHub 上的新版本，在没人改文件的空闲时刻自动更新并重启，大家几乎感觉不到；检查或下载失败就静默跳过，不影响使用。管理员页面最下面显示当前版本，有新版本时会出现「更新到 vX 并重启」按钮，也可以在那里关掉「每天自动更新」（或启动时加 `-autoupdate=false`）。

安全措施：

- 只安装带有维护者签名的版本（Ed25519 签名，一种数字签名算法），签名绑定版本号，被篡改或冒充的程序一律拒绝安装。
- 新程序先在旁边试运行一次，确认能启动、版本号对得上，才替换旧程序。
- 重启前先让正在进行的上传完成；重启只要一两秒，打开着的网页会自动恢复。
- 直连 GitHub 失败时，如果服务器电脑在系统设置里配了代理（Windows 的「代理服务器」或 macOS 的网络代理；不支持自动配置脚本），会只为这次更新通过该代理再试一次。
- 新版本保证能读旧版本的数据，升级不需要任何操作。

## 给 AI 智能体用（MCP）

LanVault 内置 MCP 服务（Model Context Protocol，AI 智能体连接外部工具的通用协议），地址就是服务器地址加 `/mcp`。Claude Code（Anthropic 的编程智能体）、Codex、Cursor 等支持 MCP 的智能体，一条命令就能连上，同样不用装任何东西：

```
claude mcp add --transport http lanvault "http://192.168.1.23:8080/mcp?user=小王的Claude"
```

- `user=` 是写进版本历史的署名，可以省略（默认是 `AI@对方IP`）。
- 服务器设了密码时，再加 `--header "Authorization: Basic <base64(任意用户名:密码)>"`（base64 是一种编码方式）。
- 想让整个项目组都用上，在项目根目录放一个 `.mcp.json`：
  ```json
  { "mcpServers": { "lanvault": { "type": "http", "url": "http://192.168.1.23:8080/mcp" } } }
  ```

智能体可以用的 7 个工具：

| 工具 | 作用 |
|---|---|
| `list` | 列出文件夹；带 `query` 时按名称搜索所有子文件夹；带 `deleted` 时列出回收站 |
| `read` | 读取文本文件或任意旧版本；二进制或大文件返回一条下载命令 |
| `write` | 保存为新版本，必须写修改说明；也可以上传智能体电脑上的文件 |
| `history` | 某个文件的全部版本 |
| `restore` | 恢复旧版本，或从回收站找回文件 |
| `delete` | 移到回收站（彻底删除不对智能体开放） |
| `activity` | 最近谁改了什么，可按时间和文件夹筛选 |

为什么快、省、准：

- **省**：工具只返回精简的文本行，不返回大段 JSON（一种数据格式）。智能体启动时只加载工具名和不到 1000 字的使用说明，完整的工具定义需要时才加载。
- **不误覆盖**：覆盖已有文件时，必须带上刚读到的版本号（如 `v3`）。期间同事改过就拒绝写入，并提示先合并。
- **大文件不进对话**：二进制或大文件只返回编码好的传输命令：bash/zsh（Linux、macOS 和 Windows 上 Git Bash 的命令行）和 PowerShell 各一条，都用 curl（命令行传输工具）边读边传，多大的文件都不占内存。文件直接在智能体所在的电脑和服务器之间传输，中文路径、带引号或方括号的文件名都能直接用。服务器有密码时，命令里带一个 15 分钟内有效、只对这一个文件有效的签名，不暴露密码。
- **守规矩**：管理员发布的「文件管理规范」会在智能体连接时自动告诉它。
- **兼容新旧客户端**：支持 MCP 最新的 2026-07-28 版（无状态），也支持更早的 2025 版客户端。

写脚本直接调用的话，见 [HTTP 接口说明](docs/API.md)。

## 和同类工具怎么选

LanVault 只服务一个场景：**一个局域网、一个小团队、一堆会被反复修改的文件。** 如果你的需求超出这个范围，下表里有更合适的工具。

| 工具 | 部署 | 同事要装软件吗 | 每次保存都留历史版本 | 更适合 |
|---|---|---|---|---|
| **LanVault** | 一个程序，双击运行 | 不用，浏览器即可 | ✅ 自动，内容不变不重复记 | 小团队局域网共享、反复修改的文档 |
| Windows 共享文件夹 | 系统自带 | 不用，映射网络盘 | ❌ 要另外配置快照，而且是按时间点、不是每次保存 | 只要共享，不要版本 |
| Syncthing（点对点同步工具） | 每台电脑都要装 | 要 | ✅ 文件被替换或删除时归档 | 多台设备之间保持同步 |
| copyparty / dufs（轻量文件服务器） | 一个文件或程序 | 不用 | ❌ | 临时传文件、个人文件服务器 |
| Cloudreve（开源网盘程序） | 一个程序加内置数据库 | 不用 | ✅ 需要配置版本保留策略 | 想要功能齐全的私有网盘 |
| Seafile / Nextcloud（开源网盘 / 私有云） | Linux、Docker 加数据库 | 网页即可，同步要装客户端 | ✅ 成熟完善 | 有运维人员，需要账号权限和多端同步 |
| Git / Gitea（版本控制工具 / 代码托管平台） | 要学习使用 | 要 | ✅ 最强：提交、分支、合并 | 代码和文本；不适合 Word、Excel、图纸和不熟悉命令行的同事 |

## 刻意不做的事

为了保持轻量和傻瓜式，LanVault **不会**加入下面这些功能。需要的话，请直接选上表里更合适的工具；功能堆多了，不如直接用 Git。

- 账号与权限体系（每人一个账号、按文件夹分权限）
- 在线编辑 Office、在线预览各种文件格式
- 手机 App、每台电脑都要装的同步客户端
- 外网分享链接、公网访问
- 对象存储、网盘挂载等多种存储后端
- 分支、合并、差异对比

## 设置（可选）

不改设置也能直接用。需要时，在命令行或 `.bat` 文件中带参数启动一次，设置会保存到程序旁边的 `lanvault.json`，以后直接双击即可：

```
lanvault-windows-amd64.exe -dir D:\TeamFiles -password 暗号 -keep 50 -local D:\Work
```

| 参数 | 默认 | 作用 |
|---|---|---|
| `-dir` | 程序旁的 `shared` | 共享文件存放的目录 |
| `-port` | `8080` | 端口 |
| `-password` | 空 | 访问密码。浏览器弹窗里用户名随便填，密码填这个；用 `-password ""` 取消 |
| `-keep` | `0`（不限） | 每个文件最多保留多少个旧版本，用来控制硬盘占用 |
| `-local` | `用户目录\LanVault` | 管理员的本地映射目录，也可以在管理页面里选 |
| `-autoupdate` | `true` | 每天从 GitHub 自动更新；`-autoupdate=false` 关闭 |

删除 `lanvault.json` 即恢复默认。注意：密码会以明文保存在这个文件里。

## 数据与备份

```
shared/                 当前最新的文件（普通文件夹）
shared/.lanvault/       历史版本、回收站、动态记录、文件管理规范
本地映射目录/             管理员的工作副本
本地映射目录/.lanvault/   同步记录和本地备份
```

备份时复制整个 `shared` 文件夹即可。删除 `shared/.lanvault` 会清空所有历史和回收站，当前文件不受影响。

## 须知

- 面向可信的局域网小团队。没有账号体系：能打开网页的人都可以上传、删除、恢复（删除可以恢复；彻底清理只有管理员能做）。网络里有外人时请设置 `-password`。
- 程序只提供 HTTP（未加密的网页协议），请不要直接暴露到公网。
- 文件正被 Office 等程序打开时，Windows 不允许替换它，页面会提示「正被占用」，关闭后重试即可。
- macOS（苹果电脑系统）上第一次运行未签名的程序，需要在「访达」里右键选「打开」；Linux 和 macOS 下载后需要先 `chmod +x` 赋予执行权限。

## 从源码构建

需要 Go（谷歌开发的编程语言）1.22 或以上，只用标准库，没有第三方依赖。请尽量用最新版 Go：较旧的 Go 编译出的程序，新版 macOS 会拒绝运行。

```
go build -trimpath -ldflags "-s -w" -o lanvault .
GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o lanvault.exe .
go test ./...
```

源码文件：`main.go`（服务器）、`client.go`（管理员的本地映射）、`mcp.go`（给 AI 智能体的 MCP 接口）、`update.go`（自动更新）、`index.html`（网页，编译时打包进程序）、`*_test.go`（自动化测试），以及两个系统适配文件。

### 发布新版本（维护者）

```
tools/release.sh v1.2.0
```

脚本会依次运行测试、编译全部系统的程序、生成 `SHA256SUMS` 并用签名私钥签名，然后发布到 GitHub Releases。私钥默认在 `~/.config/lanvault/release-ed25519.key`（可用环境变量 `LANVAULT_SIGNING_KEY` 指定），**请妥善备份、不要外传**：丢失后，已部署的服务器就无法再自动更新，只能手动换一次程序。

## English

**LanVault** is a single-binary file share with automatic version history, built for small teams on a local network.

- **Zero setup**: one ~7 MB executable, no database, runtime or Docker. On Windows a double-click runs it in the background with no window and opens the admin page, which shows the address to share; stop it from that page.
- **Nothing to install for teammates**: upload files and whole folders (drag & drop), download, browse history and restore old versions in any browser.
- **Every save is a version**: re-uploading a file keeps the previous one, with who/when/why; identical content is not stored twice. Deleted files go to a recycle bin.
- **For AI agents**: a built-in MCP endpoint at `/mcp` (Streamable HTTP; protocol 2026-07-28 and 2025 revisions) with seven compact tools. Writes must name the version they are based on, so an agent never overwrites a teammate's newer edit; large or binary files move by a signed shell command (bash/zsh or PowerShell, Chinese paths included) instead of through the conversation. Connect with `claude mcp add --transport http lanvault http://<server>:8080/mcp`.
- **Admin extras** (only on the server machine, at `http://localhost:8080`): copy whole folders to and from a local folder without zipping, with per-file sync status and conflict protection; publish team rules shown to everyone; permanently empty the recycle bin.
- **Silent automatic updates**: once a day, at a quiet moment, it installs a newer GitHub release — only one signed with the maintainer's Ed25519 key and bound to its tag — after test-running it, and restarts in a second or two. Failures are silent. Turn off with `-autoupdate=false` or on the admin page.
- **Deliberately not included**: user accounts and permissions, online editing, mobile or desktop sync apps, public sharing links, branches and merges. If you need those, use Seafile, Nextcloud, Cloudreve or Git instead.

The interface is in Chinese. Data is stored as plain files under `shared/`; history lives in `shared/.lanvault/`.

## 许可证

[MIT](LICENSE)（宽松开源许可证：可以自由使用、修改和分发）
