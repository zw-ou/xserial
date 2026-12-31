<p align="center">
  <img src="assets/xserial-logo.png" width="140" alt="xserial 标志">
</p>

<h1 align="center">xserial</h1>

<p align="center">
  <strong>🤖 AI 驱动的终端串口工具。</strong><br>
  通过 MCP，让 Codex 等 coding agent 连接并操作你的设备。
</p>

<p align="center">
  📦 单可执行程序，无运行时依赖。<br>
  Linux · macOS · Windows
</p>

<p align="center">
  <a href="https://github.com/ZhiWei-Ou/xserial/releases/latest"><img src="https://img.shields.io/github/v/release/ZhiWei-Ou/xserial" alt="最新版本"></a>
  <a href="https://github.com/ZhiWei-Ou/xserial/actions/workflows/ci.yml"><img src="https://github.com/ZhiWei-Ou/xserial/actions/workflows/ci.yml/badge.svg" alt="构建状态"></a>
  <a href="https://github.com/ZhiWei-Ou/xserial/stargazers"><img src="https://img.shields.io/github/stars/ZhiWei-Ou/xserial" alt="GitHub Stars"></a>
  <a href="https://github.com/ZhiWei-Ou/xserial/releases"><img src="https://img.shields.io/github/downloads/ZhiWei-Ou/xserial/total" alt="版本下载量"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-blue.svg" alt="MIT 许可证"></a>
</p>

<p align="center">
  <a href="#快速开始">快速开始</a> ·
  <a href="#通过-mcp-连接-coding-agent">MCP</a> ·
  <a href="#文档">文档</a> ·
  <a href="https://github.com/ZhiWei-Ou/xserial/issues">问题反馈</a>
</p>

<p align="center">
  <a href="README.md">English</a> · 简体中文
</p>

<p align="center"><strong>🎬 Codex 通过 xserial MCP 操作设备</strong></p>

https://github.com/user-attachments/assets/0abb2e41-440a-4888-a991-1f1b4079d223

## 核心功能

- 🤖 **AI 接入** — 通过 stdio MCP 读取/检索设备输出、发送精确字节并上传文件。
- 🖥️ **串口终端** — RawUI、全屏 TUI、Hexdump、自动重连、日志与 YMODEM。
- 🔬 **二进制调试** — Hex 编辑、字段检查、校验和、分帧与命令收藏。
- 📝 **离线分析** — 录制、回放、搜索、标记和导出。

## 快速开始

从 [Releases](https://github.com/ZhiWei-Ou/xserial/releases/latest) 下载对应系统和 CPU 架构的压缩包，解压后将程序所在目录加入 `PATH`。支持 Linux、macOS、Windows 的 amd64 与 arm64。

```bash
xserial list
xserial /dev/ttyUSB0
```

macOS 可使用 `/dev/cu.usbserial-0001`（`xserial list` 默认隐藏系统端口和重复的 `/dev/tty.*` 节点，加 `--all` 可全部显示），Windows 使用 `COM3`。按 `<C-p> /` 实时高亮关键字，按 `<C-p> l`（或 `<C-p> <C-l>`）清屏并清空 MCP RX 缓存，按 `<C-p> h` 查看帮助，按 `<C-p> q` 退出。

也可以在源码目录通过原生 Go 编译：`go build ./cmd/xserial`。

## 使用方法

### 通过 MCP 连接 coding agent

保持串口终端运行，将 agent 配置为通过 stdio 子进程启动 `xserial mcp`。
Codex CLI 配置方式：

```bash
codex mcp add xserial -- xserial mcp
```

Claude Code CLI 配置方式：

```bash
claude mcp add --transport stdio --scope user xserial -- xserial mcp
```

`--scope user` 让 Claude 配置在所有项目中可用。
使用 `codex mcp list` 或 `claude mcp get xserial` 检查已添加的服务。

agent 会启动 stdio 进程，并自动启动或复用本机会话 daemon。如果 agent 的 PATH
中没有 `xserial`，请使用可执行文件的绝对路径。无需额外启动 MCP 终端或配置 HTTP 地址。

升级已有配置时，先用旧程序停止 daemon，再替换程序、重启串口终端并更新客户端配置。
详见[迁移步骤](docs/mcp.md#upgrade-an-existing-mcp-configuration)。

| 工具 | 用途 |
| --- | --- |
| `serial_status` | 查找已连接的会话与传输状态 |
| `serial_read` | 读取输出，支持游标续读、`until` 等待与行过滤 |
| `serial_send` | 发送文本、Hex 或 base64 字节 |
| `serial_search` | 检索保留的 1 MiB RX 历史并定位匹配游标 |
| `serial_ymodem` | 管理 YMODEM 文件上传（`upload`、`wait`、`cancel`） |
| `serial_clear` | 清空保留的 RX 历史缓存而不断开会话（使后续无游标读取/检索仅见新输出） |

配置方式见 [MCP 指南](docs/mcp.md)。

### YMODEM 传输

默认终端中，按 `<C-p> <C-u>` 上传文件，按 `<C-p> <C-d>` 下载到当前目录。上传提示中，输入路径时会实时显示匹配的文件和目录候选（无前缀匹配时回退为子串匹配）。按 `Tab` 逐段补全公共前缀，或用 `Tab` / `Shift-Tab` / `↑` / `↓` 选择候选（`→` 接受行内预览）。支持左右方向键、Home/End、Backspace/Delete 编辑，按 `<C-u>` 清除光标前内容，按 `<C-c>` 清空整条路径。支持相对路径、`~/` 和含空格路径（可加引号）。按 Enter 开始传输（或进入选中的目录），按 Esc 取消。

上传会自动识别接收端的波特率。如果在当前连接速率下收不到完整的 `C` 轮询，xserial 会依次尝试 115200、921600、460800、230400、57600、38400、19200、9600，切换时不重新打开串口，也不改变 DTR/RTS。若识别到不同的速率会写入日志，传输结束后恢复连接原来的速率。同一会话中之后的上传会先尝试该速率，失败后再按连接速率、扫描的顺序重新识别。完整扫描一轮最长约 30 秒。下载始终使用连接速率。该功能仅适用于真实串口；对于切换速率后要先按键才开始轮询的接收端（如 U-Boot `loady <addr> <baud>`），请直接以该速率连接。

### 常用命令

| 用途 | 命令 |
| --- | --- |
| 全屏控制台（Beta） | `xserial /dev/ttyUSB0 --TUI` |
| 二进制工作台 | `xserial /dev/ttyUSB0 --workbench` |
| 截断 RawUI 长行 | `xserial /dev/ttyUSB0 -S` |
| 用 `<C-a>` 作前缀键 | `xserial /dev/ttyUSB0 --prefix C-a` |
| 带时间戳的 Hexdump | `xserial /dev/ttyUSB0 --hexdump --time` |
| 接收日志 | `xserial /dev/ttyUSB0 --log device.log` |
| 录制 / 回放 | `xserial /dev/ttyUSB0 --record session.xsr` / `xserial replay session.xsr` |
| 导出 | `xserial export session.xsr -o excerpt.txt` |

连接语法：`xserial <port> [baud,data-bits,parity,stop-bits]`，默认 `115200,8,N,1`，可从右侧省略字段。使用 `--help` 查看全部选项，`-h` 表示 Hexdump。录制和导出创建新文件。

`-S` / `--chop-long-lines` 将 RawUI 接收内容按终端宽度截断，避免自动折行，不提供横向滚动。
每批输出使用当前窗口宽度；一行开始截断后，其余内容隐藏到换行或回车为止。
调整窗口不会恢复已截掉的内容或重绘历史行。可配合 `--time`、`--hexdump` 使用，
时间戳和 Hexdump 前缀也计入行宽。日志、录制、MCP 历史和重定向 stdout 仍保留完整内容。
该选项不能与 `--TUI` 或 `--workbench` 同时使用。

`--prefix` 把 RawUI 的前缀键从 `<C-p>` 改成别的键，适用于 VS Code 这类编辑器已占用 `<C-p>` 的终端。
可用 `C-a` 到 `C-z` 以及 `` C-\ ``、`C-]`、`C-^`、`C-_`，也可写成 `^A` 或 `<C-a>`。
`C-u`、`C-d` 是前缀后的命令键，`C-h`、`C-i`、`C-j`、`C-m` 是终端发送退格、Tab、回车时用的键，所以不能使用。
连按两次前缀键会把它发给设备。帮助和底部栏会显示所选的键。该选项不能与 `--TUI` 或 `--workbench` 同时使用。

<details>
<summary>📸 截图与终端演示</summary>

<p align="center">
  <img src="assets/xserial-workbench.png" width="960" alt="全屏设备控制台与串口配置侧栏">
  <img src="assets/xserial-inspector.png" width="960" alt="二进制工作台检查 Modbus 请求与响应">
</p>

42 秒展示 RawUI、全屏控制台与 Hexdump：

https://github.com/user-attachments/assets/91dca830-0c6a-41ba-96f0-97ad97430697

</details>

## 文档

- [MCP 配置与使用](docs/mcp.md)
- [二进制工作台](docs/workbench.md)
- [录制、回放与导出](docs/capture.md)
- [Modbus 示例](examples/modbus/README.md)

## 参与贡献

欢迎 [Issue](https://github.com/ZhiWei-Ou/xserial/issues) 和 Pull Request。请同步维护双语 README。

## 许可证

[MIT](LICENSE)。
