# cc-fleet 架构文档

本文描述 cc-fleet **当前代码**（生产版本 `34cf86f`，路线图 M1→M6 已全部上线）的实现架构：组件、数据流、关键时序、安全与存储设计，以及几处容易改坏的技术细节。
接口的逐字段定义以 [`internal/proto/proto.go`](../internal/proto/proto.go) 和 [PROTOCOL.md](PROTOCOL.md) 为准，本文不重复字段表。

> 本文结构：§1–§11 是基础架构（会话发现 / 终端中继 / 多用户 / 安全 / 前端 / 扩展点），§12–§19 是 M1 之后陆续上线的子系统
> （管理员与审计、SQLite 存储、全量录制、事件与推送、系统控制、跨平台 Windows 后端、Agent 自动更新、RustDesk）。
> §1–§11 的小节编号（如 §5.2、§6.3、§8.6）在文内被交叉引用，未重排。

相关文档：

| 文档 | 内容 |
|---|---|
| [README.md](../README.md) | 项目简介与入口 |
| [PRODUCT.md](PRODUCT.md) | 产品定位、功能与路线图 |
| [INSTALL.md](INSTALL.md) | Hub 部署与 Agent 安装 |
| [USAGE.md](USAGE.md) / [GUIDE.md](GUIDE.md) | 使用说明 |
| [PROTOCOL.md](PROTOCOL.md) | 接口契约（Agent↔Hub、浏览器↔Hub、命令行） |
| [DEVELOPMENT.md](DEVELOPMENT.md) | 开发、测试、发布流程 |
| [PROJECT.md](PROJECT.md) | 项目管理与进度 |
| [DESIGN.md](DESIGN.md) | 最初的设计方案（部分远期项的措辞与当前实现不同） |
| [RUSTDESK.md](RUSTDESK.md) | 远程桌面：自建 RustDesk 中继与深链 |

> 说明：DESIGN.md 是立项时的方案。其中 **SQLite 存储**（`fleet.db`，见 §13）、**Web Push**（见 §15）已经落地；
> 而 Vite + Preact、Passkey 仍**未采用**——前端依旧是无构建的原生 ES module、用户名 + 密码登录。
> 用户与机器仍存在 `config.json`（见 §9），审计 / 活动 / 录像索引 / 事件 / 推送订阅存 `fleet.db`（见 §13）。

---

## 1. 总体架构

### 1.1 组件

| 组件 | 形态 | 职责 |
|---|---|---|
| **Agent** `cc-fleet-agent` | 每台机器一个 Go 单二进制，以普通用户身份运行（Linux systemd `--user` / macOS launchd / Windows 服务） | 主动出站连 Hub；发现本机 tmux/screen 会话并上报（Windows 用 ConPTY 托管会话，见 §17）；执行 RPC（会话操作 + M4 系统控制，见 §16）；在 PTY 里 attach 会话，转发终端字节流；**全量录制**每个会话并本地 spool（§14）；监听本机事件口接收 Claude/Codex hook（§15）；收到 hub 下发的更新通知后验签自替换（§18） |
| **Hub** `cc-fleet-hub` | 中心服务器 Go 单二进制，systemd 系统服务 | 用户登录与会话管理；多角色鉴权（admin / user，见 §12）；Agent token 校验与吊销；RPC 转发（方法白名单）；终端 WebSocket 中继；审计 / 活动 / 录像索引 / 事件 / 推送订阅存 SQLite（§13）；接收并落地录制、实时旁观（§14）；Web Push（§15）；读 `--dist` 的 `VERSION` 推送 Agent 更新（§18）；提供内嵌 PWA 与 `/dl/` 下载（含签名 `manifest.json`） |
| **PWA** | 纯静态 ES module + xterm.js，`embed` 进 Hub 二进制 | 移动优先的界面：会话总览、新建会话、实时终端、快捷键栏、快照降级、机器管理、修改密码；事件页、系统控制（进程 / 服务 / 文件 / 端口转发）、远程桌面入口；管理员额外有用户管理、全局审计 / 活动、录像回放与实时旁观 |
| **nginx** | 反向代理 | TLS 终结（certbot 证书）、WebSocket 升级、转发到 `127.0.0.1:8787` |
| **tmux / screen** | 各机器上已有的终端复用器 | 会话的真正载体。Agent 只是它们的“客户端”，Agent 退出或重启不影响会话 |

### 1.2 组件图

```mermaid
flowchart LR
    subgraph Client["用户设备"]
        B["浏览器 / 手机 PWA<br/>(xterm.js)"]
    end

    subgraph Server["Hub 主机 (fleet.example.com)"]
        N["nginx<br/>TLS :443"]
        H["cc-fleet-hub<br/>127.0.0.1:8787"]
        D[("/var/lib/cc-fleet-hub<br/>config.json · fleet.db<br/>recordings/ · audit.jsonl(冷备)")]
        DL[("/opt/cc-fleet/dist<br/>install.sh/.ps1 · agent 二进制<br/>VERSION · manifest.json(签名)")]
    end

    subgraph M1["机器 A（可在 NAT 后，Linux/macOS）"]
        A1["cc-fleet-agent<br/>事件口 127.0.0.1:随机端口"]
        T1["tmux server"]
        S1["screen 会话"]
    end

    subgraph M2["机器 B（Windows）"]
        A2["cc-fleet-agent<br/>ConPTY 托管会话"]
    end

    B -- "HTTPS /api/*  ·  WSS /ws/term,/ws/watch,/ws/tail  ·  /fwd/*" --> N
    A1 -- "WSS /ws/agent（出站）" --> N
    A2 -- "WSS /ws/agent（出站）" --> N
    N -- "HTTP / WS" --> H
    H --- D
    H -.->|"/dl/*"| DL
    A1 -- "tmux / screen 命令 + PTY attach + 只读录制观察者" --> T1
    A1 --> S1
    A2 -- "ConPTY 读写" --> A2
```

要点：

- **所有连接都指向 Hub**。Agent 主动出站，所以机器在 NAT、防火墙后都能接入，不需要 VPN，也不需要开入站端口。
- 浏览器从不直连 Agent，一切操作都经 Hub 鉴权、按用户隔离、写审计后再转发。
- Hub 的**运行态**（机器在线状态、会话列表、登录会话、端口转发表）仍在内存里，重启后 Agent 会自动重连重新上报，**所有用户需要重新登录**（登录会话不落盘）。
  但**审计、用户活动、录像索引、事件、推送订阅已持久化到 SQLite `fleet.db`**（§13），重启不丢；录像文件在 `recordings/`（§14）。
- `/fwd/{token}/*` 是**公开**的临时端口转发反代（无需登录，凭不可猜 token），见 §16.3。

### 1.3 部署拓扑（生产）

```mermaid
flowchart TB
    subgraph Internet["公网"]
        Phone["手机 / 浏览器"]
        Remote["其他机器上的 agent"]
    end
    subgraph Host["Hub 主机"]
        NG["nginx :80/:443<br/>/etc/nginx/sites-available/cc-fleet"]
        HUB["systemd: cc-fleet-hub<br/>User=ubuntu, 127.0.0.1:8787<br/>--trusted-proxy 127.0.0.1/32"]
        BIN["/opt/cc-fleet/bin/cc-fleet-hub"]
        DIST["/opt/cc-fleet/dist → /dl/<br/>agent×6 · install.sh/.ps1<br/>VERSION · manifest.json"]
        DATA["/var/lib/cc-fleet-hub (0700)<br/>config.json · fleet.db · recordings/"]
        LA["systemd --user: cc-fleet-agent<br/>（本机，KillMode=process）"]
        SCR["用户的 screen / tmux 会话"]
    end
    Phone -->|"https / wss"| NG
    Remote -->|"wss /ws/agent"| NG
    LA -->|"wss https://fleet.example.com"| NG
    NG -->|"proxy_pass"| HUB
    HUB --- BIN
    HUB --- DIST
    HUB --- DATA
    LA --> SCR
```

- nginx 配置见 [`deploy/nginx-cc-fleet.conf`](../deploy/nginx-cc-fleet.conf)：`/ws/` 单独一段，开启 `Upgrade`、`proxy_buffering off`、读写超时 3600s；其余路径超时 60s；`client_max_body_size 1m`。仓库里的文件只有 `listen 80`，`listen 443 ssl` 与 80→443 跳转由 certbot 追加。
- Hub 的 systemd 单元见 [`deploy/cc-fleet-hub.service`](../deploy/cc-fleet-hub.service)：`ProtectSystem=strict`、`ProtectHome=yes`、`PrivateTmp`、`PrivateDevices`、`NoNewPrivileges`、`UMask=0077`，只有 `/var/lib/cc-fleet-hub` 可写。
- 本机的 Agent 与远端机器一样，经公网域名连 Hub（不走 loopback 直连）。
- `--dist /opt/cc-fleet/dist` 把发布目录公开在 `/dl/`：6 个 agent 二进制、`install.sh`/`install.ps1`、`VERSION`（Hub 据此判断是否推送更新，§18）、签名的 `manifest.json`。
  `/dl/` 只提供目录**第一层**的普通文件，hub 二进制**不**放进 dist（见 §8.7）。
- 数据目录新增 **`fleet.db`**（SQLite，WAL 模式，`-wal`/`-shm` 伴生文件均 0600）与 **`recordings/`**（录像，§14）；
  历史 `audit.jsonl` 首次启动导入 `fleet.db` 后仍作为**冷备份**继续追加写（读取以 `fleet.db` 为准，见 §13）。

---

## 2. Agent 结构

代码：`cmd/agent`、`internal/agent`（连接与流）、`internal/discover`（只读发现）、`internal/control`（会话操作）。

```mermaid
flowchart TB
    subgraph agent["internal/agent"]
        RUN["Agent.Run<br/>重连循环 + 退避"]
        CONN["conn.serve<br/>读循环 / dispatch"]
        SL["sessionsLoop<br/>每 3s 发现"]
        PL["pingLoop<br/>每 20s 应用层 ping"]
        RQ["handleReq（每个 req 一个 goroutine）"]
        ST["stream 表 + 墓碑表"]
        BE["Backend 接口<br/>LocalBackend"]
    end
    subgraph disc["internal/discover"]
        DSC["Discover：ps + tmux list-* + screen -ls"]
        PC["previewCache（screen 预览，20s）"]
        CAP["ScreenCapture + VT 模型"]
    end
    subgraph ctl["internal/control"]
        CTRL["Create / Kill / Rename / Send / Snapshot / AttachCommand"]
    end
    RUN --> CONN
    CONN --> SL
    CONN --> PL
    CONN --> RQ
    CONN --> ST
    SL --> BE
    RQ --> BE
    BE --> DSC
    BE --> CTRL
    DSC --> PC --> CAP
    CTRL --> CAP
```

### 2.1 启动

- 参数：`--hub`（或 `CCF_HUB`）、`--token`（或 `CCF_TOKEN`）、`--poll`（默认 3s，最小 500ms）、`--screen-preview`（默认开）、`--version`。
- **启动后立即 `os.Unsetenv("CCF_TOKEN")`**：Agent 新建的 tmux server、screen 会话、attach 客户端都继承它的环境，token 不能出现在用户 shell 里。
- `NormalizeHubURL` 接受 `ws://`、`wss://`、`http://`、`https://` 或裸 `host:port`，统一转换为 `ws(s)://…/ws/agent`。

### 2.2 发现循环（sessionsLoop）

每个连接一个 goroutine：

1. 调用 `Backend.Sessions`（超时 20s）→ `discover.Discover`：
   - 一次 `ps -eo pid=,ppid=,pgid=,tpgid=,comm=,args=` 建进程表（`ProcTable`）；
   - tmux：`list-sessions -F` + `list-panes -a -F`，活动窗口的活动 pane 提供 `cwd` / `command`；预览为 `capture-pane -p -t =name:` 的最后一个非空行；
   - screen：`screen -ls` 解析（`pid.name`、Attached/Detached、创建时间）；screen 不暴露活动窗口，所以取 screen 服务进程的各窗口子进程里“前台进程”最深的一个作为 `command`，Linux 下用 `/proc/<pid>/cwd` 取 `cwd`；
   - AI CLI 识别：在会话进程树里找 `claude` / `codex`（含 `node …/claude-code/cli.js` 这类形式），填 `Session.Agent`。
2. 结果 JSON 序列化后与上次比较：**有变化立即发 `sessions`，否则至少每 30s 重发一次**。
3. 执行了 create / kill / rename / send 之后，RPC 处理器调用 `triggerRefresh()`，发现循环在 300ms 后（让回显稳定）提前跑一轮，前端几乎立刻看到变化。

### 2.3 RPC 分发

- 读循环收到 `req` 后 `go handleReq(m)`，每个请求独立 goroutine，互不阻塞；单个请求上下文超时 14s（Hub 端 15s 放弃，Agent 先于 Hub 超时，错误能回传）。
- `call()` 按 `method` 分派到 `Backend`：`session.create/kill/rename/send/snapshot`、`term.open`；未知方法返回 `unknown method`。
- 结果统一包成 `resp{id, ok, error, data}`；`data` 为空时发 `{}`。
- `call()` 可返回一个 `after(ok)` 回调，在 `resp` **发送之后**执行——`term.open` 用它保证 Hub 先收到 OK、再收到第一帧 `term_out`。

`Backend` 是 Agent 的唯一扩展/替身点：`LocalBackend` 用 `discover` + `control` 实现；测试用假实现。

### 2.4 PTY 终端流

`term.open` → `openStream`：

1. 校验 stream id 非空、未占用、不在墓碑表里；
2. `Backend.AttachCommand` 解析会话并给出 argv：
   - tmux：`tmux -u attach-session -t =<name>`；只读时 `-r`，若 tmux ≥ 3.2 则改为 `-f read-only,ignore-size`（见 §6.3）；
   - screen：`screen -U -x <pid>.<name>`（screen 没有只读 attach，只读由 Agent 丢弃输入和 resize 实现）；
3. 用 `creack/pty` 以浏览器给的 `cols×rows`（上限 1000）启动，环境去掉 `TMUX`/`TMUX_PANE`/`STY`/`WINDOW`（避免被判定为嵌套）并设 `TERM=xterm-256color`，工作目录为 home；
4. 加锁注册到 stream 表（注册时再查一次墓碑和重复）；
5. `resp` 发送成功后 `after` 回调启动 `pump`：读 PTY（32 KiB 缓冲）→ `term_out`。

运行中：`term_in` 写 PTY（只读流丢弃）、`term_resize` 调 `pty.Setsize`（只读流忽略）。

结束有两条路径：

| 触发 | 行为 | 是否发 `term_exit` |
|---|---|---|
| attach 进程自己退出（会话被 kill、用户在终端里 detach） | `pump` 读到 EOF → 等进程回收（必要时 SIGHUP、再 SIGKILL，各 2s 宽限）→ 移出表 | 是（带退出错误） |
| Hub 发 `term_close` / 连接断开 | `close()`：SIGHUP → 2s 后 SIGKILL；tmux/screen 把挂断的客户端视为 detach，**会话保留** | 否 |

### 2.5 墓碑机制

`term.open` 的处理需要解析会话、起进程，可能比较慢；Hub 在 15s 调用超时后会补发 `term_close`。如果 `term_close` 先于注册到达，Agent 找不到该 stream，就会留下一个孤儿 attach 进程。

解决：`closeFromHub` 找不到 stream 时把 id 记入**墓碑表**（有界 FIFO，最多 256 个）。`openStream` 在三个时刻检查墓碑（开始时、解析完会话后、注册时持锁），命中就放弃并返回 `stream closed by hub before it was opened`。

### 2.6 重连与退避

```mermaid
stateDiagram-v2
    [*] --> Dial
    Dial --> Serving: 握手成功，发 hello
    Dial --> Backoff: 网络错误 / 非 401 HTTP 错误
    Dial --> TokenRejected: HTTP 401
    Serving --> Backoff: 读超时 75s / 连接断开
    Backoff --> Dial: 等待 jitter(backoff)，backoff×2，上限 30s
    TokenRejected --> Dial: 固定等待 5 分钟
```

- 普通断线：等待 `backoff × (0.8~1.2)`，从 1s 开始翻倍，上限 30s；**一次连接存活超过 30s 则把退避重置为 1s**。
- **401 退避**：Hub 返回 401 说明 token 无效或已吊销，快速重试无意义；直接退出又会被 systemd `Restart=always` 拉起形成循环。因此固定等待 5 分钟再试，并打印中文提示（重新登记机器或换 token）。
- 心跳：Agent 每 20s 发应用层 `ping`；Hub 每 15s 发 WebSocket ping；Agent 75s 收不到任何帧即判定断线。
- 断线时 `closeAllStreams()` 结束所有 attach 进程（只断客户端，不动会话）。

---

## 3. Hub 结构

代码：`cmd/hub`（CLI 与 `serve`）、`internal/hub`。

```mermaid
flowchart TB
    subgraph hub["internal/hub.Hub"]
        SEC["securityHeaders 中间件"]
        MUX["http.ServeMux 路由"]
        AUTH["requireAuth：Cookie → sessionStore；非 GET 校验 Origin"]
        API["api.go / users.go：machines、call、password、agents"]
        TERM["term.go：/ws/term 中继"]
        AWS["agentconn.go：/ws/agent"]
        REG[("machines map[(owner,name)]")]
        CFG["cfg *Config（只读快照，整体替换）"]
        SS["sessionStore（登录会话，内存）"]
        LIM["loginLimiter（按 IP）"]
        AUD["auditLog → audit.jsonl"]
        RL["reloadLoop（每 2s）"]
        GC["gcLoop（每 1 分钟）"]
        STORE["Store：config.json + flock"]
    end
    SEC --> MUX
    MUX --> AUTH --> API
    AUTH --> TERM
    MUX --> AWS
    API --> REG
    TERM --> REG
    AWS --> REG
    API --> STORE
    RL --> STORE
    RL --> CFG
    API --> AUD
    TERM --> AUD
    AWS --> AUD
    AUTH --> SS
    GC --> SS
    GC --> LIM
```

### 3.1 路由

| 路由 | 鉴权 | 处理 |
|---|---|---|
| `GET /ws/agent` | Bearer token | `handleAgentWS` |
| `POST /api/login` | 无（Origin、限速） | `handleLogin` |
| `POST /api/logout`、`GET /api/me`、`GET /api/machines`、`POST /api/password`、`POST /api/agents`、`DELETE /api/agents/{name}`、`POST /api/machines/{name}/call` | Cookie | 各 handler |
| `GET /ws/term`、`GET /ws/watch`、`GET /ws/tail` | Cookie + 必须同源 | 终端中继 / 实时旁观（§14）/ file.tail 流（§16.2） |
| `POST /api/activity`、`GET /api/events`、Web Push `/api/push/*`（§15）、端口转发 `/api/machines/{name}/forward`、`/api/forwards*`（§16.3） | Cookie | 各 handler |
| `/api/admin/*`（用户 / 机器 / 审计 / 活动 / 录像 / 存储，§12） | Cookie + **admin 角色** | 非管理员一律 **404**（与未注册路由一致，不可探测） |
| 其他 `/api/*` | Cookie（先鉴权再 404，匿名者无法枚举路由） | 404 |
| `ANY /fwd/{token}/*path` | **无**（256-bit 随机 token + 短 TTL，§16.3） | 公开临时端口转发反代 |
| `GET /dl/{file}` | 无 | `--dist` 目录第一层普通文件（agent 二进制、`install.sh`/`.ps1`、`VERSION`、`manifest.json`） |
| `/` | 无 | 内嵌 PWA；非 GET/HEAD 返回 405 |

管理面与跨用户控制的鉴权细节见 §12，各接口字段见 [PROTOCOL.md §6–§13](PROTOCOL.md)。

### 3.2 Agent 注册表

- 键是 `machineKey{owner, name}`：**机器名只在用户内唯一**，不同用户可以各有一台 `laptop`。
- `machine{conn, info, sessions, lastSeen}`：`conn == nil` 表示离线；`info` 来自 hello；`sessions` 是最近一次上报（离线时清空）。
- 连接流程（`agentConn.run`）：校验 token → 升级 WebSocket → 10s 内必须收到 `hello` → `attach()` 持锁再核对一次 token 哈希（防止校验与注册之间被吊销）→ 若同一 `(owner,name)` 已有连接，**踢掉旧连接，保留新连接**。
- `/api/machines` 由 `config.json` 里该用户的全部 agent 条目生成，再叠加注册表中的在线状态——所以从未连接过的机器也会显示（`machine: null`）。

### 3.3 pending 请求

`agentConn.call()`：

1. 原子自增生成 `id`，在 `pending[id]` 放一个容量 1 的 channel；
2. 发送 `req`；
3. 等待：收到同 id 的 `resp` / 15s 超时（504）/ 连接关闭（409 machine offline）/ HTTP 请求被取消；
4. `defer` 删除 pending 项。读循环收到 `resp` 时取出 channel 写入（缓冲 1，永不阻塞）。

所有写操作经 `writeMu` 串行化，写超时 10s，写失败触发 `shutdown`。

### 3.4 stream 路由

- 每个 `/ws/term` 连接对应一个 `termStream`，id 为 16 字节随机数的 hex，登记在**对应 agentConn 的 `streams` 表**里。
- Agent 发来的 `term_out` 按 stream id 投递到该 stream 的输出队列（1024 帧缓冲）。**浏览器跟不上时直接断开该终端**（`browser too slow; output overflow`），绝不阻塞 Agent 的读循环，以免拖慢同一台机器上的其他终端和 RPC。
- 每个 stream 有一个 writer goroutine：写二进制帧，每 15s 发 WebSocket ping；结束时先把队列里的输出写完，再发 `{"type":"exit","error":…}` 文本帧并关闭。
- `agentConn.shutdown` 会结束该 Agent 的所有 stream（`machine disconnected: <原因>`）。

### 3.5 配置热加载与吊销

- `reloadLoop` 每 2s 比较 `config.json` 的 mtime + size；变化则重新加载。文件损坏时**保留旧配置**，并记住该文件戳，只记一次日志。
- 网页端的修改（改密码、添加 / 吊销机器）走 `Store.Update` 后立即在内存里 `applyConfig`，不等轮询；CLI 的修改由 `reloadLoop` 在 2s 内生效。`writeMu` 串行化“重新加载”和“网页修改”，保证旧的重新加载不会覆盖新的网页修改。
- `applyConfig(cfg)`：
  - 对注册表里每台机器：若配置中已无该 `(owner,name)`，或 token 哈希变了 → 断开连接并删除注册表项；
  - 对每个登录会话：若用户已被删除，或其密码哈希与登录时记录的不同 → 删除该登录并关闭它打开的所有终端（`logged out`）。网页改密码时，发起修改的那个登录会先采用新哈希，因此保留。

### 3.6 登录会话存储（sessionStore）

- Cookie 值是 32 字节随机数（base64url）；服务端只以其 **SHA-256** 为键保存 `loginSession{user, pwHash, created, lastUsed, streams}`。
- 空闲 12h、绝对 7 天过期；每次通过鉴权的请求刷新 `lastUsed`；`gcLoop` 每分钟清理。
- `streams` 记录该登录打开的终端，登录结束（登出、过期、改密码、删用户）时一并关闭——见 §8.6。
- 纯内存：Hub 重启后所有人需重新登录。

### 3.7 限速

`loginLimiter` 按客户端 IP（见 §8.3 trusted-proxy）：

- 每个 IP 同时最多 2 个进行中的登录尝试（超出 429），防止并发猜测绕过失败计数；
- 1 分钟窗口内失败 10 次 → 锁定 5 分钟（429）；成功登录清零；
- 每次失败固定延迟 1s 再回复；
- `POST /api/password` 校验旧密码与登录共用同一个限速器。

### 3.8 审计

审计现在**同时写两处**：`fleet.db` 的 `audit` 表（读取与管理面查询的权威来源，见 §13）与 `audit.jsonl`（每行一个 JSON 的**冷备份**追加日志，字段见 §9.2）。覆盖：登录成功 / 失败 / 被锁、登出、改密码、添加 / 吊销机器、每次 RPC 调用（含参数，超过 4096 字节截断）、终端打开 / 关闭、Agent 连接 / 断开；M4 系统控制与端口转发也各自记审计（§16）。管理员跨用户操作同时记执行者 `user` 与归属者 `owner`（§12）。
对“不存在的机器”的调用、对别人机器的探测也会记录（`unknown machine`），但对外响应与真正不存在一致。
终端里的按键内容**不**记录。管理员通过 `GET /api/admin/audit` 查询（过滤 + 倒序分页）。

---

## 4. 关键时序

### 4.1 Agent 连接、hello 与 sessions

```mermaid
sequenceDiagram
    autonumber
    participant A as Agent
    participant N as nginx
    participant H as Hub
    A->>N: GET /ws/agent (Authorization: Bearer ccf_…)
    N->>H: 转发 Upgrade
    H->>H: LookupToken：SHA-256 后与全部条目常数时间比较
    alt token 无效
        H-->>A: HTTP 401
        Note over A: 等待 5 分钟后重试
    else token 有效
        H-->>A: 101 Switching Protocols
        A->>H: {"type":"hello","machine":{hostname,os,arch,kinds,…}}
        Note over H: 10s 内必须收到 hello
        H->>H: attach()：再次核对 token 哈希；踢掉同名旧连接
        H->>H: 审计 agent_connect
        loop 每 3s 发现一次
            A->>A: discover（ps / tmux / screen -ls）
            opt 有变化或距上次发送 ≥ 30s
                A->>H: {"type":"sessions","sessions":[…]}
                H->>H: 更新 machines[(owner,name)].sessions
            end
        end
        par 心跳
            H->>A: WebSocket ping（每 15s）
            A->>H: {"type":"ping"}（每 20s）
            H-->>A: {"type":"pong"}
        end
    end
```

### 4.2 RPC 调用

```mermaid
sequenceDiagram
    autonumber
    participant B as 浏览器
    participant H as Hub
    participant A as Agent
    participant T as tmux / screen
    B->>H: POST /api/machines/{name}/call {"method":"session.send","params":{…}}
    H->>H: requireAuth（Cookie、Origin）
    H->>H: 校验 Content-Type、方法白名单 UserMethods、params 为对象
    H->>H: lookupMachine(当前用户, name)
    alt 不存在或属于别人
        H-->>B: 404 unknown machine（审计）
    else 离线
        H-->>B: 409 machine offline（审计）
    else 在线
        H->>A: {"type":"req","id":"17","method":"session.send","params":{…}}
        A->>T: tmux send-keys … / screen -X stuff …
        T-->>A: 退出码
        A->>H: {"type":"resp","id":"17","ok":true,"data":{}}
        H->>H: 审计 call（含 params）
        H-->>B: 200 {"ok":true,"data":{}}
        A->>A: triggerRefresh → 300ms 后重新发现
        A->>H: sessions（若有变化）
    end
    Note over H,A: 15s 内无 resp → 504；期间断线 → 409
```

Agent 端的失败（会话不存在、名字冲突等）以 HTTP 200 + `{"ok":false,"error":"…"}` 返回；HTTP 错误码只用于鉴权、机器不存在、离线、超时。

### 4.3 浏览器打开终端（完整中继）

```mermaid
sequenceDiagram
    autonumber
    participant B as 浏览器 (xterm.js)
    participant H as Hub
    participant A as Agent
    participant P as PTY: tmux attach / screen -x
    B->>H: GET /ws/term?machine=m&session=tmux:x&cols=100&rows=30&readonly=0
    H->>H: requireAuth + Origin 必须存在且同源（否则 403）
    alt 机器不存在 / 离线
        H-->>B: 101，随即文本帧 {"type":"exit","error":"unknown machine|machine offline"}，关闭
    else
        H-->>B: 101 Switching Protocols
        H->>H: 新建 termStream（随机 id），绑定到登录会话，登记到 agentConn.streams
        H->>A: req term.open {stream,session,cols,rows,readonly}
        A->>A: 查墓碑 → AttachCommand → 启动 PTY → 注册 stream
        A->>P: 启动 attach 进程
        A->>H: resp ok
        Note over A: resp 发出后才启动读循环
        H->>H: 审计 term_open
        P-->>A: 整屏重绘
        A->>H: term_out {stream, bytes(base64)}
        H-->>B: 二进制帧
        loop 交互
            B->>H: 二进制帧（按键）
            H->>H: 校验登录仍有效；只读则丢弃
            H->>A: term_in（每帧至多 32 KiB）
            A->>P: 写 PTY
            B->>H: 文本帧 {"type":"resize","cols":…,"rows":…}
            H->>A: term_resize（只读则忽略）
            A->>P: pty.Setsize
            P-->>A: 输出
            A->>H: term_out
            H-->>B: 二进制帧
        end
        alt 浏览器关闭页面
            B--xH: WebSocket 关闭
            H->>A: term_close {stream}
            A->>P: SIGHUP（2s 后 SIGKILL），会话保留
            Note over A: 不发 term_exit
        else 会话结束 / 在终端里 detach
            P-->>A: EOF，进程退出
            A->>H: term_exit {stream, error?}
            H-->>B: 剩余输出 + {"type":"exit","error":…}，关闭
        end
        H->>H: 审计 term_close
    end
```

失败分支：`term.open` 返回错误时，Hub 发 exit 帧（携带 Agent 的错误信息）并关闭；**调用超时时额外补发 `term_close`**，由 Agent 的墓碑机制保证迟到的 attach 不会残留。浏览器拿不到握手失败的 HTTP 状态码，所以除 401/403/400 外的失败都是“握手成功 + exit 帧”。

### 4.4 登录与 Cookie

```mermaid
sequenceDiagram
    autonumber
    participant B as 浏览器
    participant H as Hub
    B->>H: POST /api/login {"username","password"}
    H->>H: Origin 同源（缺省允许）、Content-Type: application/json
    H->>H: limiter.begin(ip)：并发 ≤ 2，否则 429
    H->>H: 若 ip 被锁 → 429（审计 login_locked）
    H->>H: 用户存在？取其 bcrypt 哈希；否则用启动时生成的假哈希
    H->>H: bcrypt.CompareHashAndPassword（总是执行一次）
    alt 失败
        H->>H: limiter.fail(ip)；审计 login_fail
        H->>H: 等待 1s
        H-->>B: 401 "invalid username or password"
    else 成功
        H->>H: 生成 32 字节随机 token；以 SHA-256 为键保存登录会话（记录当前密码哈希）
        H->>H: 再读一次实时配置：期间密码被改 / 用户被删则作废并 401
        H-->>B: 204 + Set-Cookie ccf_session（HttpOnly、SameSite=Strict、HTTPS 下 Secure、Max-Age 7 天）
    end
    B->>H: 之后的 /api/* 与 /ws/term 自动携带 Cookie
    H->>H: SHA-256(cookie) 查表，检查空闲 12h / 绝对 7 天，刷新 lastUsed
```

### 4.5 吊销

```mermaid
sequenceDiagram
    autonumber
    participant U as 用户（网页）或管理员（CLI）
    participant S as config.json（flock）
    participant H as Hub
    participant A as Agent
    participant B as 正在看该机器终端的浏览器
    alt 网页：DELETE /api/agents/{name}
        U->>H: DELETE /api/agents/laptop
        H->>S: Store.Update：删除 (user, laptop)
        H->>H: 立即 applyConfig
    else CLI：cc-fleet-hub agent revoke alice laptop
        U->>S: Store.Update（同一把 flock）
        H->>S: reloadLoop 每 2s 检查 mtime/size
        H->>H: applyConfig
    end
    H->>A: 关闭 WebSocket（"token revoked"）
    H->>B: 每个终端：exit 帧 "machine disconnected: token revoked"
    H->>H: 审计 agent_revoke / agent_disconnect
    A->>A: 断线退避后重连
    A->>H: GET /ws/agent（旧 token）
    H-->>A: 401
    Note over A: 每 5 分钟重试一次，直到换上新 token
```

删除用户（`user del`）会删除其全部机器，效果等同于逐一吊销，并结束其所有登录。修改密码（CLI 或网页）结束该用户所有登录（网页上发起修改的那个登录除外）及这些登录打开的终端。

---

## 5. screen 隐形截屏

代码：`internal/discover/screencap.go`、`internal/discover/vt.go`。用于 screen 会话的**预览**和 **`session.snapshot`**。

### 5.1 为什么不用 hardcopy

- `screen -X hardcopy` 在 screen 4.x（本机 4.09 实测）里对每个宽字符**只写出低字节**：`中`（U+4E2D）写成 `-`。信息在写文件时就丢失了，事后无法还原，中文、emoji、Claude Code 的框线字符全部变成乱码。
- 有些版本还会在用户所有 display 上闪出 “Screen image written …” 提示，打扰正在使用的人。
- 同理，不能用 `screen -Q info` 之类命令查询窗口尺寸：它会在用户终端上弹消息。

### 5.2 原理

```mermaid
sequenceDiagram
    autonumber
    participant D as discover.ScreenCapture
    participant K as 内核（窗口 pty）
    participant P as 临时 PTY
    participant S as screen 服务进程
    D->>K: 对 screen 各窗口进程的 tty 做 TIOCGWINSZ（只读打开，O_NOCTTY）
    K-->>D: cols × rows（各窗口必须一致）
    D->>P: 以完全相同的 cols × rows（有状态行则 rows+1）启动 screen -U -x pid.name
    P->>S: 作为新 display attach
    S-->>P: 整屏重绘（UTF-8 正确）
    D->>D: 读到首字节后 150ms 无新数据即停（最长 1.5s）
    D->>P: SIGHUP（2s 未退出则 SIGKILL）
    Note over S: autodetach 生效：只是少了一个 display，会话不受影响
    D->>K: 再读一次窗口尺寸
    alt 尺寸变了
        D->>D: 该会话加入拒绝名单，以后不再截屏
    else
        D->>D: RenderVT(重绘数据, cols, rows) → 文本
    end
```

为什么不打扰别人：screen 对新 attach 的 display 只重绘**这个** display；其他 display 收不到任何字节（已在用户真实会话上实测）。而因为临时 display 的尺寸与窗口当前尺寸完全一致，screen 不会改窗口大小，窗口里的程序收不到 SIGWINCH。

### 5.3 保护措施

| 风险 | 保护 |
|---|---|
| 会话里多个窗口尺寸不同，任何一个尺寸都会让某个窗口被 resize | 各窗口尺寸不一致时**拒绝截屏**（`ErrCaptureUnsafe`） |
| screenrc 设置了常驻状态行（`caption always`、`hardstatus alwayslastline/alwaysfirstline/lastline/firstline`），状态行占 display 一行 | display 多给一行；screenrc 在进程内只读一次（`$SCREENRC` 或 `~/.screenrc`，以及 `$SYSSCREENRC` 或 `/etc/screenrc`、`/usr/local/etc/screenrc`），后出现的设置覆盖前面的 |
| `autodetach off` 时挂断最后一个 display 会**结束会话** | 此时不对 Detached 会话截屏 |
| 以上判断仍有遗漏 | 截屏后复查窗口尺寸；只要变了，该会话进入**拒绝名单**（进程内有效），以后不再用 attach 截屏 |
| 截屏卡住 | 整体 4s 超时；预览刷新再套 6s 超时 |

尺寸读取：先 `readlink /proc/<pid>/fd/0` 找到窗口 tty，失败则 `ps -o tty= -p <pid>`；以只读、`O_NOCTTY|O_NONBLOCK` 打开后 `TIOCGWINSZ`，不向 tty 写任何东西。

### 5.4 VT 模型

`vt.go` 是一个最小的 VT100/xterm 屏幕模型，只够把 screen 的整屏重绘还原成文字：

- 只记录字符，不记属性；感知宽字符（CJK、全角、emoji 记两格，右半格用占位标记；覆盖半个宽字符时清掉另一半）；组合字符、零宽字符丢弃；
- 支持 CR/LF/BS/TAB、自动换行、光标移动（CUU/CUD/CUF/CUB/CNL/CPL/CHA/VPA/CUP）、擦除（ED/EL/ECH）、插删字符与行（ICH/DCH/IL/DL）、滚动（SU/SD、ESC D/E/M）、滚动区域（DECSTBM）、光标保存恢复、RIS；
- 跳过 OSC/DCS/APC/PM 和字符集指定，忽略私有模式（`CSI ? …`）；
- 输出每行去掉行尾空格，去掉底部空行。

### 5.5 snapshot 的退化

`session.snapshot` 对 screen：只用 `ScreenCapture`（只含可见画面，没有滚动历史）；截屏不安全或失败时**直接返回错误**，不再退回 `hardcopy`（它会在用户 display 上闪提示，且宽字符已损坏）。tmux 则直接用 `capture-pane -p -J -S -N`（可带 `-e` 保留颜色），包含滚动历史。

---

## 6. 预览缓存与 tmux 的坑

### 6.1 预览缓存

- **tmux**：每轮发现对每个会话同步执行一次 `capture-pane -p -t =name:`，取最后一个非空行（去 ANSI，≤ 200 字符）。tmux 的 capture 是纯读操作，代价很低。
- **screen**：截屏需要 attach，代价高且不能阻塞发现循环，所以由全局 `previewCache` 在**后台**刷新：
  - 发现循环读取缓存，过期（20s）且没有进行中的刷新时，启动一个后台刷新；
  - 信号量限制**最多 2 个并发**截屏；
  - 失败时保留旧文本、更新时间戳，过 20s 再试（避免失败会话被反复尝试）；
  - 每轮按 `screen -ls` 结果清理已消失会话的缓存；
  - `--screen-preview=false` 完全关闭 screen 预览（不再 attach 任何 screen 会话）。

### 6.2 名字里的 `.` 和 `:`

- tmux 会把会话名里的 `.` 改写成 `_`，并在 target 语法里把 `:` 和 `.` 当作“会话:窗口.窗格”分隔符。
- 因此新建 / 重命名的名字必须匹配 `^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`（`proto.NameRe`，前端 `util.js` 中有同样的正则）。已有的带点 screen 会话名不受影响，只是不能新建 / 改成这样的名字。
- 所有 tmux 命令用 `-t =<name>`（`=` 前缀表示精确匹配，避免前缀匹配到别的会话），作用于活动窗格时用 `=<name>:`。

### 6.3 末尾的 `;`

`tmux send-keys` 会把以 `;` 结尾的参数当作命令分隔符吞掉（`\;` 也会丢掉反斜杠）。`control.send` 的做法：文本去掉末尾分号后用 `send-keys -l -- <text>` 按字面输入，末尾的每个 `;` 用 `send-keys -H 3b` 以十六进制发送，最后再按命名键和 Enter。

screen 的输入则全部转成原始字节，用 `screen -X stuff` 每 256 字节一段发送（不切断 UTF-8），并对 `\`、`^`、`$` 转义（它们在 screen 的字符串解析里分别表示转义、控制字符、环境变量）。

### 6.4 `attach -f read-only,ignore-size`

tmux 默认把窗口尺寸调整为“所有客户端里最小的那个”。只读观看者如果用手机窄屏 `attach -r`，会把用户电脑上的窗口也缩小。tmux ≥ 3.2 支持 `attach-session -f read-only,ignore-size`：只读且不参与尺寸计算。Agent 启动后执行一次 `tmux -V` 判断版本（`master` 开发版视为支持），支持就把 `-r` 换成 `-f read-only,ignore-size`，否则退回 `-r`。

> 可写终端仍然参与尺寸计算：手机打开可写终端时，tmux 窗口会被缩到手机尺寸，这是 tmux 的固有行为。

### 6.5 其他

- 新建会话：tmux `new-session -d -s <name> -c <cwd> $SHELL -l`；screen `screen -U -dmS <name> $SHELL -l`（工作目录通过进程 cwd 设置，之后最多轮询 2.5s 等它出现在 `screen -ls` 里）。有 `command` 时，用 `send` 把命令打进去再回车，因此命令结束后会话（shell）仍在。
- 重命名后会话 ID 会变（screen 为 `pid.新名字`），所以 `session.rename` 返回完整 `Session`，前端据此更新 URL。
- tmux 的 attach 加 `-u`、screen 加 `-U`，强制 UTF-8（xterm.js 总是 UTF-8）。

---

## 7. 多用户隔离

| 位置 | 实现 |
|---|---|
| 数据模型 | `AgentEntry.Owner`；机器键为 `(owner, name)`；机器名只在用户内唯一 |
| Agent 连接 | token 只属于一个用户；`attach()` 把连接登记到 `(token 的 owner, name)` 下 |
| 机器列表 | `Hub.Machines(user)` 只遍历 `Owner == user` 的条目 |
| RPC 与终端 | `lookupMachine(user, name)` 只在当前用户名下查找；别人的机器与不存在的机器返回**完全相同**的 404 / `unknown machine` exit 帧，不泄露存在性（但会审计） |
| 机器管理 | `POST/DELETE /api/agents` 只作用于当前用户名下 |
| 登录会话 | 每个登录属于一个用户；删用户、改密码只影响该用户的登录 |
| 账号更替 | `accounts.go` 在 `meta` 记住每个用户名对应账号的创建时间；账号消失或换人时把事件、录像改挂到 `<名>#deleted-<ms>`，删除推送订阅 |
| 端口转发 | 预览页以 CSP `sandbox` 与 hub 隔离；转发绑定机器 token、归属者和创建者 |
| 回归测试 | `isolation_test.go` 遍历全部路由；新增路由未登记隔离方式时测试失败 |
| 审计 | 每条记录带 `user`（操作者），Agent 事件额外带 `owner` |
| 前端 | 换账号登录时解除推送并整页刷新，其他标签页经 `storage` 事件同步刷新；每个请求带页面所属账号，不一致时 hub 返回 409；登录页只记住用户名，不记密码 |
| 操作系统层面 | Agent 以安装它的系统用户身份运行，只能看到、操作该系统用户的 tmux/screen；不同系统用户各装各的 Agent、各用各的 token |

---

## 8. 安全架构

### 8.1 响应头

`securityHeaders` 中间件给所有响应加：

| 头 | 值 / 作用 |
|---|---|
| `Content-Security-Policy` | `default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self' data:; connect-src 'self' <ws>; worker-src 'self'; manifest-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'` |
| `connect-src` 的 `<ws>` | HTTPS 访问时只加 `wss://<host>`；HTTP 访问时加 `ws://<host> wss://<host>`。显式列出是因为旧版 Safari 不把 `'self'` 视为覆盖 WebSocket；Host 含空格、引号、分号、逗号时不加 |
| `Strict-Transport-Security` | `max-age=31536000`，仅 HTTPS |
| `X-Frame-Options` | `DENY` |
| `X-Content-Type-Options` | `nosniff` |
| `Referrer-Policy` | `no-referrer` |
| `Cross-Origin-Opener-Policy` | `same-origin` |
| `Permissions-Policy` | `camera=(), microphone=(), geolocation=()` |
| `Cache-Control` | `/api/*` 为 `no-store` |

`script-src 'self'` 不含 `'unsafe-inline'`：前端不能有任何内联脚本或内联事件属性（见 [DEVELOPMENT.md](DEVELOPMENT.md#8-前端约束)）。

### 8.2 Origin 校验（CSRF / CSWSH）

- Cookie 设置 `SameSite=Strict`，这是第一道防线。
- `requireAuth`：非 GET/HEAD 请求若带 `Origin`，其 host 必须等于请求的 `Host`，否则 403；不带 `Origin` 的允许（非浏览器客户端）。
- `/api/login` 同样校验。
- `/ws/term`：**`Origin` 必须存在且同源**（浏览器发起 WebSocket 总会带 Origin；跨站 WebSocket 劫持靠这一条挡住）。
- `/ws/agent` 不校验 Origin：它用 `Authorization` 头鉴权，浏览器无法在 WebSocket 请求上设置该头。
- 所有 POST 要求 `Content-Type: application/json`（415），这也阻止了无需预检的跨站表单提交。

### 8.3 trusted-proxy

- 默认**不信任**任何转发头：客户端 IP 就是 TCP 对端，`X-Forwarded-*` 一律忽略（它们可以被客户端伪造）。
- `--trusted-proxy CIDR`（可重复、可逗号分隔，裸 IP 视为单主机）：只有 TCP 对端在这些网段内时，才：
  - 从 `X-Forwarded-For` **从右往左**取第一个不是可信代理的地址作为客户端 IP（用于限速和审计）；链格式错误则停止并回退；
  - 采信 `X-Forwarded-Proto`（取最后一个值）判断 HTTPS，决定 Cookie 的 `Secure`、HSTS 和 CSP 的 `connect-src`。
- 生产环境为 `--trusted-proxy 127.0.0.1/32`，nginx 用 `$proxy_add_x_forwarded_for` 追加地址。不配置时，所有经代理的用户共享同一个限速桶。

### 8.4 token 哈希

- Agent token：`ccf_` + base64url(32 字节随机数)，只在生成时显示一次；`config.json` 只存其 SHA-256（hex）。
- 校验 `LookupToken`：对**所有**条目做常数时间比较，不提前返回；不以 `ccf_` 开头的 token 也照样跑完整个循环。
- 登录 Cookie 同理，服务端内存里只有其 SHA-256。

### 8.5 bcrypt 与防用户名枚举

- 密码 bcrypt（cost 12），长度至少 10 个字符、至多 72 字节（bcrypt 上限）。
- Hub 启动时为一个随机密码生成**假哈希**。用户不存在或密码为空时，拿请求的密码与假哈希比较——无论哪种失败都恰好执行一次 bcrypt，响应时间一致。
- 所有失败返回同一条消息 `invalid username or password`，都延迟 1s，都计入 IP 限速。
- 未知的 `/api/*` 路由先鉴权再 404，匿名者无法探测有哪些接口；对他人机器的访问与不存在的机器响应一致。

### 8.6 终端随登录失效

每个 `/ws/term` 在建立时通过 `sessionStore.track` 绑定到发起它的登录：

- 登出、空闲或绝对过期、改密码、删除用户 → 该登录的所有终端收到 `exit: logged out` 并关闭；
- 终端里每收到一帧浏览器输入都会重新验证登录（同时算作活跃，刷新空闲计时）；
- 因此“退出登录”或“改密码”能立即切断已经打开的实时终端，而不是要等 WebSocket 自然断开。

### 8.7 其他

- `/dl/{file}`：只提供 `--dist` 目录第一层的普通文件；拒绝以 `.` 开头的名字、路径分隔符、NUL，解析符号链接后必须仍在该目录内。
- 请求体上限：登录 / 改密码 / 添加机器 4 KiB，RPC 调用 1 MiB；Agent WebSocket 单帧 32 MiB（带 ANSI 的长快照可能很大），浏览器 WebSocket 单帧 4 MiB（xterm 把一次粘贴作为一帧发送），转发给 Agent 时切成 32 KiB 的 `term_in`。
- HTTP 服务器：`ReadHeaderTimeout 10s`、`IdleTimeout 120s`、`MaxHeaderBytes 64 KiB`。
- 数据目录 0700，`config.json`、`audit.jsonl`、锁文件 0600。
- Agent 不需要 root；安装脚本以 root 运行时会给出警告。

---

## 9. 存储

存储分两层：**`config.json`**（用户、角色、机器 token 哈希——身份与配置，热加载 + flock，本节）与 **`fleet.db`**（SQLite：审计、活动、录像索引、事件、推送订阅——运营数据，见 §13）。
录像字节本身在 `recordings/` 目录（§14）。下面 §9.1/§9.2 描述 `config.json` 与 `audit.jsonl` 冷备份的格式。

### 9.1 config.json

位置：`<data>/config.json`（默认 `~/.local/share/cc-fleet-hub/`，生产为 `/var/lib/cc-fleet-hub/`）。结构（哈希为示意）：

```json
{
  "users": [
    {
      "name": "alice",
      "password_hash": "$2a$12$<bcrypt 哈希>",
      "role": "admin",
      "disabled": false,
      "created": 1765200000,
      "password_changed": 1765200000
    }
  ],
  "agents": [
    {
      "owner": "alice",
      "name": "laptop",
      "token_sha256": "<64 位 hex>",
      "record_disabled": false,
      "created": 1765200000
    }
  ]
}
```

- `password_hash` 为空、或 `disabled:true` 都会让该用户登录失败（`disabled` 的表现与密码错误一致）。
- `role`：`admin` | `user`（空按 `user` 处理）；管理员能访问 `/api/admin/*`（§12）。`record_disabled:true` 表示该机器被管理员单独关闭录制（§14）。
- 用户按名字排序，agent 按 `(owner, name)` 排序。
- **写入**：`Store.Update(fn)` 持进程内互斥锁 + `<data>/.config.lock` 上的 `flock` 排他锁 → 从磁盘**重新读取** → 应用修改 → 写临时文件（0600）→ `fsync` → `rename` 原子替换。CLI 和运行中的 Hub 用同一把文件锁，互不丢失对方的修改。非 Unix 平台 `flock` 为空操作，只有进程内互斥。
- **读取**：Hub 内存里的 `*Config` 从不原地修改，变化时整体替换，读取方拿到的总是一致的快照。
- **旧版迁移**：早期单用户格式（顶层 `password_hash`、agent 无 `owner`）加载时自动迁移到用户 `admin`，并在锁内写回新格式；新增 `role`/`disabled`/`record_disabled` 字段对旧文件以零值兼容。

### 9.2 audit.jsonl

现在是 `fleet.db` 的 `audit` 表之外的**冷备份**（每条审计同时写两处，读取以 DB 为准，见 §13）。追加写、0600、每行一个 JSON：

| 字段 | 说明 |
|---|---|
| `time` | UTC，RFC 3339（纳秒） |
| `event` | `login_ok`、`login_fail`、`login_locked`、`logout`、`password_change`、`agent_add`、`agent_revoke`、`call`、`term_open`、`term_close`、`agent_connect`、`agent_disconnect`，以及管理面 / 系统控制 / 端口转发相关事件（如 `forward_open`/`forward_close`/`forward_request`） |
| `user` | 操作者（登录名；Agent 事件为所有者；`login_fail` 为尝试的用户名，截断到 64 字符） |
| `owner` | Agent 所有者（Agent 事件） |
| `ip` | 客户端 IP（见 §8.3） |
| `machine`、`session`、`stream` | 目标 |
| `method`、`params` | RPC 方法与参数（参数超过 4096 字节或不是合法 JSON 时截断为字符串） |
| `ok`、`error`、`detail` | 结果 |

注意：`session.send` 的 `params` 含用户输入的文字，会原样进入审计日志。审计日志没有内置轮转。

---

## 10. 前端架构

代码：`web/static/`，由 `web/embed.go` 以 `//go:embed all:static` 打包进 Hub。

### 10.1 无构建 ES module

- `index.html` 以普通 `<script defer>` 加载 `vendor/xterm.js`、`vendor/addon-fit.js`（暴露 `window.Terminal`、`window.FitAddon`），再以 `<script type="module">` 加载 `js/app.js`。没有打包器、没有 npm 依赖，改完刷新即生效。
- 模块划分：

| 文件 | 职责 |
|---|---|
| `app.js` | 入口：`/api/me` 检查登录、hash 路由、注册 service worker |
| `api.js` | `fetch` 封装（相对路径，支持挂在子路径下）、401 统一处理、HTTP 错误码转中文、`call()` RPC 封装、机器列表缓存 |
| `login.js` | 登录页 |
| `overview.js` | 总览：按机器分组的会话卡片，每 3s 轮询（页面隐藏时暂停） |
| `create.js` | 新建会话对话框（模板：Claude / Codex / Shell） |
| `session.js` | 会话页：xterm 终端、快捷键栏、输入框、快照模式、菜单（重命名、只读切换、快照、字号、结束会话） |
| `keys.js` | 快捷键定义、Ctrl 粘滞键、把原始终端输入转换为 `session.send` 的 `text` / `keys` |
| `machines.js` | 机器管理：列表（5s 轮询）、添加（一次性显示 token 与安装命令）、吊销 |
| `user.js` | 用户菜单、修改密码、登出 |
| `util.js` | DOM 辅助、对话框、toast、名字正则（与 proto 保持一致）、`localStorage`（`ccf.` 前缀） |

### 10.2 hash 路由

| hash | 页面 |
|---|---|
| `#/login` | 登录 |
| `#/`（或空） | 总览 |
| `#/m/<machine>/s/<sessionId>` | 会话页（两段都 URL 编码） |
| `#/machines`、`#/machines?add` | 机器管理（`?add` 打开添加对话框） |

未登录访问其他页面时，目标 hash 存入 `sessionStorage`，登录后跳回。切换路由时调用上一个页面返回的 cleanup（关闭 WebSocket、定时器）。

### 10.3 终端与快照降级

```mermaid
stateDiagram-v2
    [*] --> Connecting
    Connecting --> Live: 收到第一帧输出
    Connecting --> Snapshot: 10s 无输出 / 握手失败 / 收到 exit 且无输出
    Live --> Down: WebSocket 关闭
    Down --> Connecting: 点“重连”或页面重新可见（非 exit 关闭时自动）
    Down --> Snapshot: 点“快照模式”
    Snapshot --> Connecting: 点“重试实时终端”
    Snapshot --> Down: 连续 5 次快照失败
```

- **实时模式**：`/ws/term` 二进制帧直接写入 xterm；键盘输入 UTF-8 编码后作为二进制帧发送；容器尺寸变化时 `fit` 并发 resize 文本帧；输入框里的文字用 `term.paste`（尊重 bracketed paste），其后**同步**紧跟一个回车帧提交（WebSocket 有序，回车必在粘贴内容之后到达，无竞态）。
- **快照模式**：每 2s 调 `session.snapshot`（200 行、带 ANSI），内容变化才重绘；输入经 `keys.toSendOps` 转为 `session.send` 的 `text` / `keys` 串行发送，没有对应命名键的序列会提示“不支持”。
- **只读**：以 `readonly=1` 重连，禁用输入框和 xterm 输入；Hub 与 Agent 两层都会丢弃输入和 resize。
- **手机适配**：用 `visualViewport` 跟随软键盘调整页面高度；快捷键按钮 `mousedown` 时阻止默认行为以保留焦点和软键盘；Ctrl 粘滞键兼容输入法（`beforeinput` + `input` 兜底）；字号可调并持久化。

### 10.4 Service Worker

`sw.js`：静态资源**网络优先**，失败回退缓存（离线时也能打开外壳）；从不拦截 `api/` 和 `ws/`；缓存名 `ccf-static-v2`，激活时删除旧缓存。仅在安全上下文（HTTPS 或 localhost）注册。

---

## 11. 扩展点

| 扩展点 | 位置 | 用法 |
|---|---|---|
| `agent.Backend` 接口 | `internal/agent/backend.go`；按 GOOS 分 `backend_unix.go`（tmux/screen）/ `backend_windows.go`（ConPTY，§17），入口 `agent.PlatformBackend` | 替换机器侧会话实现，或在测试中注入假实现 |
| 会话 RPC 方法 | `proto` 常量 + `proto.UserMethods` 白名单 + `agent.conn.call` 分发 | 新增方法的完整步骤见 [DEVELOPMENT.md](DEVELOPMENT.md#7-新增-rpc-方法的步骤) |
| **rpcm4 注册表** | `internal/rpcm4`：`Register/Lookup` + `Env`（`Context`/`OpenStream`/`TriggerRefresh`）+ `Stream` | M4 功能包（`sys`/`fileops`/`fwd`/`rustdesk`）在各自 `init()` 里 `rpcm4.Register` 处理器，由 `agent/m4.go` 用空导入装载并经 `callM4` 分发——**解耦 agent 包与功能包**（避免循环依赖），见 §16 |
| 消息类型 | `proto.Type*` | Agent 和 Hub 对未知类型都只记日志、不断线，便于渐进升级 |
| `hub.Options` | `internal/hub/hub.go` | 超时、限速、会话有效期、静态 FS、`--dist`、可信代理、`Record`/`Push`/`RecordingRetention`/`EventRetention`/`LowSpaceBytes` 等均可注入 |
| `discover.Options` | `internal/discover/discover.go` | 关闭全部预览或只关闭 screen 预览 |
| `Machine.Kinds` / `Proto` | hello | 前端据 `kinds` 决定新建对话框可选的会话类型；`proto` 版本号为将来的协议协商预留 |
| 静态前端 | `web/static` | 新页面只需新增一个 ES module 并在 `app.js` 注册路由 |
| Agent 更新信任锚 | `agent.UpdatePublicKey`（`-ldflags -X`） | 编译进 agent 的 Ed25519 发布公钥，空=禁用自动更新，见 §18 |

---

## 12. 管理员、角色与跨用户隔离

路线图 M1→M6 已全部上线。§12–§19 是 M1 之后新增的子系统。接口字段以 [PROTOCOL.md §6–§13](PROTOCOL.md) 为准。

### 12.1 角色模型

- 用户有 `role`（`admin` | `user`，空按 `user`）与 `disabled`（禁用后登录像密码错误一样失败），存 `config.json`（§9.1）。`GET /api/me` 返回 `{username, role}`。
- 管理员才能访问 `/api/admin/*`；**非管理员访问任何 `/api/admin/*` 一律 404**——与未注册路由完全一致，管理面不可探测。所有写操作仍要求同源 + `application/json`，每条写审计（带执行者 `user`）。
- 管理面（`internal/hub/admin.go`）覆盖：
  - 用户：列表、新建（`random:true` 返回一次性密码）、改角色 / 停用启用 / 重置密码、删除（**不能删最后一个管理员**，409；删用户会连带吊销其机器、关闭其登录与终端）；
  - 机器：全量列表（带 `owner` 与有效录制开关）、为某用户加 / 删机器、`POST .../{owner}/{name}/record` 开关该机器录制（立即下发 `record.config`，§14）；
  - 审计 / 活动 / 录像 / 存储查询（见 §13、§14）。

### 12.2 跨用户控制与隔离

- 普通用户只能看 / 操作自己名下的机器（§7 多用户隔离不变）。管理员可**代操作他人机器**：
  - `GET /api/machines?all=1` 返回带 `owner` 的全部机器（仅管理员）；
  - `POST /api/machines/{name}/call`、`GET /ws/term`、`/ws/tail`、`/api/.../forward` 接受可选 `owner=` 指向别人用户的机器——**仅管理员**，普通用户带 `owner` 一律 404。
- 这类跨用户操作**审计同时记 `user`（执行者）和 `owner`（归属者）**，录制也归到被操作机器的 owner 名下。
- **用户活动上报**：登录态浏览器切路由时 `POST /api/activity`（批量、节流 ≥2s 合并），hub 盖 `user/ip/time` 入 `activity` 表，供管理员审查谁在看什么。

---

## 13. SQLite 存储模型（fleet.db）

代码：`internal/hub/store.go`（建表与迁移）、`events.go`/`recording.go`/`push.go`/`storage.go`（各表读写）。

- 驱动 **`modernc.org/sqlite`**（纯 Go，无 CGO，便于 `CGO_ENABLED=0` 交叉编译）；DSN 开 `journal_mode(WAL)`、`busy_timeout(5000)`、`foreign_keys(1)`；`SetMaxOpenConns(1)` 串行化单写者，避免 WAL 下 “database is locked”。`fleet.db` 与 `-wal`/`-shm` 伴生文件均 0600。
- 分工：**身份与配置**（用户、角色、机器 token 哈希）仍在 `config.json`（§9）；**运营数据**（append 为主）在 `fleet.db`。

| 表 | 列（要点） | 用途 |
|---|---|---|
| `meta` | `key` PK, `value` | VAPID 密钥对、`audit_imported` 迁移标记等 |
| `audit` | `id`, `ts`(ms), `time`, `event`, `user/owner/ip/machine/method/session`, `ok`, `error/detail` | 审计（读取权威来源；`audit.jsonl` 仅冷备份）；`idx_audit_ts` |
| `activity` | `id`, `ts`, `time`, `user`, `ip`, `route`, `target` | 用户页面浏览（§12.2） |
| `recordings` | `id`, `owner/machine/session`, `name`, `start`, `end`, `bytes`, `cols/rows`, `path` | 录像段索引（§14）；`idx_rec(owner,machine,session,start)` |
| `rec_fts` | FTS5：`body`, `rec_id`(UNINDEXED), `ts`(UNINDEXED) | 去 ANSI 文本全文检索 |
| `events` | `id`, `ts`, `time`, `owner/machine/session`, `name`, `agent`, `type`, `notif/status/title/message/tool/command`, **`evid`** | Claude/Codex 活动事件（§15）；`idx_events(owner,machine,session,ts)` |
| `push_subs` | `id`, `user`, `endpoint` UNIQUE, `p256dh`, `auth`, `created` | Web Push 订阅（§15） |

- **迁移写法**（§详见 [DEVELOPMENT.md](DEVELOPMENT.md#131-sqlite-迁移写法)）：建表用 `CREATE TABLE IF NOT EXISTS`；SQLite 的 `ALTER TABLE ADD COLUMN` 非幂等，所以给 `events.evid` 的 ADD COLUMN 加 `pragma_table_info` 守卫（`hasColumn`）；去重用**部分唯一索引** `idx_events_dedup ON events(owner,machine,evid) WHERE evid <> ''`，让没有 id 的旧事件不参与去重（§15.3）。
- **audit.jsonl 导入**：`importAuditJSONL` 在首次启动（`meta.audit_imported` 未置位时）把历史 `audit.jsonl` 整体导入 `audit` 表，之后每条审计仍同时追加 `audit.jsonl` 作为冷备份。
- **保留期**：`--recording-retention DAYS`（默认 `0` 永久）删旧录像段及其文件与 FTS 行；`--event-retention DAYS`（默认 90）在保留 tick 删旧 `events`。`--low-space-gb N`（默认 20）决定 `StorageInfo.LowSpace`。

---

## 14. 全量录制

代码：机器侧 `internal/record`（`record.go`/`tmux.go`/`screen.go`/`spool.go`/`direct.go`）+ `internal/agent/recording.go`；hub 侧 `internal/hub/recording.go`。协议见 [PROTOCOL.md §7](PROTOCOL.md)。

### 14.1 开关与范围

- **有效开关** = 全局 `--record`（默认开）**且**该机器未被管理员单独关闭（`AgentEntry.RecordDisabled`）。hub 用 `record.config`（RPC，hub→agent）下发；管理员切换 `POST /api/admin/machines/{owner}/{name}/record` 后立即重发。
- 开启时 Agent 录下**每个** tmux/screen 会话的全部输出（含用户在机器本地直接产生的输出）。网页终端的输入、快速回复、新建命令由 **hub 侧补记**为 `dir:"i"` 事件。
  > 限制：用户**在本机直接敲入**已有会话的键盘输入无法被捕获（tmux/screen 不向被动客户端暴露本地键入）；平台新建会话可用 `cc-fleet-agent rec` PTY 代理补录本机键入，但会重复录输出并改变进程树，故默认不启用，`rec` 子命令保留备用（`internal/record/direct.go`）。

### 14.2 机器侧采集（对用户零可见）

- **tmux**：每个会话挂一个只读**控制模式**客户端 `tmux -C attach -r [-f read-only,ignore-size] -t =<name>`，解析 `%output %<pane> <data>` 行；只读 stdin 从不写入，不改窗口尺寸。发现逻辑按 `client_flags` 含 `control-mode` 把它排除在 `Attached` 判断外。
- **screen**：常驻一个**隐形 display**（复用 §5 的隐形截屏技术）读实时输出；跟踪窗口尺寸，使录制 display 始终不小于其他 display，避免把用户窗口“钉”小。`screen -X log on` 会在用户屏幕闪提示，**不用**。无法安全观察的会话跳过并记日志，绝不打扰。
- 每个 `RecEvent` 带 `cols/rows`（起始查一次、screen 随窗口变化更新），hub 据此写 asciicast 头，回放宽度正确。

### 14.3 spool 续传

- `internal/record/spool.go`：**可靠、有界、FIFO** 的磁盘缓冲（换行分隔 JSON）。录制器 `Append`；agent 的 `recSendLoop` `Batch`（≤ 64 KiB，至多每秒一次）发 `rec` 帧，发成功才 `Commit` 丢弃。**发送前不丢**：hub 断线重连从队头续传，进程重启后未发送的 backlog 重发。
- 队头用**字节偏移（head）**记在旁车文件里，`Commit` 为 O(1)（推进偏移），已提交前缀由偶发 compaction 物理回收——避免大 backlog 的 O(n²) 重写。spool 有上限（默认 64 MiB），超限丢最旧并计数。
- 本地 spool 目录默认 `~/.local/state/cc-fleet/rec-spool`（遵循 `XDG_STATE_HOME`）。

### 14.4 hub 存储、回放与旁观

- hub 收 `rec` 帧按会话打开一个 **asciicast v2** 段文件 `recordings/<owner>/<machine>/<session>/<起始时间>.cast.gz`（gzip），按天 / 大小（默认 8 MiB）切分；元信息入 `recordings` 表，去 ANSI 文本入 `rec_fts`。
- 管理面：`GET /api/admin/recordings` 列段（可过滤），`GET /api/admin/recordings/{id}/cast` 取该段 asciicast（可直接 xterm/asciinema 回放，`?q=` 返回命中时间点，全文搜索走 `rec_fts`）。
- **实时旁观** `GET /ws/watch?owner=&machine=&session=`（仅管理员）：hub 把该会话正在录制的输出以二进制帧转发给浏览器，**只读**，结束发 `{"type":"exit"}`；慢旁观者队列溢出即丢（`watchBuffer`），不拖慢录制。

### 14.5 录制数据流

```mermaid
sequenceDiagram
    autonumber
    participant S as 会话 (tmux/screen)
    participant R as 录制观察者<br/>(tmux -C -r / 隐形 display)
    participant SP as Agent spool (磁盘)
    participant A as Agent recSendLoop
    participant H as Hub recording.go
    participant DB as fleet.db + recordings/
    participant W as 旁观浏览器 (/ws/watch)
    S-->>R: 输出字节（只读，不改尺寸）
    R->>SP: Append RecEvent（o/i, cols/rows）
    loop 连接可用
        A->>SP: Batch（≤64 KiB）
        A->>H: rec 帧 (RecBatch)
        A->>SP: Commit（发成功才丢）
        H->>DB: 追加 .cast.gz + 更新 recordings 行 + rec_fts
        H-->>W: 二进制帧（正在旁观时）
    end
    Note over SP,A: 断线：不 Commit，重连从队头续传；进程重启后 backlog 重发
```

---

## 15. 事件与推送链路

代码：机器侧 `internal/events`（事件口 + hook 安装）+ `internal/agent/eventsend.go`/`eventspool.go`；hub 侧 `internal/hub/events.go`/`push.go`。协议见 [PROTOCOL.md §8–§10、§13.1](PROTOCOL.md)。

### 15.1 本机事件口 → hub

- Agent 监听 **`127.0.0.1` 的随机端口**（`--event-addr` 可固定），地址和密钥写在仅本系统用户可读的文件里，hook 凭它上报（见 PROTOCOL §8）。Claude/Codex 的 hook/notify 以 `cc-fleet-agent hook <event>` / `codex-notify` 进程把事件 POST 到这个口。
- `cc-fleet-agent hooks install` **幂等**写入 `~/.claude/settings.json`（**追加**已有 hook，不覆盖）与 `~/.codex/config.toml` 的 `notify`（保留原有 `[hooks]`），写前备份。hook 读 stdin JSON + 自身 `$TMUX_PANE`/`$STY` 关联 fleet 会话。
  > 约束：`SessionStart`/`UserPromptSubmit` 的 hook **绝不向 stdout 输出**（否则被 Claude 当上下文注入），一律 exit 0、日志走 stderr。
- Agent 据事件推导**会话状态机**（`running` / `waiting_input` / `waiting_approval` / `ended`），盖到对应 `Session.status` 上随 `sessions` 帧下发（状态变更尽快去抖重发一次 `sessions`，近实时）；事件本身另走 `event` 帧上报 hub，入 `events` 表，供事件页与推送。

### 15.2 Web Push（VAPID）

- hub 首次启动生成 VAPID 密钥对存 `meta`；浏览器 `GET /api/push/vapid` 取公钥后 `POST /api/push/subscribe`（订阅按用户存 `push_subs`）。
- 推送触发：`PermissionRequest`/`permission_prompt`、`idle_prompt`、`session_end`（与 Claude 自身通知意图一致；普通 `Stop` 不推）。节流键含 owner+machine+session+kind；`PermissionRequest` 与随后约 6s 的 `permission_prompt` 归一到 `approval` 键 10s 内合并。
- 载荷含深链 `#/m/<machine>/s/<session>`（path 转义），点击直达对应会话；失败（410/404）订阅自动清除。
- **SSRF 防护**：订阅时校验 endpoint 必须 https 且解析出的所有 IP 均为公网（拒回环 / 内网 / 链路本地）；仅开发用隐藏开关 `--push-allow-private-endpoints` 放行回环。

### 15.3 离线事件补报（至少一次 + 去重）

M3 的事件曾即发即弃，断线 / 离线会丢。M6 改为**至少一次投递 + hub 按 id 去重**：

```mermaid
sequenceDiagram
    autonumber
    participant HK as Claude/Codex hook
    participant EP as Agent 事件口
    participant ES as Agent 事件 spool (磁盘)
    participant H as Hub
    participant DB as fleet.db events
    HK->>EP: POST /event
    EP->>ES: 落盘（分配 128-bit 唯一 id）
    loop 连接可用
        ES->>H: event 帧（按顺序发未确认事件）
        H->>DB: insertEvent：ON CONFLICT(owner,machine,evid) DO NOTHING
        H-->>ES: event_ack (Msg.ID = 事件 id)
        ES->>ES: 推进游标、适时截断
    end
    Note over ES,H: 重连从最后 ack 之后重发；重复行被部分唯一索引挡下，不产生重复
```

- 每个事件先落盘再发，**掉电不丢**；hub 对每个成功入库**或已存在**的事件都回 `event_ack`，使 agent 能推进游标。id 为空的旧事件不参与去重（兼容）。spool 有上限，超限丢最旧并记日志。

---

## 16. 系统控制（M4）与 rpcm4 扩展点

代码：`internal/rpcm4`（注册表）、`internal/sys`（进程 / 服务 / 指标）、`internal/fileops`（文件 / tail / git）、`internal/fwd`（端口转发反代）、`internal/agent/m4.go`（装载与分发）。协议见 [PROTOCOL.md §11](PROTOCOL.md)。

### 16.1 rpcm4 注册表

- 功能包各在 `init()` 里 `rpcm4.Register(proto.Method…, handler)`；`agent/m4.go` 用**空导入** `_ "ccfleet/internal/sys"` 等触发注册，`callM4` 查 `rpcm4.Lookup` 并用 `m4env` 执行。**agent 包不依赖功能包、功能包不依赖 agent 包**，避免循环依赖。
- `Env` 给 handler 提供 `Context()`、`OpenStream(id)`（agent→hub 字节流，`stream_data`/`stream_close`）、`TriggerRefresh()`。流式方法（`file.tail`）起 goroutine 写 `Stream`，hub 关闭流时其 `Context` 被取消。
- 这些方法均已登记进 `proto.UserMethods`（用户操作自己机器，管理员带 `owner` 操作他人）；唯独 `fwd.http` **不在**白名单，只由 hub 的 `/fwd/` 反代内部调用。全部纳入审计。

### 16.2 方法与流

- 一次性：`sys.info`（指标）、`proc.list`/`proc.kill`、`svc.list`/`svc.action`、`file.list`/`read`/`write`/`mkdir`/`delete`/`move`、`git.status`。
- 流式 `file.tail` → `GET /ws/tail?machine=&owner=&path=&lines=&follow=1`：hub 生成 stream id，向 agent 发 `file.tail`，把回来的 `stream_data` 转发给浏览器；浏览器断开即向 agent 发 `stream_close`。
- M4 操作不归属某会话，**不进录制索引**，可追溯性由审计保证（写类操作记参数，如 `file.write` 路径、`proc.kill` 的 pid/signal）。

### 16.3 端口转发预览

- `POST /api/machines/{name}/forward {port,ttl?}` 建临时预览，返回 `ForwardView{token,url,...}`（ttl 默认 1h、上限 24h）；`GET /api/forwards`、`DELETE /api/forwards/{token}` 管理。转发表在 hub **内存**（重启即失效，符合“临时”语义）。
- `ANY /fwd/{token}/*path` 是**公开**反代（无需登录）：hub 校验 token 有效未过期，经 `fwd.http` 发给 agent（agent dial `127.0.0.1:port`），缓冲返回。请求 / 响应体上限 10 MiB，每次请求审计 `forward_request`。v1 只代理 HTTP（不升级 WebSocket）。安全仅凭不可猜 token + 短 TTL + 可吊销 + 审计。

---

## 17. 跨平台 Agent：Windows ConPTY 与 build-tag 拆分

代码：`internal/agent/backend_{unix,windows}.go`、`conpty_windows.go`、`winsession_windows.go`、`term_{unix,windows}.go`、`kill_{unix,windows}.go`（在 `internal/sys`）、`internal/discover/screencap_windows.go`、`internal/sys/collect_windows.go`。协议见 [PROTOCOL.md §12.2](PROTOCOL.md)。

- **Backend 选择按 GOOS 分文件**，入口 `agent.PlatformBackend(discover.Options)`：Linux/macOS → tmux/screen 的 `LocalBackend`；Windows → ConPTY 托管会话后端。
- **Windows**：无 tmux/screen，agent 用 ConPTY（`CreatePseudoConsole`）**自管托管会话**——create/list/kill/rename/snapshot/term 都由 agent 进程内持有 PTY 并转发（ConPTY 不能重新 attach，所以不返回 attach argv，而是直接读写 `in`/`out` 管道）；`subscribe` 支持多观众看同一会话的终端流。随 Windows 服务（`golang.org/x/sys/windows/svc`，自动重启）与 `install.ps1`。
- **build tag 隔离**：POSIX 信号 / PTY / 采集器都按 `//go:build unix` / `windows` 拆分（`backend_`/`term_`/`kill_`/`collect_`/`screencap_`），使 `internal/sys` 等在 windows 可编译；proc.kill 用 Windows 终止语义。
- **macOS** 复用 Unix 后端（screen 隐形 display + sysctl/ps 采集），darwin 交叉编译通过。客户端（iPad/iPhone/Android 浏览器/PWA）属前端范畴，不涉及 agent。

---

## 18. Agent 自动更新

代码：hub 侧 `internal/hub/update.go`，agent 侧 `internal/agent/update.go`（+ `update_{unix,windows}.go`）、签名工具 `cmd/ccf-sign`。协议见 [PROTOCOL.md §12.1](PROTOCOL.md)。

### 18.1 时序

```mermaid
sequenceDiagram
    autonumber
    participant A as Agent
    participant H as Hub
    participant DL as /dl/ (公开)
    A->>H: hello（agent_version / os / arch）
    H->>H: 读 --dist/VERSION（按文件戳缓存）
    alt agent_version ≠ 发布版本
        H->>A: update 帧 UpdateNotice{version, manifest_url=/dl/manifest.json}
        A->>DL: GET /dl/manifest.json
        DL-->>A: ReleaseManifest{version, artifacts{"<os>/<arch>":{file,sha256}}, sig}
        A->>A: 用编译进二进制的 UpdatePublicKey 验签（对 sig="" 的规范 JSON）
        alt 验签通过且 version 不同
            A->>DL: GET /dl/<file>（本平台 artifact）
            A->>A: 校验 SHA-256 → 同目录临时文件 + rename 原子替换自身
            A->>A: exit，由 service 管理器在新二进制上重启
        else 公钥空/验签失败/sha256 不符/缺本平台 artifact
            A->>A: 放弃更新、记日志，继续以当前版本运行
        end
    end
```

### 18.2 信任模型与兜底

- **信任锚**是“编译进 agent 的发布公钥” `agent.UpdatePublicKey`（`-ldflags -X`，空=禁用）。WS 已由 token+TLS 鉴权，签名额外保证**公开下载路径 `/dl/` 未被篡改**——即使 hub/CDN 被攻破也无法推送未签名 / 伪造二进制。
- 版本收敛以“与 dist 版本字符串不同”触发（无需 semver 排序）；同一失败版本在 `updateThrottle`（10 分钟）内不重试，坏发布不会把 agent 卷进下载 / 验签循环。
- **fail-safe**：公钥空、验签失败、SHA-256 不符、下载失败、manifest 缺本平台 artifact → 一律放弃，绝不应用未经验证的二进制。
- **签名工具** `cmd/ccf-sign`：`-gen` 扫描 dist 里的 `cc-fleet-agent-<os>-<arch>` 产出 manifest（键 `"<os>/<arch>"`、SHA-256），`-key` 用 Ed25519 私钥签名（对 `sig=""` 的规范 JSON）。私钥仅发布时持有、**不入库**（`.deploy-backups/release-ed25519.key`，gitignore）；缺 key 时写**未签名** manifest 并告警（agent 会拒绝，安全兜底）。发布流程见 [DEVELOPMENT.md §10](DEVELOPMENT.md#10-发布流程)。

---

## 19. RustDesk 集成

代码：`internal/rustdesk`（经 rpcm4 注册 `rustdesk.info`，用户可调）。协议见 [PROTOCOL.md §13.2](PROTOCOL.md)，部署见 [RUSTDESK.md](RUSTDESK.md)。

- 定位：cc-fleet **不内置**图形桌面，对接**自建** RustDesk。中继（hbbs/hbbr）由用户自行部署，cc-fleet 只负责**发现与深链**。
- `rustdesk.info`：agent **只读**检测本机是否装了 RustDesk 并读其设备 id（及版本）——优先 `rustdesk --get-id`，取不到时按平台扫 `RustDesk2.toml` 的 `id =` 行，返回 `RustDeskInfo{installed,id,version,note}`。**绝不改写** agent 机器上的 RustDesk 配置。
- Web：机器详情的「远程桌面」面板显示设备 id 与 `rustdesk://<id>` **深链**（在控制端本地 RustDesk 打开直连），并提示两端需配置同一自建中继；读不到 id 时提示去 RustDesk 界面查看。
- 本轮不做：把中继配置下发写入 agent 的 RustDesk 配置（侵入用户配置）。
