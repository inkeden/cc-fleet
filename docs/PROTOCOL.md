# cc-fleet 接口契约（v1）

代码权威定义：`internal/proto/proto.go`。本文是它的文字版；改契约必须两边同时改。

## 组件与连接

```
浏览器/手机 PWA ──HTTP(S) /api/* + WS /ws/term──> Hub ──WS /ws/agent（agent 主动出站）──> Agent（每台机器）
```

## 1. Agent ↔ Hub：`GET /ws/agent`

- 认证：请求头 `Authorization: Bearer <agent token>`。token 由用户在网页「机器管理」里添加机器时生成
  （`POST /api/agents`），或管理员用 `cc-fleet-hub agent add <user> <machine>` 生成；Hub 只存其 SHA-256。
  **每个 token 属于一个用户**，`<machine>` 是机器在该用户名下的名字（用户内唯一，匹配 `MachineNameRe`）。
  token 无效 → HTTP 401。同一用户的同名机器重复连接时，Hub 关闭旧连接，保留新连接。
- 每帧是一个 JSON 编码的 `Msg`（文本帧）。`[]byte` 字段按 Go 默认以 base64 编码。
- 心跳：任一方可发 `{"type":"ping"}`，对方回 `{"type":"pong"}`；Hub 另用 WebSocket ping，45 秒无任何帧即判定离线。
- Agent 断线后指数退避重连（1s → 最长 30s，带抖动）。握手被拒（HTTP 401，token 无效或已吊销）时改为每 5 分钟重试一次，进程不退出。

| 方向 | type | 字段 | 说明 |
|---|---|---|---|
| A→H | `hello` | `machine` | 连上后第一帧 |
| A→H | `sessions` | `sessions` | 该机全部会话（全量替换）。变化时立即发，否则至少每 30s 一次；轮询间隔 3s |
| A→H | `resp` | `id, ok, error, data` | 对 `req` 的应答 |
| A→H | `term_out` | `stream, bytes` | 终端输出 |
| A→H | `term_exit` | `stream, error?` | attach 进程结束 |
| H→A | `req` | `id, method, params` | RPC 请求，Hub 等待 15s 超时 |
| H→A | `term_in` | `stream, bytes` | 键盘输入（只读流丢弃；Hub 和 Agent 两侧都丢） |
| H→A | `term_resize` | `stream, cols, rows` | 调整 PTY 大小（只读流忽略，避免旁观者改变窗口尺寸；tmux ≥ 3.2 的只读流用 `attach -f read-only,ignore-size`） |
| H→A | `term_close` | `stream` | 浏览器关闭，Agent 结束 attach 进程（只断开客户端，不结束会话） |

### RPC 方法

| method | params | data | 行为 |
|---|---|---|---|
| `session.create` | `{kind,name,cwd?,command?}` | `Session` | 用登录 shell 新建脱离（detached）会话，cwd 为工作目录；command 非空时“打字 + 回车”送入，命令结束后会话仍在。重名 → 错误 |
| `session.kill` | `{session}` | `{}` | tmux kill-session / screen quit |
| `session.rename` | `{session,name}` | `Session` | tmux rename-session / screen sessionname |
| `session.send` | `{session,text?,keys?,enter?,paste?}` | `{}` | 依次：输入 text（`paste:true` 时用 bracketed-paste 包裹，见下）→ 按 keys（见 `KeyNames`）→ 若 enter 则回车 |
| `session.snapshot` | `{session,lines?,ansi?}` | `{session,text}` | 当前窗口画面 + 滚动历史（默认 200 行） |
| `term.open` | `{stream,session,cols,rows,readonly}` | `{}` | 在 PTY 里起 `tmux -u attach-session -t =name`（只读：tmux ≥ 3.2 用 `-f read-only,ignore-size`，否则 `-r`）或 `screen -U -x pid.name`，随后推送 `term_out` |

- 会话 ID：`tmux:<name>`、`screen:<pid>.<name>`。名字须匹配 `^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`（不允许 `.` 和 `:`，tmux 会把 `.` 改成 `_` 并当作窗口分隔符；已有的带点 screen 会话名不受影响，只限制新建和改名）。
  **重命名后 ID 会变**；`session.create` / `session.rename` 的 `data` 必须是完整 `Session`（含新 `id`），
  前端据此跳转（screen 的 pid 前端无法推算）。
- `session.send` 的 `text` 按字面逐字输入，其中的 `\n` 不会被转换为回车；要回车请用 `enter:true` 或 `keys:["Enter"]`。
  注意 `\n`（LF）是原样送入的字节，bash/readline 等程序会把它当作回车执行；多行文本要在 shell 中不被执行需由调用方自行处理。
- `paste:true` 时，agent 用 bracketed-paste 序列（`ESC[200~ … ESC[201~`）包裹 `text` 再键入（tmux 发 hex 标记、screen/ConPTY 直接写标记字节），使多行 prompt 作为一次粘贴送达 Claude/Codex，内部换行不逐行提交；随后若 `enter` 再回车。快照模式下网页发送多行文本即用此模式。
- `sessions` 帧里会话为空时 `sessions` 字段会被省略（omitempty），接收方按空列表处理。
- Hub 发 `term_close` 后，Agent 结束 attach 进程但**不再发** `term_exit`，Hub 不应等待它。
- 错误统一为 `resp.ok=false, error="人类可读信息"`。

## 2. 浏览器 ↔ Hub

所有 `/api/*`（除 login）和 `/ws/term` 需要登录 Cookie `ccf_session`（HttpOnly、SameSite=Strict，
HTTPS 下带 Secure；空闲 12 小时过期，绝对 7 天）。未登录 → 401 `{"error":"unauthorized"}`。

**多用户隔离**：每个登录会话属于一个用户。`/api/machines`、`/api/machines/{name}/call`、`/ws/term`、`/api/agents`
里的机器名一律在**当前用户名下**解析；别的用户的机器对当前用户等同不存在（404 / exit 帧 "unknown machine"），
不泄露是否存在。审计日志每条记录带 `user`。

| 接口 | 说明 |
|---|---|
| `POST /api/login` `{username,password}` | 成功 204 并设置 Cookie；失败 401（统一“用户名或密码错误”，不区分用户是否存在；失败有延迟，按 IP 限速） |
| `POST /api/logout` | 清除会话（并关闭该会话打开的终端） |
| `GET /api/me` | 已登录 200 `{username, role, hub_url?}`，否则 401 |
| `POST /api/password` `{old_password,new_password}` | 改自己的密码；旧密码错 403；新密码短于 `MinPasswordLen` 400。成功 204，**该用户其他登录会话全部失效**（当前会话保留） |
| `GET /api/machines` | 当前用户的 `MachineView[]`，按名字排序，包含离线和从未连接过的机器（`machine` 为 null） |
| `POST /api/agents` `{name}` | 为当前用户添加机器并生成 token → `AgentAddResp`（token 只返回这一次）。名字非法 400，重名 409 |
| `DELETE /api/agents/{name}` | 吊销当前用户的该机器 token，在线连接立即断开；204，不存在 404 |
| `POST /api/machines/{name}/call` `{method,params}` | 转发 RPC（仅限 `UserMethods`）→ `CallResp`。方法不允许 400、机器不存在 404、离线或调用中断线 409、非 JSON 415、超时 504 |
| `POST /api/machines/{name}/respond` `{session,action}` | 一键应答待批准提示：`action="approve"` 发 `Enter`（接受高亮默认项，fail-safe）、`"reject"` 发 `Escape`，经 `session.send` 下发 → `CallResp`。供会话页按钮与 Web Push 通知 action 使用；鉴权/归属/404 行为同 `call`（可带 `?owner=`，仅管理员）；`session` 缺失或 `action` 非法 400；该会话当前不是 `waiting_approval`（含过期/已答/未知会话）409「no pending approval」，防止过期通知误注入按键。审计 `respond`。**从不自动应答，必由用户点击触发。** |
| `GET /ws/term?machine=&session=&cols=&rows=&readonly=0\|1` | 终端 WebSocket，必须同源（校验 Origin，否则 403）；未登录 401。cols/rows 默认 80×24，上限 1000 |

POST 请求须带 `Content-Type: application/json`。

没有任何用户时 `/api/login` 一律 401（Hub 日志提示先运行 `user add`）。

### 终端 WebSocket 帧
- 机器不存在、离线、`term.open` 失败时：**握手照常完成**，随即发 `{"type":"exit","error":"原因"}` 并关闭
  （浏览器拿不到握手失败的 HTTP 状态码）。只有 401/403/400 在握手前以 HTTP 错误返回。
- Hub → 浏览器：**二进制帧** = 原始终端输出；结束前发一个文本帧 `{"type":"exit","error":"..."}`，然后关闭。
- 浏览器 → Hub：**二进制帧** = 原始键盘输入；文本帧 `{"type":"resize","cols":N,"rows":N}`。

## 3. Hub 命令行与数据

```
cc-fleet-hub user add <user> [--random]  # 新建用户；从 stdin 读密码，--random 生成并打印随机密码
cc-fleet-hub user passwd <user> [--random]
cc-fleet-hub user list
cc-fleet-hub user del <user>             # 同时吊销其全部机器、清除其登录会话
cc-fleet-hub agent add <user> <machine>  # 生成并打印 token（只显示一次）
cc-fleet-hub agent list [<user>]
cc-fleet-hub agent revoke <user> <machine>
cc-fleet-hub config url [<url>]         # 查看 / 设置访问地址（写 server.json，重启 hub 生效）
cc-fleet-hub serve [--listen 127.0.0.1:8787] [--data DIR] [--trusted-proxy CIDR]... [--dist DIR] [--tls-cert FILE --tls-key FILE]
# 以上所有子命令都接受 --data DIR（默认 ~/.local/share/cc-fleet-hub）
```
- 数据目录默认 `~/.local/share/cc-fleet-hub/`：`config.json`（用户与 bcrypt 密码哈希、agent token 哈希及归属用户），
  `audit.jsonl`（审计日志：时间、用户、IP、机器、方法、参数、结果；终端打开/关闭）。
- 旧版 config（顶层单一密码、agent 无归属）加载时自动迁移为用户 `admin`，并写回新格式。
- `server.json`（可选）：`{"url": "https://fleet.example.com"}`。未显式给 `--listen` 时，按 url 的端口监听所有网卡，
  https 用 `tls/cert.pem`、`tls/key.pem`；显式给 `--listen` 时只提供网页安装命令里的地址。文件不存在则行为不变。
- `serve` 每 2s 检查 config.json 是否变化，重新加载；被吊销的 agent、被删除用户的连接和登录立即断开；
  用户密码被改（CLI 或网页）后其所有登录失效（网页改密码保留当前会话）。
- 静态前端由 `web` 包 `embed` 提供在 `/`。
- `--dist DIR`：把目录里的文件公开提供在 `/dl/<文件名>`（只提供该目录第一层的普通文件，不列目录）。
  用于 agent 安装：`install.sh` 和各平台二进制 `cc-fleet-agent-<os>-<arch>`。

## 4. Agent 命令行

```
cc-fleet-agent --hub ws://host:8787 --token <token>     # 也可用环境变量 CCF_HUB / CCF_TOKEN
              [--poll 3s] [--screen-preview=false] [--version]
```
`--hub` 支持 `ws://`、`wss://`、`http://`、`https://`（自动转换为 ws/wss），路径自动补 `/ws/agent`。
screen 会话的 `preview` 和 `session.snapshot` 用“隐形截屏”获取，**不用** `screen -X hardcopy`
（screen 4.x 的 hardcopy 对每个宽字符只写出低字节，中文无法还原）。做法是在 PTY 里以窗口**当前尺寸**
`screen -x` 临时 attach 一个 display，读取 screen 的整屏重绘（UTF-8 正确），用内置的 VT 模型还原成文字，
再挂断这个 display。实测其他 display 收不到任何字节，窗口也不会被改尺寸。保护措施：
- 会话里各窗口尺寸不一致时不截屏；
- screenrc 有常驻状态行（`caption always`、`hardstatus *lastline`）时，display 多给一行；
- `autodetach off` 时不对 Detached 会话截屏，因为挂断最后一个 display 会结束会话；
- 截屏后复查窗口尺寸，一旦变化，该会话以后不再用这种方式截屏。

预览在后台每 20 秒刷新一次，最多 2 个并发；`--screen-preview=false` 关闭。screen 的快照只包含可见画面，
不含滚动历史。`session.snapshot` 截屏不安全或失败时返回错误（不使用 hardcopy）；后台预览截屏失败时保留上一次的预览文字。

## 5. 安装 Agent（Linux / macOS）

网页「添加机器」生成 token 后展示（`<origin>` 为网页地址）：
```
curl -fsSL <origin>/dl/install.sh | CCF_HUB=<origin> CCF_TOKEN=<token> sh
```
`install.sh` 按 `uname -s/-m` 下载 `<origin>/dl/cc-fleet-agent-<os>-<arch>`（os: linux|darwin，arch: amd64|arm64）
到 `~/.local/bin/cc-fleet-agent`，把 `CCF_HUB`/`CCF_TOKEN` 写入 `~/.config/cc-fleet/agent.env`（0600），
并安装为用户级服务：Linux 用 systemd `--user`（尝试 `loginctl enable-linger` 以便未登录也运行），
macOS 用 `~/Library/LaunchAgents/com.ccfleet.agent.plist`。重复执行即升级/换 token。Windows 后续支持。

## 6. 管理员 API（browser ↔ hub，`/api/admin/*`，仅 admin 角色）

用户有 `role`（`admin` | `user`）和 `disabled`。`/api/me` 返回 `{username, role, hub_url?}`。`hub_url` 仅在配置了 `server.json` 时出现，网页用它生成安装命令。
**非管理员访问任何 `/api/admin/*` 一律 404**（与未注册路由完全一致），管理面不可探测。
所有写操作要求同源 + `application/json`，每条写进审计（带执行者 `user`）。

| 接口 | 说明 |
|---|---|
| `GET /api/admin/users` | `AdminUserView[]`，按名字排序 |
| `POST /api/admin/users` `AdminUserReq` | 新建用户（`random:true` → `AdminUserCreated{password}` 只回一次）；重名 409、非法名 400 |
| `POST /api/admin/users/{name}` `AdminUserReq` | 改角色 / 停用启用 / 重置密码（`random` 或 `new_password`）。改密码使该用户所有会话失效 |
| `DELETE /api/admin/users/{name}` | 删除用户及其机器、会话、终端。不能删除最后一个管理员（409） |
| `GET /api/admin/machines` | `AdminMachineView[]`：全部用户的机器（含 `owner`、`recording` 有效开关） |
| `POST /api/admin/machines` `{owner,name}` | 为某用户添加机器 → `AgentAddResp`（token 一次性） |
| `DELETE /api/admin/machines/{owner}/{name}` | 吊销某用户的机器 |
| `POST /api/admin/machines/{owner}/{name}/record` `RecordReq{enabled}` | 开关该机器录制，立即下发给在线 agent |
| `GET /api/admin/audit` | `AuditRow[]`，倒序分页。查询参数：`user,owner,event,machine,method,q,since,until,limit(<=500),before(id)` |
| `GET /api/admin/activity` | `ActivityRow[]`：用户页面浏览记录，同样支持过滤分页 |
| `GET /api/admin/recordings` | `RecordingView[]`：录像段，过滤 `owner,machine,session,since,until` |
| `GET /api/admin/recordings/{id}/cast` | 该段录像的 asciicast v2（可直接用 xterm/asciinema 回放），`?q=` 返回命中时间点 |
| `GET /api/admin/storage` | `StorageInfo`：数据目录占用与磁盘剩余，低于阈值 `LowSpace=true` |
| `GET /ws/watch?owner=&machine=&session=` | 实时旁观：hub 把该会话正在录制的输出流以二进制帧转发给浏览器，只读；结束发 `{"type":"exit"}` |

**管理员跨用户控制机器**：`GET /api/machines?all=1` 返回带 `owner` 的全部机器（仅管理员）；
`POST /api/machines/{name}/call` 和 `GET /ws/term` 接受可选 `owner=` 参数指向别的用户的机器，
**仅管理员**可用（普通用户带 `owner` 一律 404）。这类操作审计同时记 `user`（执行者）和 `owner`（归属者）。

**用户活动上报**：登录态浏览器切换路由时 `POST /api/activity`（批量、节流，≥2s 合并一次），hub 盖上 `user/ip/time`。

## 7. 会话录制（agent ↔ hub）

Hub 用 `record.config`（RPC，hub→agent）开关某机器录制，默认开启。有效开关 = 全局 `--record` **且** 该机器未被管理员单独关闭（`AgentEntry.RecordDisabled`，经 `POST /api/admin/machines/{owner}/{name}/record` 切换，立即重发 `record.config`）。开启时 Agent 录下**每个** tmux/screen
会话的全部输出（含用户在机器本地直接产生的输出），批量通过 `rec` 帧（`RecBatch`）上报；网页终端的输入、
快速回复、新建会话命令由 hub 侧补记为 `dir:"i"` 事件。Agent 本地 spool，hub 断线重连后续传，不丢。
每个 `RecEvent` 带 `cols/rows`（会话起始时查一次、screen 随窗口变化更新），hub 据此写 asciicast 头，
回放宽度正确；缺省回退 80×24。

> **当前限制**：用户**在本机直接敲入**已有会话的键盘输入无法被捕获（tmux/screen 不向被动客户端暴露本地键入），
> 只录到其产生的输出。平台新建会话本可用 `cc-fleet-agent rec` 包一层 PTY 代理补录本机键入，但会与会话录制器
> 重复录制输出并改变进程树，故暂未默认启用；`rec` 子命令保留备用。

- **tmux**：每个会话挂一个只读控制模式客户端 `tmux -C attach -r -f read-only,ignore-size`，解析 `%output %<pane> <data>`；
  不改窗口尺寸。发现逻辑须把这个客户端排除在 `Attached` 判断之外（按 `client_flags` 含 `control-mode` 过滤）。
- **screen**：常驻一个**隐形 display**（复用 §4 的隐形截屏技术）读取实时输出；必须跟踪窗口尺寸，使录制 display
  始终不小于其他 display，避免把用户窗口“钉”小。`screen -X log on` 会在用户屏幕闪提示，**不用**。
- Hub 存储：`recordings/<owner>/<machine>/<session>/<起始时间>.cast.gz`（asciicast v2，按天/大小切分），索引入 SQLite；
  去 ANSI 的文本入 FTS5 便于搜索。保留期由 `--recording-retention`（默认永久 `0`）控制。

**存储**：hub 数据目录新增 `fleet.db`（SQLite，WAL）存审计、活动、录像索引；旧 `audit.jsonl` 首次启动导入后保留备份。
用户与机器仍在 `config.json`。`serve` 新增 `--record=false` 全局关闭录制、`--recording-retention DAYS`、`--low-space-gb N`（默认 20）、`--push=false` 关闭推送、`--event-retention DAYS`（默认 90）、`--push-allow-private-endpoints`（仅开发/测试）。

## 8. 会话状态与活动事件（agent ↔ hub）

Session 增加 `status`（`running` | `waiting_input` | `waiting_approval` | `ended`，空=未知/非 AI 会话）和 `status_at`。
`status==waiting_approval` 时另带可选 `approval_tool` / `approval_command`（来自结构化 `PermissionRequest`），供会话页渲染"请求执行 `<command>`"卡片与批准/拒绝按钮；离开审批状态即清空。
状态由 **agent 根据 Claude/Codex 的 hook/notify 事件推导**，并在发现时盖到对应 Session 上（随 `sessions` 帧下发，不被覆盖）。
事件本身另走 `event` 帧（`SessionEvent`）上报给 hub，用于事件页与推送。

**Claude Code**（`cc-fleet-agent hooks install` 幂等写入 `~/.claude/settings.json`，**追加**不覆盖已有 hook）：
- 注册 `UserPromptSubmit`→running、`Notification`→（`permission_prompt`=waiting_approval / `idle_prompt`=waiting_input）、
  `Stop`→waiting_input、`PermissionRequest`→waiting_approval（带 `tool_name`/`tool_input.command`）、`SessionStart`/`SessionEnd`。
- hook 命令为 `cc-fleet-agent hook <event>`，读 stdin JSON + 自身环境 `$TMUX_PANE`/`$STY` 关联 fleet 会话，POST 到本用户 agent 的事件端口（见下）。
- **约束**：`SessionStart`/`UserPromptSubmit` 的 hook **绝不向 stdout 输出**（会被当上下文注入 Claude）；一律 exit 0、日志走 stderr。

**Codex**（写入 `~/.codex/config.toml` 的 `notify`，保留原有 `[hooks]`）：
- `notify = ["cc-fleet-agent","codex-notify"]`；Codex 以 argv[1] 传入 JSON（`type`/`thread-id`/`turn-id`/`cwd`/`last-assistant-message`）。
- 仅 `agent-turn-complete`→waiting_input。
- **审批（OSC 9 启发式）**：Codex 的外部 `notify` 永不为审批触发（上游限制，codex issues #11808/#14813），审批走内置 `tui.notifications`。因此 agent 改从**输出流**识别：Codex 的内置审批通知走 OSC 9，tmux 下 Codex 把它用 **DCS passthrough 包裹**（`ESC Ptmux; <内层 ESC 加倍> ESC \`，见 codex-rs `terminal_capabilities::escaped_dcs`）；录像用的 tmux control-mode `%output` 把这串**原样带出**（不解包，且与 `allow-passthrough` 开关无关——该开关只决定用户真实终端是否收到桌面通知，不影响 control-mode 捕获）。agent 对 `agent=="codex"` 的会话 tee 这条流（`internal/record/osc9.go`，按 `%output` 的 pane 分别缓冲避免多 pane 串流）；扫描器找内层 `ESC]9;…BEL`（包裹的双 ESC 恰含合法 `ESC]9;` 子串，body 由 BEL 在 DCS 的 ST 前终止，故可正确提取）。body **前缀**命中 Codex 真实审批文案（`Approval requested:`/`Approval requested by`/`Codex wants to edit`，见 `osc9ApprovalPrefixes`，源自 codex-rs `chatwidget/notifications.rs`）时注入 `EventPermission`+`waiting_approval`（`approval_command`=通知文本，会话页对 Codex 以中性文案原样显示）。**前提**：录像开启（输出 tap）；Codex 配 `tui.notification_method=osc9`（tmux 下 auto 会回退到无文本的 BEL）。**限制与保守取舍**：仅 tmux 路径经验证（screen 不保证透传）；前缀匹配——宁可漏报（不出按钮，仍可终端/键栏手动应答）也不误报（`plan-mode-prompt`/`async-question` 等注意事件刻意不匹配，Enter/Escape 语义不适配）；注入的 `waiting_approval` 由随后的 `agent-turn-complete` 清除，并有 `codexApprovalTTL`（120s）兜底防止终端内应答后按钮滞留误注入；Codex 若改文案则检测自动失效（不误触），需同步 `osc9ApprovalPrefixes`。

**事件端口**：agent 监听 `127.0.0.1` 的随机端口（`--event-addr` / `CCF_EVENT_ADDR` 可固定），把 `{addr,secret}` 写入仅本系统用户可读的 `~/.local/state/cc-fleet/event-port.json`（0600；Windows 为程序所在目录）。hook 读取该文件并带 `X-Ccf-Event-Secret` 头，缺失或不符返回 403——同一台机器上多个系统用户各跑一个 agent 时，事件只会进自己的账号。同一用户的第二个 agent 不会抢走已有 agent 的 hook。
`SessionEvent.T` 为 unix 毫秒。
agent 对状态变更会尽快重发一次 `sessions`（去抖），让状态近实时。Claude 会话的 `preview` 在拿到 `last_assistant_message` 后改用它。

### 页面所属账号

浏览器端每个请求带 `X-Ccf-User: <用户名>`（WebSocket 用查询参数 `as=`），表示页面是为哪个账号打开的。与当前登录不一致（同一浏览器的另一个标签换了账号）时返回 409 `account changed`，页面随即刷新。不带则不检查。

## 9. Web Push（browser ↔ hub）

| 接口 | 说明 |
|---|---|
| `GET /api/push/vapid` | `VapidResp{public_key}`（base64url）；空=未配置推送 |
| `POST /api/push/subscribe` `PushSubscription` | 存该用户的浏览器订阅（endpoint+keys），返回 204 |
| `POST /api/push/unsubscribe` `{endpoint}` | 删订阅，204 |

- Hub 首次启动生成 VAPID 密钥对，存数据库 `meta`；订阅按用户存 SQLite `push_subs`。
- 推送触发：`PermissionRequest`/`permission_prompt`、`idle_prompt`、`session_end`（与 Claude 自身通知意图一致；普通 `Stop` 不推）。`PermissionRequest`（带工具/命令）与随后约 6s 的 `permission_prompt` 归一到 `approval` 节流键，10s 内合并为一条，保留信息更全的前者。
- 节流键含 owner+machine+session+kind（同名会话跨机器不会互相吞掉）。
- 推送载荷含标题、正文（会话名 + 消息/待批准命令）和深链 `#/m/<machine>/s/<session>`（machine/session 做 path 转义，含特殊字符也能正确路由）。iOS 需先「添加到主屏幕」。
- 审批类推送额外带 `respond:true` + `machine` / `session`（接收者即机器归属者，故无需 `owner`）。service worker 据此在系统通知上加「批准 / 拒绝」action 按钮；点击后同源 `fetch('/api/machines/<machine>/respond')`（自动带会话 Cookie，无需打开窗口）。点通知主体仍走深链。
- 订阅绑定到创建它的登录：退出、改密（保留改密的那个登录）、停用、降级、删号时删除；登录自然过期不删。取消订阅只能删自己的。
- 审批类推送还带 `user`（通知所属账号），`/respond` 收到与当前登录不同的 `user` 时返回 409 `account changed`。
- 失败（410/404）的订阅自动清除。
- **SSRF 防护**：订阅时校验 endpoint 必须是 https 且主机解析出的所有 IP 均为公网地址（拒回环/内网/链路本地）。仅开发/测试可用隐藏开关 `serve --push-allow-private-endpoints` 放行回环（生产永不开启）。

## 10. 事件查询（browser ↔ hub）

`GET /api/events?machine=&session=&type=&limit=&before=` → `EventView[]`（倒序分页，仅本人机器；管理员可带 `owner=` 指定某用户，或 `all=1` 跨全部用户聚合，行内带 `owner`）。
`type` 按事件类型过滤（prompt/notification/stop/turn_complete/permission/session_start/session_end）。
事件入 SQLite `events` 表（owner,machine,session,agent,type,notif,status,title,message,tool,command,ts）。
保留期由 `serve --event-retention DAYS`（默认 90 天，`0`=永久）控制，到期在保留 tick 删除旧事件。

**Agent CLI 新增**：
```
cc-fleet-agent hooks install [--claude] [--codex]   # 幂等安装 hook/notify，默认两者都装；写入前备份
cc-fleet-agent hooks uninstall [--claude] [--codex]  # 移除本工具写入的 hook，保留他人的
cc-fleet-agent hooks status                          # 显示安装情况
cc-fleet-agent hook <event>                          # 内部：Claude hook 调用，读 stdin+env，POST 本机事件口
cc-fleet-agent codex-notify                          # 内部：Codex notify 调用，读 argv[1] JSON
```

## 11. M4 系统控制（browser ↔ hub ↔ agent）

全部纳入审计：`/api/call` 记录执行者/归属者、方法与写类操作的参数（如 file.write 路径、proc.kill 的 pid/signal）。M4 操作不归属某个会话，因此不进入按会话切分的录制索引（录制仍只覆盖会话输出/输入）；其可追溯性由审计日志保证。

### 11.1 agent RPC（hub → agent，`req`/`resp`）

通过已有 `POST /api/machines/{name}/call`（`owner=` 由管理员跨用户）下发，方法已登记进 `proto.UserMethods`（用户可操作自己机器，管理员可带 owner 操作他人）。`fwd.http` **不在** `UserMethods`，仅 hub 的 `/fwd/` 反代内部调用。

| method | params → result | 说明 |
|---|---|---|
| `sys.info` | `{}` → `SysInfo` | 一次性指标：主机/OS/内核/uptime/CPU 数与占用/负载/内存/交换/各挂载磁盘 |
| `proc.list` | `{}` → `ProcList` | 进程表（pid/ppid/user/%cpu/%mem/rss/state/started/command），前端按 ppid 建树 |
| `proc.kill` | `ProcKillParams{pid,signal}` → `{}` | signal 名（TERM/KILL/INT/HUP）或数字，空=TERM |
| `svc.list` | `SvcListParams{scope}` → `SvcList` | scope=user（systemctl --user / 用户 launchd）或 system，空=user |
| `svc.action` | `SvcActionParams{name,scope,action}` → `{}` | action=start/stop/restart/enable/disable |
| `file.list` | `FileListParams{path}` → `FileList` | 目录项（name/size/mode/mtime/dir/symlink）；path 清理为绝对路径 |
| `file.read` | `FileReadParams{path,offset,limit}` → `FileContent` | 分片读；data 为 base64；标注 binary/eof/truncated；limit 0=服务端上限 |
| `file.write` | `FileWriteParams{path,data,mode,backup}` → `FileWriteResult` | 建/覆盖；backup 先把原文件复制到 `.bak`；mode 八进制字符串默认 0644 |
| `file.mkdir` | `FilePathParams{path}` → `{}` | 建目录（含父级） |
| `file.delete` | `FileDeleteParams{path,recursive}` → `{}` | 删；非空目录需 recursive |
| `file.move` | `FileMoveParams{from,to}` → `{}` | 改名/移动 |
| `file.tail` | `FileTailParams{path,stream,lines,follow}` → `{}`，随后 `stream_data` 帧 | 先回放尾部 lines 行（默认 200），follow 持续推送追加字节 |
| `git.status` | `FilePathParams{path}` → `GitStatus` | 分支/上游/ahead-behind/改动文件(xy)/最近提交；非仓库则 repo=false |

新帧（agent → hub 字节流，键 `stream`）：`stream_data{stream,bytes}`、`stream_close{stream,error?}`（任一侧可发；hub 关闭即发 `stream_close` 给 agent 停流）。

### 11.2 file.tail 流（browser ↔ hub）

`GET /ws/tail?machine=&owner=&path=&lines=&follow=1`（同源校验，登录必需；owner 规则同 /api/call）。hub 生成 stream id，向 agent 发 `file.tail` req，把回来的 `stream_data` 字节以二进制帧转发给浏览器；浏览器断开或发关闭即向 agent 发 `stream_close`。

### 11.3 端口转发预览（browser ↔ hub ↔ agent）

| 接口 | 说明 |
|---|---|
| `POST /api/machines/{name}/forward` `{port,ttl_seconds?}` | 为本机（管理员 `owner=` 可他人）某本地端口建临时预览，返回 `ForwardView{token,url,created,expires}`；ttl 默认 1h、上限 24h |
| `GET /api/forwards` | 列出调用者可见的转发（管理员 `all=1` 全部）→ `ForwardView[]` |
| `DELETE /api/forwards/{token}` | 吊销，204 |
| `ANY /fwd/{token}/*path` | **公开**反代（无需登录，token 为 256-bit 随机）：hub 查 token 有效且未过期，把 HTTP 请求经 `fwd.http` 发给 agent（agent dial `127.0.0.1:port`），缓冲返回响应。请求体/响应体上限 10 MiB；每次请求审计 `forward_request` |

- **与 Hub 隔离**：`/fwd/` 与 Hub 同域名，所以所有响应都带 `Content-Security-Policy: sandbox …`（不含 `allow-same-origin`），页面拿不到 Hub 的登录、存储和接口；`Cache-Control` 固定 `no-store`；丢弃 `Service-Worker-Allowed`、`Clear-Site-Data` 等影响整个域名的响应头；后端 Cookie 限定在 `/fwd/<token>/`，不允许 `ccf_session`；拒绝 Service Worker 脚本请求（403）。
- 转发绑定机器的注册（token）与创建者：机器被吊销或重新注册、归属者或创建者被停用/删除、创建者失去管理员身份时立即失效。
- 转发表在 hub 内存中（重启即失效，符合「临时」语义），建/吊销/过期均审计（`forward_open`/`forward_close`）。
- 安全：`/fwd/` 把本机服务暴露到公网，仅凭不可猜 token + 短 TTL + 可吊销 + 审计防护；v1 只代理 HTTP 请求/响应（不升级 WebSocket）。

## 12. M5 跨平台与 Agent 自动更新

### 12.1 Agent 自动更新（hub 下发 + 签名校验）

- agent 在 hello 已上报 `agent_version`/`os`/`arch`。hub 读取 `--dist` 目录里的发布版本（build-dist 写入的 `VERSION` 文件）；当某 agent 的 `agent_version` 与发布版本不同，hub 向其发 `update` 帧（`UpdateNotice{version, manifest_url}`，默认 `manifest_url=/dl/manifest.json`）。
- `/dl/manifest.json`（**公开**）是签名的 `ReleaseManifest{version, artifacts{"<os>/<arch>":{file,sha256}}, sig}`。`sig` 为 base64(Ed25519)，对「将 `sig` 置空后的规范 JSON」签名，私钥仅在构建/发布时持有（不入库）。
- agent 收到 `update` 后：GET 该 manifest，用**编译进二进制的发布公钥** `agent.UpdatePublicKey`（`-ldflags -X ...UpdatePublicKey=<b64>`，空=禁用自动更新）验签；验签通过且 `version` 与自身不同，则取 `artifacts["<os>/<arch>"]`，从 `/dl/<file>` 下载，校验 sha256，**原子替换**自身可执行文件（同目录临时文件 + rename；Windows 先改名旧文件），随后退出，由 service 管理器（systemd `Restart=always` / launchd `KeepAlive` / Windows 服务）在新二进制上重启。
- 信任模型：WS 已由 token+TLS 鉴权，hub 本就可对 agent 下发任意 RPC；签名额外保证**公开下载路径 `/dl/` 未被篡改**，并使「编译进 agent 的公钥」成为信任锚（即使 hub/CDN 被篡改也无法推送未签名/伪造二进制）。版本收敛：hub 以「与 dist 版本字符串不同」触发，agent 更新后版本相符即不再收到通知（无需 semver 排序）。
- 安全兜底：公钥为空、验签失败、sha256 不符、下载失败、manifest 缺本平台 artifact → 放弃更新并记日志，继续以当前版本运行；绝不应用未经验证的二进制。

### 12.2 跨平台 agent

- **Backend 选择**按 GOOS 分文件：`internal/agent/backend_unix.go`（Linux/macOS → tmux/screen 的 `LocalBackend`）、`backend_windows.go`（Windows → ConPTY 托管会话后端）。入口 `agent.PlatformBackend(discover.Options)`。
- **Windows**：无 tmux/screen，agent 以 ConPTY（`CreatePseudoConsole`）**自管托管会话**（create/list/kill/rename/snapshot/term 由 agent 进程内持有 PTY 并转发，而非返回 attach argv）。随 Windows 服务（`golang.org/x/sys/windows/svc`）与 `install.ps1`。`internal/sys` 等依赖需在 windows 可编译（windows 专属采集器；POSIX 信号按 build tag 隔离，proc.kill 用 Windows 终止语义）。
- **macOS**：复用 Unix 后端（screen 隐形 display + sysctl/ps 采集），darwin 交叉编译通过；真机验收在 Mac 上进行。
- 客户端跨平台（iPad/iPhone/Android 浏览器/PWA）属前端范畴，不涉及 agent。

## 13. M6 收尾：离线事件补报 + RustDesk 集成

### 13.1 离线事件补报（至少一次 + 去重）

- 现状问题：M3 的 `TypeEvent` 由 agent **即发即弃**（`forwardEvent` 在断线时直接丢弃），hub 断线或 agent 离线期间的事件会丢失。
- 方案：**至少一次投递 + hub 按 id 去重**。
  - `SessionEvent.ID`：agent 为每个事件分配一个唯一 id（128-bit 随机 hex）。
  - agent 本地**事件 spool**（磁盘，掉电不丢）：产生的每个事件先落盘；连接可用时按顺序发送未确认事件；hub 对每个成功入库（或已存在）的事件回 `TypeEventAck`（`Msg.ID` = 事件 id）；agent 收到 ack 后推进 spool 游标并适时截断。**重连时从最后 ack 之后重发**。
  - hub：`insertEvent` 按 `(owner, machine, id)` **幂等去重**（唯一索引 + `ON CONFLICT DO NOTHING`），无论是否为重复都回 `TypeEventAck`，使 agent 能推进游标。id 为空的旧事件不参与去重（兼容）。
  - 结果：断线/离线不丢事件、重连不产生重复行。spool 有上限，超限丢最旧并记日志。

### 13.2 RustDesk 集成（自建中继，深链）

- 定位：cc-fleet **不内置**图形桌面，而是对接自建的 RustDesk。中继（hbbs/hbbr）由用户按文档自行部署，cc-fleet 负责**发现与深链**。
- `rustdesk.info`（`MethodRustDeskInfo`，用户可调，已入 `UserMethods`）：agent 检测本机是否装了 RustDesk 并读取其设备 id（及版本），返回 `RustDeskInfo{installed,id,version,note}`。读取方式按平台尽力而为（RustDesk 配置文件 / `rustdesk --get-id`），读不到时 `installed` 仍可为 true 并在 `note` 说明。
- Web：机器详情提供「远程桌面」入口；装了且拿到 id 时显示设备 id 与 `rustdesk://<id>` **深链**（在控制端本地的 RustDesk 客户端打开直连），并提示控制端需与被控端配置同一自建中继。
- 不在本轮做：把中继配置**下发并写入** agent 的 RustDesk 配置（侵入用户配置）。改为在 `docs/RUSTDESK.md` 给出 hbbs/hbbr 的 docker 自建步骤与两端配置方法。

### 13.3 浏览器远程桌面（VNC，browser ↔ hub ↔ agent）

在 cc-fleet 网页/手机浏览器里**直接**操作被控机桌面，控制端免装 App。底层把被控机本地的 VNC 服务（`127.0.0.1:5900`）经 agent 出站 WS 隧道回 hub，hub 侧用 noVNC 在浏览器里渲染。复用现有 term 字节帧，不新增帧类型。

agent RPC（hub → agent）：

| 方法 | 入参 → 出参 | 说明 |
|---|---|---|
| `vnc.info`（`MethodVncInfo`，用户可调，已入 `UserMethods`） | `{}` → `VncInfo{available,port?,os?,note?}` | 探测本机**回环** VNC 端口（默认 5900）是否可连；不可连时 `note` 按 `os` 给开启提示（macOS 开「屏幕共享」；Linux 跑 `x11vnc`） |
| `vnc.open`（`MethodVncOpen`，**不**在 `UserMethods`，仅经 `/ws/vnc`） | `VncOpenParams{stream,port}` → `{}`，随后复用 `term_out`/`term_in`/`term_exit` 帧 | agent 拨 `127.0.0.1:port`（port=0 用默认 5900），把 TCP 双向桥接到 stream：VNC→hub 发 `term_out`，hub→VNC 收 `term_in`，任一侧结束发 `term_exit`/`term_close` |
| `vnc.ensure`（`MethodVncEnsure`，用户可调，已入 `UserMethods`） | `VncEnsureParams{port?}` → `VncEnsure{ready,port?,os?,action?,need?,command?,note?}` | 一键开启**回环** VNC 服务：已在跑→`ready,action=already-running`；Linux 有 X11 且装了 `x11vnc`→agent 以 `-localhost` 启动并轮询到位→`ready,action=started`；否则按 `need`（`install`/`manual`/`display`）给 `command` 与中文 `note`，让用户补齐后再点。agent 启动的服务**只绑 `127.0.0.1`** |

**只拨回环**：`vnc.open` 永不连任意主机（防 SSRF），`port` 是唯一旋钮并做范围校验；`vnc.ensure` 启动的 VNC 服务也**只绑 `127.0.0.1`**，不向网络暴露桌面，访问仍由 cc-fleet 登录鉴权把关。

浏览器 WebSocket（browser ↔ hub）：

- `GET /ws/vnc?machine=&owner=&session=&port=`（同源校验，登录必需；`owner` 规则同 `/api/call`；仅管理员可跨用户）。hub 生成 stream id，向 agent 发 `vnc.open`，把回来的 `term_out` 字节以**二进制帧**转发给浏览器的 noVNC，浏览器发来的二进制帧作为 `term_in` 送回 agent；浏览器断开或 agent 结束即 `term_close`/`term_exit`。
- 与 `/ws/term` 的区别：**不录制**输入字节（RFB 非文本）、无 resize/readonly 语义。
- 鉴权分层：`/ws/vnc` 由 cc-fleet 登录 Cookie 鉴权；VNC 服务自身的 RFB 密码由 noVNC 在浏览器内交互输入，cc-fleet 不经手 VNC 密码。
- 被控端覆盖（MVP）：Linux（`x11vnc`，X11；Wayland 受限）、macOS（内置「屏幕共享」，端口 5900）。Windows 暂缓（需第三方 VNC + agent 的 Windows 正式支持）。
- 一键开启（`vnc.ensure`）：**仅 Linux+X11+已装 x11vnc** 可由 agent 直接拉起（`-localhost -nopw -forever -shared -bg`，只绑回环、无 RFB 密码，访问靠 cc-fleet 鉴权）；macOS（需管理员开屏幕共享）、Windows（需装服务端）、无 `DISPLAY` 的 Linux 退化为 `need`+引导命令，不自动提权、不自动安装。
