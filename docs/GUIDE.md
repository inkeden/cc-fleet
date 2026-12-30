# cc-fleet 说明文档

**一句话**：cc-fleet 让你在手机或浏览器上统一查看、完全控制分布在多台机器上的 tmux/screen 会话（里面通常跑着 Claude Code、Codex CLI 等长进程）。每台机器上的 **Agent** 主动出站连到中枢 **Hub**，你只和 Hub 打交道。

相关文档：[安装文档](INSTALL.md) · [使用文档](USAGE.md) · [接口契约](PROTOCOL.md) · [远程桌面](RUSTDESK.md) · [项目首页](../README.md) · [产品规划](PRODUCT.md) · [项目说明](PROJECT.md) · [架构](ARCHITECTURE.md) · [开发](DEVELOPMENT.md)

---

## 目录

1. [基本概念](#1-基本概念)
2. [工作原理](#2-工作原理)
3. [安全模型](#3-安全模型)
4. [审计日志](#4-审计日志)
5. [screen 预览的隐形截屏](#5-screen-预览的隐形截屏)
6. [数据存放位置](#6-数据存放位置)
7. [已知限制](#7-已知限制)
8. [FAQ](#8-faq)
9. [路线图状态](#9-路线图状态)
10. [角色与权限模型](#10-角色与权限模型)
11. [会话全量录制](#11-会话全量录制)
12. [Agent 自动更新](#12-agent-自动更新)
13. [离线事件补报](#13-离线事件补报)
14. [Windows 与 ConPTY 托管会话](#14-windows-与-conpty-托管会话)
15. [远程桌面定位](#15-远程桌面定位)

---

## 1. 基本概念

| 概念 | 是什么 | 要点 |
|---|---|---|
| **Hub** | 中枢服务 `cc-fleet-hub`：提供网页（PWA）、HTTP API，接受 agent 和浏览器的 WebSocket，在两者之间转发 | 一个静态 Go 二进制，内嵌前端；数据只有一个 `config.json` 和一个审计日志 |
| **Agent** | 每台被管理机器上的 `cc-fleet-agent`，以**普通用户**身份常驻 | 只出站连 Hub，机器不需开放端口；能看到和管理的是**它所运行的那个系统用户**的 tmux/screen 会话（Windows 为 agent 自管的 ConPTY 托管会话，见 [§14](#14-windows-与-conpty-托管会话)） |
| **用户** | 登录网页的账号 | 由管理员用 CLI 创建；名字 `^[a-z][a-z0-9_-]{1,31}$`；密码 10 字符 ~ 72 字节，bcrypt 存储 |
| **机器** | 某个用户名下注册的一个 agent 接入点 | 名字在**该用户名下**唯一（不同用户可以各有一台 `macbook`）；状态：在线 / 离线 / 从未连接 |
| **token** | agent 连 Hub 的凭证，形如 `ccf_xxx`（`ccf_` + 32 字节随机数的 base64url） | 一台机器一个；**只在生成时显示一次**；Hub 只存 SHA-256；token 决定机器属于哪个用户、叫什么名字 |
| **会话** | 机器上的一个 tmux 或 screen 会话 | 不是 cc-fleet 创建的也会被发现（只要属于 agent 的运行用户）；会话活在机器上，Hub 和 agent 重启都不影响它 |
| **会话 ID** | 会话的唯一标识 | `tmux:<名字>` 或 `screen:<pid>.<名字>`。**重命名后 ID 会变**；网页地址形如 `#/m/<机器>/s/<会话 ID>` |

会话的附加信息由 agent 每 3 秒采集一次：是否有客户端附加、窗口数、前台进程的工作目录和命令名、进程树里是否有 Claude Code / Codex（据此显示 `Claude`/`Codex` 徽标）、预览（可见画面最后一行非空文字）。

---

## 2. 工作原理

```mermaid
flowchart LR
    subgraph 用户
      B[手机 / 浏览器 PWA]
    end
    subgraph 服务器
      N[nginx<br/>HTTPS 终止] --> H[cc-fleet-hub<br/>127.0.0.1:8787]
      H --- D[(config.json<br/>fleet.db<br/>recordings/)]
    end
    subgraph 机器 A / B / C
      A[cc-fleet-agent] --> T[tmux / screen / ConPTY 会话<br/>Claude Code · Codex · shell]
    end
    B -- "HTTPS /api/*<br/>WSS /ws/term" --> N
    A -- "WSS /ws/agent（主动出站）" --> N
```

1. **Agent 上线**：agent 带 `Authorization: Bearer <token>` 连 `wss://<hub>/ws/agent`，先发 `hello`（主机名、系统、架构、版本、可用的会话类型），之后会话列表有变化立即上报、没有变化也至少每 30 秒上报一次。断线后指数退避重连（1s → 30s，带抖动）；token 被拒（401）时每 5 分钟重试一次。
2. **在线判定**：双方互发心跳；Hub 45 秒收不到任何帧即判定离线。同一用户的同名机器重复连接时，Hub 关闭旧连接保留新连接。
3. **总览**：浏览器每 3 秒 `GET /api/machines`，Hub 直接返回内存里各 agent 最近一次上报的结果，不会去打扰 agent。
4. **操作**（新建、重命名、结束、快速回复、取快照）：浏览器 `POST /api/machines/<机器>/call`，Hub 转成 RPC 发给 agent，15 秒超时。Hub 只转发白名单里的方法。
5. **实时终端**：浏览器开 `wss://<hub>/ws/term`，Hub 让 agent 在一个 PTY 里执行 `tmux -u attach-session -t <会话>`（只读加 `-r`）或 `screen -U -x <pid.名字>`，双向转发原始字节。关闭网页只结束这个 attach 客户端，**不会结束会话**。
6. **降级**：实时终端连不上时，网页改为每 2 秒取一次快照（tmux `capture-pane`、screen 隐形截屏），输入转成“快速回复”RPC（tmux `send-keys`、screen `stuff`）。

接口细节见 [PROTOCOL.md](PROTOCOL.md)，架构细节见 [ARCHITECTURE.md](ARCHITECTURE.md)。

---

## 3. 安全模型

**核心原则**：能登录 Hub 的人就能在其名下的机器上以 agent 用户身份执行任意命令（终端就是终端）。所以安全的重点是**保护登录和 token**，并且**每个用户只能碰自己的机器**。

### 3.1 认证

| 对象 | 方式 |
|---|---|
| 浏览器 → Hub | 用户名 + 密码登录，换取 Cookie。密码 bcrypt（cost 12）存储；未知用户、错误密码走相同耗时的比较，返回统一的“用户名或密码错误” |
| Agent → Hub | `Authorization: Bearer ccf_xxx`。Hub 只存 token 的 SHA-256，比较用常量时间；token 无效 → 401 |
| 管理员 | 没有“管理员账号”，管理靠 Hub 服务器上的 CLI，直接读写数据目录（有文件锁），Hub 2 秒内自动重载 |

### 3.2 Cookie 与登录会话

- Cookie 名 `ccf_session`：`HttpOnly`、`SameSite=Strict`，HTTPS 下带 `Secure`（反代场景需要 `--trusted-proxy`，见 [INSTALL.md](INSTALL.md#25-serve-参数)）。
- 值是 32 字节随机数，Hub 内存里只按其 SHA-256 索引。
- **空闲 12 小时**或**登录满 7 天**过期。
- 以下情况登录立即失效，并关闭该登录打开的所有终端：退出登录；密码被修改（网页改密码时保留当前这次登录）；用户被删除；Hub 重启（登录状态只在内存）。

### 3.3 限速

| 规则 | 值 |
|---|---|
| 登录失败延迟 | 每次失败固定等待 1 秒 |
| 按 IP 锁定 | 1 分钟内失败 10 次 → 该 IP 锁 5 分钟（HTTP 429） |
| 并发登录 | 每个 IP 同时最多 2 个登录请求 |

客户端 IP 默认取 TCP 对端；只有对端在 `--trusted-proxy` 内时才采用 `X-Forwarded-For`。

### 3.4 同源校验与安全响应头

- 所有修改状态的请求（非 GET/HEAD）若带 `Origin`，其主机必须与请求的 `Host` 一致，否则 403；带请求体的 `POST`（登录、改密码、添加机器、操作会话）必须是 `Content-Type: application/json`（防表单 CSRF）。Cookie 本身是 `SameSite=Strict`。
- 浏览器终端 WebSocket `/ws/term` **必须**带同源 `Origin`（防跨站 WebSocket 劫持）。
- 响应头：严格 CSP（`script-src 'self'`、`frame-ancestors 'none'`，HTTPS 下 `connect-src` 只放行 `wss://`）、`X-Frame-Options: DENY`、`X-Content-Type-Options: nosniff`、`Referrer-Policy: no-referrer`、HTTPS 下 HSTS（1 年）、`/api/*` 不缓存。
- 未知的 `/api/*` 路径同样要求登录。

### 3.5 多用户隔离

- 每个登录属于一个用户；**普通用户**的所有 API 和终端里的机器名都**只在当前用户名下解析**。
- 别人的机器对普通用户等同不存在：返回与“机器不存在”完全相同的 404 / “unknown machine”，不泄露其是否存在（但这类探测会写进审计日志）。
- 普通用户之间没有共享。**唯一的例外是管理员**：管理员可以跨用户查看与完全控制所有机器（带 `owner=` 参数），并使用网页端管理面。这类跨用户操作会同时记录执行者与归属者。角色与权限的完整说明见 [§10 角色与权限模型](#10-角色与权限模型)。

- **账号不等于用户名**：删号后再建同名账号是全新的，前任的事件、录像、通知和转发链接都不会带过来。
- **登录结束，一切随之结束**：退出、改密、停用、降级或删号会立即断开该登录打开的终端、远程桌面、日志和旁观，并停止通知。
- **隔离以机器（系统用户）为单位**：两个账号若用**同一个系统用户**接入同一台机器，看到的本来就是同一批会话。多人共用一台机器时，每人用自己的系统用户安装 agent。用 root 运行的 agent 能操作整台机器，只应交给可信的人。
- 机器换成另一个账号的 token 后，尚未上传的录像和事件会丢弃，不会传给新账号。

### 3.6 Agent 侧

- agent 只出站，机器上不监听任何端口。
- token 存在 `~/.config/cc-fleet/agent.env`（0600）；agent 启动后把 `CCF_TOKEN` 从自身环境删除，它创建的会话里看不到 token。
- agent 以普通用户运行，能做的事等同于该用户 SSH 登录后能做的事。不要用 root 安装，除非你确实要管理 root 的会话。
- 只读终端：Hub 和 agent 两处都丢弃输入。

### 3.7 token 只存哈希

`config.json` 里每台机器只有 `token_sha256`。因此：

- 数据目录泄露不会泄露可用的 token；
- **token 无法找回**，网页和 CLI 都只在生成时显示一次；丢失只能吊销后重新添加。
- 吊销立即生效：在线连接几秒内被断开。

---

## 4. 审计日志

审计记录存在 hub 数据目录的 **SQLite 数据库 `fleet.db`**（WAL 模式，与活动、录像索引、事件、推送订阅同库）。旧版的 `<数据目录>/audit.jsonl` 会在首次启动时**导入一次并保留为备份**，之后的新记录只写入 `fleet.db`。参考部署：`/var/lib/cc-fleet-hub/fleet.db`。

**查看方式**：管理员在网页端 [审计日志](USAGE.md#123-审计日志) 页按用户、机器、事件类型、关键字、时间范围筛选分页查看（跨用户操作显示“执行者 → 归属者”）。

每条记录含：时间（UTC）、执行者 `user`、跨用户时的归属者 `owner`、`event`、`ip`，以及视事件而定的 `machine`、`method`、`session`、写类操作的参数 / 详情、结果 `ok`、`error`。

主要事件类型：

| event | 何时记录 | 内容 |
|---|---|---|
| `login` / `login.fail` / `logout` | 登录成功 / 失败 / 退出 | 失败时记录尝试的用户名，**不记录密码** |
| `password.change` / `password.reset` | 网页改密码 / 管理员重置密码 | 成功与否 |
| `user.create` / `user.update` / `user.delete` | 管理员新建 / 改（角色、停用、重置密码） / 删除用户 | 目标用户 |
| `agent.add` / `agent.revoke` | 添加 / 吊销机器（网页或管理面） | 机器名（**不记录 token**） |
| `machine.call` | 每次通过 API 的操作（新建、重命名、结束、快速回复、快照，以及 M4 系统控制：进程 / 服务 / 文件 / 转发等） | 方法名、写类操作的**参数**（如 `file.write` 路径、`proc.kill` 的 pid/signal）、结果 |
| `term.open` / `term.close` | 打开 / 关闭实时终端 | 机器、会话、是否只读 |
| `watch.open` / `watch.close` | 管理员开始 / 结束实时旁观 | 机器、会话 |
| `record.config` | 管理员切换某机器的录制开关 | 机器、开 / 关 |
| `forward_open` / `forward_close` / `forward_request` | 建立 / 吊销 / 命中端口转发预览 | 机器、端口、token |

**仍不记录**：实时终端里的逐键输入和屏幕输出**不进审计日志**——它们由[会话全量录制](#11-会话全量录制)单独保存。CLI（`cc-fleet-hub user/agent …`）的本地管理操作也不写审计日志（它们直接改数据目录）。

---

## 5. screen 预览的隐形截屏

**问题**：tmux 有 `capture-pane` 可以干净地读取画面；screen 唯一的类似命令是 `screen -X hardcopy`，但 screen 4.x 的 hardcopy **对每个宽字符只写出低字节**（“中” U+4E2D 变成 `-`），中文无法还原；某些版本还会在用户的屏幕上闪出 “Screen image written”。

**做法**（agent 内置）：

1. 读出该会话当前窗口的尺寸；
2. 在一个**尺寸完全相同**的 PTY 里 `screen -U -x` 临时附加一个 display；
3. screen 会向新 display 发送整屏重绘（UTF-8 正确）；
4. 用内置的简易 VT 终端模型把重绘还原成文字；
5. 挂断这个 display。

因为尺寸一致，窗口不会被改尺寸（不触发 SIGWINCH）；实测（screen 4.09）其他 display 收不到任何字节，用户无感知。

**保护措施**（宁可不截，也不打扰正在使用的会话）：

| 情况 | 处理 |
|---|---|
| 会话里各窗口尺寸不一致 | 不截屏 |
| screenrc 里有常驻状态行（`caption always`、`hardstatus alwayslastline/alwaysfirstline`） | display 多给一行 |
| screenrc 里 `autodetach off` | 不对 Detached 会话截屏（挂断最后一个 display 会结束会话） |
| 截屏后复查发现窗口尺寸变了 | 该会话加入黑名单，直到 agent 重启都不再用这种方式截屏 |

screenrc（`$SCREENRC` 或 `~/.screenrc`，以及系统 screenrc）只在 agent 启动时读一次，修改后需重启 agent。

**频率与开销**：预览在后台每 20 秒刷新一次，最多 2 个并发，每次 6 秒超时。`cc-fleet-agent --screen-preview=false` 可关闭（此时 screen 会话卡片显示“（无预览）”）。

**快照**：终端页的快照（菜单“刷新快照”、快照模式）对 screen 也用同样的方法，所以**只有当前可见画面，没有滚动历史**。截屏因保护措施被跳过或失败时，快照会报错“screen snapshot unavailable”，请改用实时终端查看。

---

## 6. 数据存放位置

| 位置 | 内容 | 敏感度 |
|---|---|---|
| **Hub** `<数据目录>/config.json` | 用户（名字、角色、是否停用、bcrypt 密码哈希、创建/改密时间）、机器（归属用户、名字、token SHA-256、录制开关、创建时间） | 高。0600 |
| **Hub** `<数据目录>/fleet.db` | SQLite（WAL）：审计、用户活动、录像索引与去 ANSI 全文（FTS5）、事件、推送订阅、VAPID 密钥与元数据 | 高。0600 |
| **Hub** `<数据目录>/audit.jsonl` | 旧版审计日志，首次启动导入后保留为备份 | 中。0600 |
| **Hub** `<数据目录>/recordings/<用户>/<机器>/<会话>/<起始时间>.cast.gz` | 会话全量录像（asciicast v2，gzip，见 [§11](#11-会话全量录制)） | 高。默认永久保留 |
| **Hub** `<数据目录>/.config.lock` | CLI 与服务之间的文件锁 | — |
| **Hub** 内存 | 登录会话、各机器的最新状态和会话列表、端口转发表 | 重启即丢 |
| **Hub** `/opt/cc-fleet/dist` | 公开下载的 agent 二进制、`install.sh` / `install.ps1`、`VERSION`、签名 `manifest.json` | 公开 |
| **Agent** `~/.local/bin/cc-fleet-agent`（Windows：`%LOCALAPPDATA%\cc-fleet\cc-fleet-agent.exe`） | 程序 | — |
| **Agent** `~/.config/cc-fleet/agent.env`（Windows：`%LOCALAPPDATA%\cc-fleet\agent.env`） | `CCF_HUB`、**`CCF_TOKEN` 明文**、`PATH`、`LANG`、`SHELL`（Windows 用 `icacls` 收紧权限） | 高。0600 |
| **Agent** 事件 spool（agent 状态目录） | 待确认的会话事件，掉电不丢、重连续传（见 [§13](#13-离线事件补报)） | 低 |
| **Agent** `~/.config/systemd/user/cc-fleet-agent.service` / `~/Library/LaunchAgents/com.ccfleet.agent.plist` / Windows 服务 `cc-fleet-agent` | 服务定义 | — |
| **Agent** `~/.config/cc-fleet/agent.log`（Windows：`%LOCALAPPDATA%\cc-fleet\agent.log`） | macOS / 无 systemd / Windows 的日志（Linux systemd 下在 journal） | 低 |
| **浏览器** localStorage（`ccf.*`） | 上次用户名、新建会话的类型和目录、“不带回车”开关、字号 | 低，不含密码 |
| **浏览器** Cookie `ccf_session` | 登录凭证 | 高，HttpOnly |
| **浏览器** Service Worker 缓存 | 前端静态文件（离线也能打开外壳），不缓存 `/api/` 和 `/ws/` | — |

Hub 数据目录默认是 `~/.local/share/cc-fleet-hub`，参考部署为 `/var/lib/cc-fleet-hub`。**要完整备份请备份整个数据目录**：`config.json`（用户与机器）、`fleet.db`（审计 / 活动 / 事件 / 录像索引 / 推送）和 `recordings/`（录像文件）。

**数据永久保留与磁盘监控**：录像默认**永久保留**（`serve --recording-retention DAYS` 可设过期天数，`0`=永久），事件默认保留 90 天（`--event-retention DAYS`，`0`=永久）。由于录像只增不减，hub 会监控数据目录所在磁盘的剩余空间，低于阈值（`--low-space-gb N`，默认 20 GiB）时在各管理员页顶部弹出告警横幅、并在[存储页](USAGE.md#126-存储)标红；**空间耗尽时录制可能停止**，请及时清理或扩容。

> 实时终端的**交互内容**（逐键输入、屏幕输出）不落 Hub；但开启录制后，会话的**全部输出**会以录像形式长期保存在 Hub 上（见 [§11](#11-会话全量录制)）。

---

## 7. 已知限制

| 限制 | 说明 |
|---|---|
| **screen 快照没有滚动历史** | 见 [§5](#5-screen-预览的隐形截屏)。需要看历史请用实时终端（本地 5000 行缓冲，从打开时开始累积）或 tmux |
| **手机尺寸会改变窗口大小** | 可写的实时终端就是一个普通的 attach 客户端，tmux（默认 `window-size latest`）和 screen 会把窗口调成最近活动客户端的尺寸。手机打开后，电脑上的 tmux 可能被缩窄，或出现填充点。缓解：用**只读模式**（tmux ≥ 3.2 时只读客户端不参与尺寸计算）；或在电脑上重新操作一下让尺寸回来 |
| Linux / macOS 只有 tmux 和 screen | 普通 SSH 里的前台进程、nohup 后台进程看不到；Windows 则只有 agent 自管的 ConPTY 托管会话（见 [§14](#14-windows-与-conpty-托管会话)） |
| 本机直接敲入的键未被录制 | 全量录制只录到会话的**输出**；用户在本机直接敲入已有会话的**输入**无法被捕获（tmux/screen 不向被动客户端暴露本地键入）。平台新建会话的网页输入由 hub 侧补记。见 [§11](#11-会话全量录制) |
| Codex 审批需额外配置 | Codex 的 notify 不含审批事件；cc-fleet 改从 Codex 输出的 OSC 9 通知识别「等待批准」。需录制开启（默认开）+ 会话在 tmux 内 + Codex 配 `tui.notification_method=osc9`，满足后 Codex 审批与 Claude 一样生效（见 [PROTOCOL.md](PROTOCOL.md)） |
| 只看到 agent 用户的会话 | tmux/screen 的会话按系统用户隔离。同一台机器上多个系统用户需要各装一个 agent（各自一台“机器”） |
| tmux 自定义 socket 看不到 | 用 `tmux -L xxx` / `-S path` 建的会话不会被发现 |
| Hub 重启后所有人需重新登录 | 登录状态只在内存 |
| 新建会话命令是“打字 + 回车”送入的 | 命令会出现在 shell 历史里；命令结束后会话停留在 shell |
| 预览只有一行、有延迟 | tmux 随 3 秒轮询更新，screen 每 20 秒 |
| 快照模式的按键有限 | 只支持常用命名键，F 键、Alt 组合等会被丢弃 |
| Hub 只构建 linux/amd64 | 其他平台需自行 `go build ./cmd/hub`（agent 已覆盖 Linux / macOS / Windows） |
| 端口转发只代理 HTTP | v1 不升级 WebSocket，请求 / 响应体上限 10 MiB |

---

## 8. FAQ

**Q：关掉网页 / 手机锁屏，Claude Code 会停吗？**
不会。会话运行在机器上的 tmux/screen 里，网页只是一个 attach 客户端。关闭网页只结束这个客户端。

**Q：Hub 挂了或重启，会话会丢吗？**
不会。Hub 不保存会话内容；恢复后 agent 自动重连，大家重新登录即可。

**Q：重启 agent（或升级 agent）会结束会话吗？**
Linux / macOS **不会**：会话在独立的 tmux/screen 进程里，systemd 单元用 `KillMode=process`、launchd 用 `AbandonProcessGroup`，只结束 agent 进程本身（[自动更新](#12-agent-自动更新)重启同理）。见 [INSTALL.md](INSTALL.md#31-一键安装推荐)。
**Windows 例外**：ConPTY 托管会话由 agent 进程持有，重启 / 升级 / 卸载 agent 会一并结束这些会话（见 [§14](#14-windows-与-conpty-托管会话)）。

**Q：我在机器上自己 `tmux new -s foo` 建的会话能看到吗？**
能，只要是 agent 运行用户的、默认 socket 的会话，3 秒内就会出现在总览里。

**Q：被管理的机器需要公网 IP 或开放端口吗？**
不需要。agent 主动出站连 Hub（443 端口的 WSS），NAT 后、内网里都可以。

**Q：token 忘记保存了怎么办？**
无法找回（Hub 只存哈希）。在“机器管理”里吊销，再用同一个名字重新添加。

**Q：两个人能看到彼此的机器吗？**
不能。机器属于生成 token 的用户，其他用户完全看不到。需要共用一台机器就各自添加、各自装一个 agent（在不同系统用户下），或共用一个账号。

**Q：能同时在电脑和手机上打开同一个会话吗？**
能，和两个终端同时 attach 一样，两边看到同样的画面、都能输入。注意窗口尺寸会跟随最近活动的那一端（见[已知限制](#7-已知限制)）。

**Q：为什么终端页显示“快照模式”？**
实时终端的 WebSocket 没建立起来（通常是反代配置问题）或 10 秒内没有输出。快照模式仍能看、能输入，只是 2 秒刷新一次。排查见 [INSTALL.md § 排障清单](INSTALL.md#4-排障清单)。

**Q：网页里输入的内容、终端输出会被记录吗？**
两件事要分开：**审计日志**只记录通过 API 的操作参数（含快照模式“快速回复”的文字），不记实时终端的逐键输入和屏幕输出（见 [§4](#4-审计日志)）。但如果该机器**开启了录制**，会话的**全部输出**会被持久保存为录像、管理员可回放（见 [§11](#11-会话全量录制)）。

**Q：我的会话会被录下来吗？谁能看？**
取决于管理员是否对该机器开启录制（全局 `--record` 且未被单独关闭）。开启后**每个**会话的输出都会被录制并永久保留，**只有管理员**能回放、搜索、实时旁观。界面**不会**向被录制者单独提示（见 [§11](#11-会话全量录制) 的隐私说明）。

**Q：如何给别人开账号 / 开管理员？**
在 Hub 服务器上 `cc-fleet-hub user add <名字> --data /var/lib/cc-fleet-hub`（加 `--admin` 开管理员），或由管理员在网页端用户管理页新建，见 [USAGE.md § 管理员 CLI](USAGE.md#9-管理员-cli)。

**Q：发布新版 agent 后要逐台重装吗？**
一般不用。agent 会自动检查并通过签名校验后自更新（见 [§12](#12-agent-自动更新)）；手动重跑安装脚本仍有效，用于强制或离线升级。

---

## 9. 路线图状态

路线图 **M1 → M6 已全部上线**。本节原为“规划中”，相关能力现已落地，分别见：

- 管理员角色与网页端管理：[§10 角色与权限模型](#10-角色与权限模型)、[USAGE.md § 管理员功能](USAGE.md#12-管理员功能网页端)。
- 会话全量录制与回放 / 搜索 / 实时旁观：[§11 会话全量录制](#11-会话全量录制)。
- Claude / Codex 状态与推送通知：[USAGE.md § 事件、通知与推送](USAGE.md#10-事件通知与推送)、[PROTOCOL.md §8–§10](PROTOCOL.md)。
- 系统控制（进程 / 服务 / 文件 / 日志 / 转发）：[USAGE.md § 系统控制](USAGE.md#11-系统控制)。
- 跨平台与自动更新：[§12 Agent 自动更新](#12-agent-自动更新)、[§14 Windows 与 ConPTY](#14-windows-与-conpty-托管会话)。
- 离线补报与远程桌面：[§13 离线事件补报](#13-离线事件补报)、[§15 远程桌面定位](#15-远程桌面定位)。

产品视角的里程碑与取舍见 [PRODUCT.md](PRODUCT.md)、[PROJECT.md](PROJECT.md)。

---

## 10. 角色与权限模型

每个用户有一个**角色**（`admin` | `user`）和一个**停用**标志（`disabled`）。`/api/me` 返回 `{username, role}`，前端据此显示管理员菜单。

| 对象 | 普通用户（`user`） | 管理员（`admin`） |
|---|---|---|
| 自己的机器 / 会话 | 完全控制（终端、输入、新建 / 结束、系统控制、端口转发、远程桌面深链） | 同左 |
| 别人的机器 / 会话 | **完全不可见、不可访问**（返回与“机器不存在”一致的 404，不可探测） | 可带 `owner=<用户>` 完全控制：终端、输入、新建 / 结束会话、系统控制等，与机器主人等同 |
| 网页管理面 `/api/admin/*` | 一律 **404**（与未注册路由完全一致，管理面不可探测） | 可用：用户管理、全部机器、审计、活动、录像、存储 |
| 实时旁观 / 回放录像 | 否 | 是 |

- **提权与约束**：管理员可在 CLI 或网页端改他人角色、停用 / 启用、重置密码、删除用户。系统始终保证**至少保留一个“已启用的管理员”**——降级 / 停用 / 删除最后一个管理员会被拒绝（CLI 与 API 都拦）。
- **停用**：被停用的用户无法登录、现有登录立即失效，但其机器与录像保留；重新 `enable` 即恢复。
- **审计**：管理员的每次写操作、每次跨用户控制都写入审计，同时记录执行者 `user` 与归属者 `owner`（见 [§4](#4-审计日志)）。
- **核心原则不变**：能完全控制一台机器的人（机器主人或管理员）等同于能在该机器上以 agent 用户身份执行任意命令。因此谁是管理员要慎重，管理员账号的密码与登录同样是高价值目标。

## 11. 会话全量录制

开启后，agent **持续录制每个 tmux / screen（Windows 为 ConPTY）会话的全部输出**，包括用户在**本机直接操作**产生的输出；平台新建的会话还会把网页端送入的**输入**一并补记。录像用 **asciicast v2** 格式（gzip）保存在 hub，默认**永久保留**，管理员可回放（拖动 / 倍速）、对输出做**全文搜索**、以及对在线会话**实时旁观**（见 [USAGE.md §12.5](USAGE.md#125-录像与实时旁观)）。

**开关**：

- 全局 `serve --record`（默认开启；`--record=false` 全局关闭）。
- 每台机器可由管理员在[全部机器](USAGE.md#122-全部机器)页单独开 / 关，立即下发给在线 agent。**有效开关 = 全局开启 且 该机器未被单独关闭**。

**工作原理**（不打扰正在使用的会话）：

- **tmux**：为每个会话挂一个只读控制模式客户端（`tmux -C attach -r -f read-only,ignore-size`），解析其 `%output` 事件，不改窗口尺寸；发现逻辑会把这个客户端排除在“已附加”判断外。
- **screen**：常驻一个**隐形 display**（复用 [§5](#5-screen-预览的隐形截屏) 的隐形截屏技术）读取实时输出，并跟踪窗口尺寸使录制 display 始终不小于其他 display，避免把用户窗口“钉”小。**不用** `screen -X log on`（会在用户屏幕闪提示）。
- 每段录像带终端宽高，回放宽度正确；断线 / 离线期间 agent 本地缓冲，重连续传，不丢。

**隐私与合规提示**（请务必知悉）：

- 录制对会话本身**无打扰**，但界面**不会**向被录制者单独提示“你正在被录制”——包括用户在本机直接敲的命令，其输出也会进入录像。
- 录像**永久保留**且管理员可回放、全文搜索、实时旁观，等于对机器活动的持续留痕。开启录制前应确保相关人员知情。
- 是否录制、录制范围、保留期限、以及在你所在法域（如涉及对他人机器或共享机器的监看）是否合法合规，**由部署与使用 cc-fleet 的人自行负责**。cc-fleet 只提供能力，不替你做合规判断。

## 12. Agent 自动更新

发布新版本后，无需逐台登录升级：

1. 构建脚本把发布版本写进 `dist/VERSION`，并生成 **Ed25519 签名**的 `manifest.json`（私钥不入库，只在构建 / 发布时持有）。
2. agent 在 hello 时上报自己的版本 / 平台；hub 比对 `dist/VERSION`，不同即通过 WebSocket 下发更新通知（`manifest_url` 默认 `/dl/manifest.json`）。
3. agent 拉取 manifest，用**编译进二进制的发布公钥**验签 → 取本机 `os/arch` 对应的二进制 → 从 `/dl/` 下载 → 校验 **SHA-256** → **原子替换**自身 → 退出，由服务管理器（systemd `Restart=always` / launchd `KeepAlive` / Windows 服务）在新二进制上重启。

**信任与兜底**：WebSocket 本就由 token + TLS 鉴权，签名额外保证**公开下载路径 `/dl/` 未被篡改**，并让“编译进 agent 的公钥”成为信任锚——即使 hub / CDN 被篡改也无法推送伪造二进制。公钥为空、验签失败、SHA-256 不符、下载失败、manifest 缺本平台 artifact，都会**放弃更新、保留旧二进制继续运行**，并对同一坏版本节流。该机制已在生产实证。Windows 下运行中的 `.exe` 不能原地覆盖，自更新会先把旧 exe 改名再写新 exe，退出后由服务拉起。

## 13. 离线事件补报

Claude / Codex 的活动事件采用**至少一次投递 + hub 按 id 去重**，保证断线 / 离线期间不丢、重连不重复：

- agent 为每个事件分配唯一 id，先落盘到本地**事件 spool**（掉电不丢）；连接可用时按顺序发送未确认事件。
- hub 入库时按 `(归属用户, 机器, id)` **幂等去重**，无论是否重复都回 ACK，agent 据此推进 spool 游标并适时截断；重连时从最后一次 ACK 之后重发。
- spool 有上限，超限丢最旧并记日志。结果：断线 / 离线不丢事件、重连不产生重复行。

## 14. Windows 与 ConPTY 托管会话

Windows 没有 tmux / screen，agent 用 **ConPTY**（`CreatePseudoConsole`）**自管托管会话**：网页“新建会话”会起一个 PowerShell / cmd，由 **agent 进程持有** PTY 并转发，多个浏览器可共享同一会话（后加入者先收到当前屏幕快照）。随 Windows 服务（开机自启、失败自动重启）与 `install.ps1` 安装（见 [INSTALL.md §3.1](INSTALL.md#31-一键安装推荐)）。

**与 Linux / macOS 的关键差异**：托管会话的生命周期**绑定 agent 进程**。因此 **重启 / 升级 / 卸载 agent 会一并结束这些会话**（Linux / macOS 的 tmux/screen 会话则独立于 agent、不受影响）。在 Windows 上做 agent 维护前，注意其中正在运行的任务会被终止。

## 15. 远程桌面定位

cc-fleet 提供两种远程桌面方式，各有适用场景：

**① 网页远程桌面（VNC，控制端免装 App）**：被控端跑一个只监听本机回环的 VNC 服务，agent 通过既有出站连接把该端口桥接回 hub，浏览器里用内置 **noVNC** 渲染——你在手机 / 电脑浏览器里直接操作远端桌面。

- 复用终端那套 `term_in/term_out/term_exit` 字节帧（hub 的 `termStream` 本就是协议无关的字节泵），**不新增传输层**；入口 `GET /ws/vnc`。
- **只连回环**：agent 的 `vnc.open` 恒拨 `127.0.0.1`，端口是唯一旋钮并做范围校验，无法连内网其它主机（防 SSRF）；不开放任何入站端口。
- **一键开启（`vnc.ensure`）**：未检测到服务时，Linux（X11+x11vnc）可由 agent 直接 `-localhost` 拉起 x11vnc 并自动进入查看页；macOS/Windows/无 DISPLAY 退化为给出引导命令（不自动提权、不自动安装）。agent 启动的服务同样只绑 `127.0.0.1`。
- VNC 服务自身的密码由 noVNC 在浏览器里直接与服务端校验，**cc-fleet 全程不经手**；本期被控端覆盖 macOS（内置屏幕共享）、Linux（x11vnc，X11；Wayland 暂不支持），Windows 需第三方 VNC 服务端。

**② RustDesk 深链（对接自建 RustDesk 中继）**：cc-fleet 只做**发现**（agent 只读被控端的 RustDesk 设备 id，不改其配置）和**深链**（控制页给出 `rustdesk://<id>`，点击在你本地的 RustDesk 客户端直连）。

- **中继（hbbs/hbbr）由你自建**：cc-fleet 不代管 RustDesk 的任何凭据，也不下发 / 改写 agent 机器上的 RustDesk 配置。
- **前提**：被控端与控制端的 RustDesk 必须指向**同一台自建中继、填入相同的 Key**，否则深链点开也连不通。
- 部署步骤（docker 自建 hbbs/hbbr）与两端配置见 [RUSTDESK.md](RUSTDESK.md)；网页使用见 [USAGE.md §11.7](USAGE.md#117-远程桌面)。
