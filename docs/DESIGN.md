# 自研多机会话统一管理平台（暂名 cc-fleet）

> **早期设计稿（2026-12-08）**：本文是项目启动时的方案，保留作历史参考，部分细节已在实现中调整
> （如存储先用 JSON、screen 改用隐形截屏、新增多用户）。当前状态请看：
> [README](../README.md) · [架构](ARCHITECTURE.md) · [安装](INSTALL.md) · [使用](USAGE.md) · [产品](PRODUCT.md) · [项目](PROJECT.md) · [开发](DEVELOPMENT.md) · [接口契约](PROTOCOL.md)

## Context
用户管理多台机器（Linux/Ubuntu/macOS/Windows，分散在各处、多数在 NAT 后），每台跑着多个项目，
会话形态包括 screen/tmux 里的长进程、Claude Code CLI、Codex CLI。目前只能逐台 SSH 进去看，
手机上几乎无法处理。目标：一个自研平台（Web/PWA，手机可用）做到
1. **会话总览**：所有机器 × 所有会话，状态（运行中 / 等待输入 / 等待权限批准 / 已退出）
2. **远程交互**：在手机上打开任意会话的实时终端，输入、批准 Claude 权限请求
3. **推送通知**：Claude/Codex 等输入、任务结束、进程崩溃时推送到手机
4. **图形桌面**：偶尔远程看 Mac/Windows 桌面（集成现成方案，不自研）

## 架构（推荐方案）

```
手机 PWA / 浏览器 ──HTTPS+WS──> Hub（云服务器，Go，单二进制）
                                   ▲  SQLite 注册表 + Web Push
            出站 WebSocket（穿 NAT）│
   ┌──────────────┬────────────────┼───────────────┐
 Agent(Linux)   Agent(macOS)    Agent(Windows)   ...   每台机器一个 Go 单二进制
 tmux/screen    tmux/screen     ConPTY 托管会话
 Claude/Codex hooks → 本地 agent HTTP 端口
```

- **组网**：Agent **主动出站**连 Hub 的 WebSocket，天然穿 NAT，不依赖 VPN；Hub 本身建议只暴露在
  Tailscale（或自建 Headscale）网内 + HTTPS，作为纵深防御。RustDesk 桌面也走同一网络。
- **语言**：Agent 与 Hub 都用 **Go**（交叉编译 linux/darwin/windows × amd64/arm64，零依赖部署；
  `creack/pty` + Windows `ConPTY`）。前端 Vite + Preact + **xterm.js**，打包后 `embed` 进 Hub 二进制。

### Agent（每台机器）
- **会话发现**（每 3s 轮询 + 事件驱动）：
  - tmux：`tmux list-sessions/list-panes -F ...`，`capture-pane -p -e` 取快照，`pane_current_command` 识别 claude/codex/node/python
  - screen：`screen -ls` 解析；快照用 `screen -S x -X hardcopy`
  - Claude Code：读 `~/.claude/projects/*/*.jsonl` 拿项目路径/最近消息/会话 id（逻辑可参考已有
    `.claude/scripts/lib/cclog_sync.py` 的 jsonl 解析）；并与所在 tmux pane 关联（按 pid 进程树）
  - Codex：读 `~/.codex/sessions/**.jsonl`
- **实时终端**：Hub 请求 attach 时，Agent 在 PTY 里起 `tmux attach -t X`（screen 用 `screen -x X`），
  双向转发字节流 + resize；多端同时看不会抢占原会话。
- **快捷输入**：不 attach 也能 `tmux send-keys` / `screen -X stuff` 发一行文字或 `y`/`Esc`/`Enter`（手机友好）。
- **新建托管会话**：`cc-fleet run --name foo -- claude`，Linux/mac 用 tmux 包装；**Windows 无 tmux**，
  由 Agent 自己用 ConPTY 托管（进程归 Agent 服务，断开不丢），WSL 内的 tmux 按 Linux 处理。
- **本地事件口**：`127.0.0.1:<随机端口>/event`（端口和密钥见 PROTOCOL §8），供 hooks 上报。
- 安装为服务：systemd user unit / launchd plist / Windows 服务（`kardianos/service`）。

### Claude Code / Codex 集成（状态与通知的关键）
- Claude Code 全局 `~/.claude/settings.json` 增加 hooks：`Notification`（等输入/等权限）、`Stop`
  （回合结束）、`SessionStart`/`SessionEnd` → `curl` 到本地 agent。stdin JSON 含 session_id、cwd、
  transcript_path、消息，Agent 结合 `$TMUX_PANE` 关联到具体 pane。
  注意与 cc-tools 已有的 `.claude/settings.json` hooks 并存（追加，不替换）。
- Codex：`~/.codex/config.toml` 的 `notify = [...]` 指向同一上报脚本。
- 普通 screen/tmux 进程：Agent 侦测 pane 退出/退出码、长时间无输出、匹配关键字（可配置）→ 事件。

### Hub
- 端点：`/ws/agent`（Agent 长连接，token 认证 + 心跳）、`/api/*`（总览、事件流、发送输入）、
  `/ws/term/:machine/:session`（终端中继）、静态 PWA。
- 存储：SQLite（machines / sessions / events / push_subscriptions）。
- 推送：**Web Push（VAPID）**，iOS 16.4+ 需“添加到主屏幕”后可收；另提供 ntfy/Bark/Telegram webhook 作为备选通道。
  通知里带深链，点开直达该会话；对 Claude 权限请求提供“批准/拒绝”快捷按钮（映射为 send-keys）。
- 认证：Passkey(WebAuthn) 或 TOTP 登录；Agent 用每机独立 token（Hub 上可吊销）。全部操作写审计日志。

### 前端 PWA（移动优先）
- 首页：按机器分组的会话卡片，状态徽标（🟢运行 / 🟡等输入 / 🔴需批准 / ⚫退出），最近一行输出预览。
- 会话页：xterm.js 实时终端 + 底部快捷键栏（Esc、Ctrl-C、↑↓、Tab、y/n、1/2/3）+ 文本输入框。
- Claude 会话额外显示 transcript 摘要（最近几条消息），比终端更好读。
- 事件页：通知历史。机器页：在线状态、负载，及“打开桌面”按钮。

### 完全控制能力（补充：不只是“看”，而是能完整操控每台电脑）
Agent 以统一的 RPC 接口暴露以下能力（Hub 只做转发 + 鉴权 + 审计），前端每项都有对应页面/按钮：

**1. 会话生命周期**
- 新建：tmux 会话/窗口/分屏、`screen -dmS name [cmd]`、screen 内新窗口；Windows 新建 PowerShell/cmd/WSL 托管会话
- 管理：重命名、kill、detach 其他客户端、调整窗口大小、切换窗口/pane
- **启动模板**：一键“在 <项目目录> 启动 claude / codex / 自定义命令”（可带参数：模型、`--resume`、权限模式、环境变量），
  模板存 Hub，可对多台机器批量下发
- Claude/Codex 历史会话列表 → 一键在新 tmux 里 `claude --resume <id>` / `codex resume` 续上

**2. 交互**
- 实时终端（xterm.js，多人同看、只读/可写切换）、快捷键栏、常用指令片段（snippets）、语音输入（手机系统听写即可）
- 不 attach 的“快速回复”：直接对某会话发文字/按键
- 终端录制与回放（asciicast 格式），离开期间的输出可回看，滚动历史持久化

**3. 进程与系统**
- 进程列表（树状，CPU/内存）、kill/信号、按端口查进程
- 一次性命令执行（可多机批量，结果汇总），危险命令（rm -rf、reboot、shutdown 等）二次确认
- 系统指标：CPU/内存/磁盘/GPU/网络、在线时长；服务管理（systemctl / launchctl / Windows 服务）启停查看日志
- 关机/重启/锁屏（需二次确认）

**4. 文件**
- 文件浏览、上传/下载、在线小文件编辑（CodeMirror）、日志 `tail -f`
- 项目视图：自动发现常用项目目录（git 仓库），显示分支/未提交改动/最近提交

**5. 网络与预览**
- 端口转发：把某台机器的 `localhost:3000` 经 Hub 反代成临时 HTTPS 链接，手机上直接预览开发中的网页

**6. 图形桌面**：RustDesk（见下）

**7. Agent 自身运维**
- 自动更新（Hub 下发新版本 + 签名校验）、远程查看 Agent 日志、配置热更新
- 断线自动重连、离线期间事件本地缓存后补报

**安全（完全控制 = 等同远程 shell，必须收紧）**
- Agent 以普通登录用户运行，sudo/管理员操作默认关闭，按机器单独开启
- 登录 Passkey + 敏感操作二次验证；会话超时；所有操作（含终端输入）审计日志
- Hub 仅在 Tailscale 内网可达；Agent token 每机独立可吊销；文件/命令能力可按机器配置白名单

### 图形桌面
不自研。自建 **RustDesk** 服务端（hbbs/hbbr，docker 跑在 Hub 机器上），各 Mac/Windows 装客户端；
Agent 上报 RustDesk ID，PWA 上点“打开桌面”用 `rustdesk://` 深链唤起手机端 RustDesk App。

## 目录与里程碑
新建 `~/cc-fleet/`（独立 git 仓库）：`cmd/agent`、`cmd/hub`、`internal/{proto,discover,pty,store,push}`、
`web/`、`deploy/`（install.sh / install.ps1 / systemd / launchd / docker-compose for RustDesk）、`hooks/report.sh|.ps1`。

1. **M1 骨架**：Hub+Agent 协议、Linux tmux/screen 发现、总览页、只读快照、登录认证。
2. **M2 交互与会话管理**：PTY attach 中继 + xterm.js + 快捷输入；新建/重命名/kill tmux & screen 会话；启动模板。
3. **M3 Claude/Codex**：hooks 上报、状态识别、Web Push 与通知内批准、历史会话 resume。
4. **M4 系统控制**：进程管理、批量命令、文件浏览/上传下载/编辑、系统指标、服务管理、端口转发预览。
5. **M5 跨平台**：macOS（launchd）、Windows ConPTY 托管会话与服务安装、一键安装脚本、Agent 自动更新。
6. **M6 桌面与打磨**：RustDesk 集成、终端录制回放、审计日志、离线缓存。

## 执行方式（文档 + 多 agent 开发测试）

**当前状态**：已建 `~/cc-fleet/`（git init，`go.mod` module `ccfleet`，Go 1.22.12 位于
`~/.local/go/bin`，需 `GOTOOLCHAIN=local`；依赖 gorilla/websocket v1.5.3、creack/pty v1.1.24、x/crypto v0.31.0）；
xterm.js 5.5.0 + addon-fit 待拷入 `web/vendor/`。

**第 0 步：方案落文档（我来做）**
- 本方案整理为 `fleet/docs/DESIGN.md`（架构、能力清单、安全、里程碑）
- 写**接口契约** `fleet/docs/PROTOCOL.md` + `internal/proto/proto.go`：Agent↔Hub WebSocket 消息
  （hello / sessions / req / resp / term_in / term_out / term_resize / term_close / term_exit）、
  RPC 方法表（session.create/kill/rename/send/snapshot、term.open）、Hub 的 HTTP API
  （/api/login、/api/machines、/api/machines/{m}/call、/ws/term）及 JSON 结构。
  契约先定下来，后面并行的 agent 都按它开发，互不阻塞。

**第 1 轮：并行开发（3 个 general-purpose agent，各管互不重叠的目录）**
| Agent | 负责目录 | 交付 |
|---|---|---|
| A 机器端 | `internal/discover`、`internal/control`、`internal/agent`、`cmd/agent` | tmux/screen/进程树发现、会话增删改与快速输入、快照、PTY 终端、断线重连；单测 |
| B 中枢 | `internal/hub`、`cmd/hub` | 密码登录/Cookie、每机 token 增删与吊销热加载、RPC 转发、终端中继、审计日志；用假 agent 做单测 |
| C 前端 | `web/`（embed） | 移动优先 PWA：登录、机器/会话总览、新建会话（模板：claude/codex/shell）、xterm 终端页 + 快捷键栏 + 输入框、重命名/结束 |

公共约束写进每个 agent 的 prompt：只改自己的目录；不改 proto（要改就在报告里提）；
**测试只用 `ccf-test-` 前缀的 tmux/screen 会话，绝不动机器上已有的 screen 会话**。

**第 2 轮：集成测试（1 个测试 agent）**
在本机起 Hub + Agent，用脚本（curl + websocat/Go 测试客户端）把验证清单跑一遍，失败项回给对应模块修。

**第 3 轮：评审**
用 `/code-review` 对整体改动跑一遍，修掉确认的问题后提交 git commit。

本轮范围是 M1 + M2；M3（Claude/Codex hooks + 推送）到 M6 按同样方式在后续轮次推进。

## 验证
- 单机：本机起 Hub + Agent，开 tmux/screen 各一个会话，PWA 中可见并能实时输入；`go test ./...`。
- Claude：在 tmux 里跑 `claude`，触发需权限的工具调用 → 手机收到推送 → 点“批准”后会话继续。
- Codex：完成一轮对话后收到 notify 推送。
- NAT：在家里一台无公网 IP 的机器装 Agent，确认能在线并 attach。
- Windows/macOS：各装一次 Agent，托管会话创建/attach/断线重连；RustDesk 深链能打开桌面。
- 完全控制：手机上新建 screen 会话并运行命令、从模板在指定项目启动 claude、kill 进程、上传文件、批量对 3 台机器执行命令，均成功且有审计记录。
- 安全：未登录访问 API 返回 401；吊销 Agent token 后其立即离线。
