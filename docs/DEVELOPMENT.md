# cc-fleet 开发文档

面向参与 cc-fleet 开发的人（以及 AI agent）：目录结构、环境、构建运行、测试、**测试安全规则**、契约变更、发布与回滚，以及容易踩的坑。
系统如何工作见 [ARCHITECTURE.md](ARCHITECTURE.md)，接口契约见 [PROTOCOL.md](PROTOCOL.md)。

相关文档：[README.md](../README.md) · [PRODUCT.md](PRODUCT.md) · [INSTALL.md](INSTALL.md) · [USAGE.md](USAGE.md) · [GUIDE.md](GUIDE.md) · [PROJECT.md](PROJECT.md) · [DESIGN.md](DESIGN.md)

---

## 1. 目录结构

```text
fleet/
├── go.mod / go.sum            # module ccfleet，go 1.22.12，依赖版本固定
├── cmd/
│   ├── agent/                 # cc-fleet-agent：main.go（参数、清除 CCF_TOKEN、子命令分发）+ service_{other,windows}.go
│   ├── hub/main.go            # cc-fleet-hub：user / agent 管理子命令与 serve
│   └── ccf-sign/              # 发布 manifest.json 的 Ed25519 签名/生成工具（仅发布用）
├── internal/
│   ├── proto/                 # 线上契约的唯一权威定义：消息类型、RPC 方法、结构体、名字正则
│   ├── agent/                 # 机器侧客户端：出站 WS、重连退避、RPC 分发、PTY 终端流、墓碑、录制/事件/自动更新；
│   │                          #   按 build tag 分 backend_{unix,windows}.go、term_{unix,windows}.go、conpty_windows.go、
│   │                          #   winsession_windows.go、update_{unix,windows}.go、rec_raw_{linux,darwin,windows}.go；m4.go 装载 rpcm4
│   ├── discover/              # 只读发现：ps 进程树、tmux/screen 列表、AI CLI 识别、screen 隐形截屏与 VT 模型、预览缓存（screencap_windows.go）
│   ├── control/               # 会话操作：create/kill/rename/send/snapshot/attach 命令，按键映射与转义，inspect.go
│   ├── record/                # 机器侧全量录制：tmux 控制模式 / screen 隐形 display / spool 续传 / direct PTY 代理
│   ├── events/                # 本机事件口（127.0.0.1 随机端口 + 密钥文件）、Claude/Codex hook 安装、事件结构
│   ├── sys/                   # M4 系统控制：进程/服务/指标；collect_{linux,darwin,windows}.go、kill_{unix,windows}.go
│   ├── fileops/               # M4 文件操作：list/read/write/mkdir/delete/move/tail、git.status
│   ├── fwd/                   # M4 端口转发反代处理器（fwd.http，hub 内部调用）
│   ├── rustdesk/              # M6 RustDesk 只读检测（rustdesk.info）
│   ├── rpcm4/                 # 轻量 RPC 注册表：Register/Lookup/Env/Stream，解耦 agent 与功能包
│   └── hub/                   # 中枢：路由、登录与限速、角色/管理面、Agent 注册表、RPC 转发、终端中继、
│                              #   SQLite 存储（store.go）、录制落地、事件、Web Push、端口转发、自动更新下发、审计
├── web/
│   ├── embed.go               # 用 go:embed 把 static/ 打包进 Hub 二进制
│   └── static/                # PWA：index.html、app.css、sw.js、manifest、js/（ES module）、vendor/（xterm.js 5.5）、icons/
├── deploy/
│   ├── cc-fleet-hub.service   # Hub 的 systemd 系统服务单元（带沙箱加固）
│   ├── nginx-cc-fleet.conf  # nginx 反代站点（WebSocket 段 + 普通段）
│   ├── install.sh             # Agent 安装脚本（Linux systemd --user / macOS launchd）
│   └── install.ps1            # Agent 安装脚本（Windows 服务，需管理员）
├── scripts/
│   └── build-dist.sh          # 交叉编译发布产物：agent ×7 平台、hub linux/{amd64,arm64}、Hub 安装包、install.sh/.ps1、VERSION、签名 manifest.json
└── docs/                      # 文档（本文、ARCHITECTURE、PROTOCOL、RUSTDESK、DESIGN 等）
```

各包依赖方向：`cmd/* → internal/{agent,hub} → internal/{control,discover,record,events} → internal/proto`；
M4 功能包 `sys`/`fileops`/`fwd`/`rustdesk` 只依赖 `internal/{rpcm4,proto}`（及 `discover`/`control` 工具），由 `agent/m4.go` **空导入**装载，**agent 包不直接依赖它们**（靠 `rpcm4` 解耦，避免循环依赖）。
`hub` 不依赖 `agent/control/discover/record`，`proto` 不依赖任何内部包。

---

## 2. 开发环境

### 2.1 Go

- 使用 **Go 1.22.12**，安装在 `~/.local/go/bin`（不在系统 PATH 里）。
- **必须设置 `GOTOOLCHAIN=local`**：禁止 go 命令自动下载其他版本的工具链，确保所有人、所有机器用同一个编译器。

```sh
export PATH="$HOME/.local/go/bin:$PATH"
export GOTOOLCHAIN=local
go version        # go version go1.22.12 linux/amd64
```

### 2.2 依赖版本固定

`go.mod` 的直接依赖版本固定，**不要随意 `go get -u`**：

| 依赖 | 版本 | 用途 |
|---|---|---|
| `github.com/gorilla/websocket` | v1.5.3 | Agent、Hub、浏览器的 WebSocket |
| `github.com/creack/pty` | v1.1.24 | PTY attach、截屏/录制用的临时 display、读取 tty 尺寸 |
| `golang.org/x/crypto` | v0.31.0 | bcrypt |
| `golang.org/x/sys` | v0.28.0 | Unix ioctl（TIOCSWINSZ 等）、Windows ConPTY/服务 API |
| `modernc.org/sqlite` | v1.34.5 | `fleet.db`：纯 Go（无 CGO）SQLite，审计/活动/录像索引/事件/推送（见 [ARCHITECTURE §13](ARCHITECTURE.md)） |
| `github.com/SherClockHolmes/webpush-go` | v1.4.0 | Web Push（VAPID）发送 |

（间接依赖见 `go.mod` 的第二个 `require` 块，由 `modernc.org/sqlite` 与 webpush 带入。）

原因：

- 较新的 `golang.org/x/*` 版本会要求更高的 Go 版本，升级会改写 `go.mod` 里的 `go` 指令；在 `GOTOOLCHAIN=local` + Go 1.22 下会直接构建失败。
- Agent 要交叉编译到多个平台并长期运行在用户机器上，依赖越少、越稳定越好。
- 确实需要升级（如安全修复）时：单独一个提交，只改依赖，跑完整测试（含 `-race` 与集成测试）后再发布。

前端的 xterm.js（5.5.0）与 addon-fit 以压缩文件形式放在 `web/static/vendor/`，同样固定，不经 npm 管理。

### 2.3 Node（可选）

Node 只用于前端自测，**不是构建依赖**（前端没有构建步骤）。常用两条：

```sh
# 语法检查所有前端模块
for f in web/static/js/*.js web/static/sw.js; do node --check "$f"; done

# 直接导入纯函数模块做快速验证（keys.js、util.js 中不依赖 DOM 的部分）
node --input-type=module -e "import {toSendOps} from './web/static/js/keys.js'; console.log(JSON.stringify(toSendOps('ls\x1b[A\r')))"
# {"ops":[{"text":"ls"},{"keys":["Up","Enter"]}],"dropped":0}
```

### 2.4 本机工具

集成测试需要本机装有 `tmux` 和 `screen`（缺哪个就跳过哪个的用例）。

---

## 3. 构建与本地运行

### 3.1 构建

```sh
cd ~/cc-fleet
go vet ./...
go build -o /tmp/ccf-dev/bin/ ./cmd/hub ./cmd/agent    # 产出 hub、agent 两个二进制
```

前端文件通过 `go:embed` 打进 Hub，**改了 `web/static/` 也要重新构建 Hub** 才能看到效果。

SQLite 用纯 Go 的 `modernc.org/sqlite`，**无需 CGO**：发布脚本统一 `CGO_ENABLED=0`，交叉编译 agent 时也不需要 C 工具链（见 §10、§12）。

### 3.2 起一套本地开发环境

全部使用临时数据目录和 `127.0.0.1`，与生产（`/var/lib/cc-fleet-hub`、`:8787`）完全隔离：

```sh
D=$(mktemp -d /tmp/ccf-dev.XXXX)
mkdir -p "$D/bin"
go build -o "$D/bin/" ./cmd/hub ./cmd/agent

# 1) 建用户：--admin 建管理员（想看管理面就加），--random 打印随机密码（只显示一次）
"$D/bin/hub" user add dev --admin --random --data "$D/data"

# 2) 为该用户登记一台机器，打印 agent token（只显示一次）
TOKEN=$("$D/bin/hub" agent add dev local --data "$D/data")

# 3) 启动 Hub：本地开发关掉录制和推送，避免录到用户真实会话、避免真发推送
"$D/bin/hub" serve --listen 127.0.0.1:18787 --data "$D/data" --record=false --push=false

# 4) 另一个终端启动 Agent。本地开发务必：关 screen 预览 + 隔离 HOME/TMUX_TMPDIR/SCREENDIR（见第 5 节），
#    否则 agent 会发现并（录制开启时）观察用户真实会话、把 hook 写进真实 ~/.claude
NS=$(mktemp -d /tmp/ccf-ns.XXXX)
HOME="$D/home" TMUX_TMPDIR="$NS" SCREENDIR="$NS" \
  "$D/bin/agent" --hub http://127.0.0.1:18787 --token "$TOKEN" --screen-preview=false
```

浏览器打开 `http://127.0.0.1:18787/`，用 `dev` 和上面打印的密码登录。远程开发机可用 `ssh -L 18787:127.0.0.1:18787` 转发后在本地浏览器访问。

说明：

- 端口被占用时 `serve` 会报 `bind: address already in use`；随便换一个空闲端口即可。
- Agent 的 `--hub` 接受 `http://`/`https://`/`ws://`/`wss://`，会自动补 `/ws/agent`。
- 数据目录里会生成 `config.json`（用户、角色、token 哈希）、`fleet.db`（SQLite：审计/活动/录像索引/事件/推送）和 `audit.jsonl`（冷备份）。查审计可直接读 `audit.jsonl` 或 `sqlite3 "$D/data/fleet.db" 'select * from audit'`。开了录制还会有 `recordings/`。
- 隔离 `TMUX_TMPDIR`/`SCREENDIR` 后，agent 看到的是**空的**独立 tmux/screen 命名空间（只有你在同样环境变量下新建的 `ccf-test-` 会话），不会碰到用户真实会话；隔离 `HOME` 让 `hooks install`、rec-spool、RustDesk 探测都落在临时目录。想测录制 / 事件时再去掉 `--record=false` 并在隔离的命名空间里建 `ccf-test-` 会话。
- 事件口默认用随机端口，多个本地 agent 不会冲突；同一 HOME 下 hook 归先启动的那个 agent，隔离 HOME 即可各用各的。
- 用完 `Ctrl-C` 停掉两个进程，删除 `$D`、`$NS` 即可。

### 3.3 常用 Hub 子命令

```sh
hub user add <user> [--admin] [--random] --data DIR   # 新建用户，--admin 建为管理员
hub user list --data DIR
hub user passwd <user> [--random] --data DIR    # 改密码，结束其所有登录
hub user role <user> admin|user --data DIR      # 改角色
hub user disable|enable <user> --data DIR        # 停用 / 启用（停用后登录像密码错误）
hub user del <user> --data DIR                  # 删除用户及其全部机器
hub agent list [<user>] --data DIR
hub agent revoke <user> <machine> --data DIR    # 运行中的 Hub 2 秒内断开该机器
```

`serve` 的开关（默认值取自源码 `cmd/hub/main.go`）：

```sh
hub serve --listen 127.0.0.1:8787 --data DIR [--dist DIR] [--trusted-proxy CIDR]...
          [--tls-cert FILE --tls-key FILE]
          [--record=false]                 # 全局关闭会话录制（默认开）
          [--recording-retention DAYS]      # 删除早于 N 天的录像段（默认 0=永久）
          [--low-space-gb N]                # 剩余空间低于 N GiB 标记 low（默认 20）
          [--event-retention DAYS]          # 删除早于 N 天的事件（默认 90，0=永久）
          [--push=false]                    # 关闭 Web Push（默认开）
          [--push-allow-private-endpoints]  # 仅开发/测试：放行回环推送端点（生产永不开）
```

> 角色（admin/user）与禁用（disabled）存在 `config.json`（见 [ARCHITECTURE §9.1/§12](ARCHITECTURE.md)）：用 `user add --admin` 建管理员，或 `user role` / `user disable` 调整；管理员也能在网页管理面改。

`--data` 可放在位置参数前后。完整用法：`cc-fleet-hub --help`，或见 [PROTOCOL.md §3](PROTOCOL.md#3-hub-命令行与数据)。

---

## 4. 测试

### 4.1 命令

```sh
go test -short ./...              # 只跑单元测试（集成测试用 testing.Short() 跳过），约 10 秒
go test -short -race ./...        # 同上，开竞态检测——提交前必跑
go test -race -count=1 -run Integration ./internal/control/   # 真实 tmux/screen 的会话生命周期集成测试
gofmt -l .                        # 应无输出
go vet ./...
```

> 注意：`go test ./...`（不加 `-short`）会跑全部集成测试，它们会在本机真实创建 `ccf-test-` 会话，并且只对这些会话做预览截屏（见 [§5.2](#52-测试如何保证不碰用户会话)）。

### 4.2 各包测试覆盖重点

| 包 | 文件 | 覆盖重点 |
|---|---|---|
| `internal/hub` | `hub_test.go` | 用真 `httptest` 服务器 + 假 agent（gorilla 客户端）端到端测：未登录 401、登录与限速、无用户时拒绝登录、错误 token、RPC 转发、终端中继、`term.open` 失败、Origin 拒绝、吊销即断开、同名重连踢旧连接、读超时、静态文件与安全头、token 存储、大段粘贴分块、登录结束 / 过期关闭终端、只读终端忽略 resize、trusted-proxy 下的客户端 IP、默认忽略转发头、损坏配置只记一次日志、**多用户隔离**、网页 / CLI 改密码、删除用户、机器增删 API、旧配置迁移、`/dl/`、网页与 CLI 并发写配置、探测审计与隐藏路由。`TestMain` 把 bcrypt cost 降到最小以加速 |
| `internal/agent` | `agent_test.go` | 假 Hub + 假 Backend：URL 规范化、抖动、协议（hello、sessions、RPC）、重连、终端流、断线清理流 |
| | `review_test.go` | 评审补充：401 退避、`term_close` 先于 `term.open`（墓碑）、注册时竞态、墓碑上限、只读流忽略 resize、tmux 只读 argv 改写 |
| | `integration_test.go` | 真实 tmux/screen：经 Agent 打开终端并交互；tmux 只读 attach 不改窗口尺寸 |
| `internal/control` | `control_test.go` | screen `stuff` 转义、按键映射完整性、UTF-8 安全分块、`~` 展开、名字校验 |
| | `integration_test.go` | 真实 tmux/screen 生命周期：创建（带命令）、重名拒绝、非法名拒绝、快照、发现（cwd、预览）、发送、重命名、结束 |
| `internal/discover` | `parse_test.go` | Linux / macOS 的 `ps` 解析、前台进程与 AI CLI 识别、tmux / `screen -ls` 解析、去 ANSI、末行、尾部行、会话 ID 解析 |
| | `vt_test.go` | VT 模型渲染（含宽字符）、screenrc 解析 |
| | `dump_manual_test.go` | 手动调试：`CCF_DUMP=1 go test -run TestManualDump -v ./internal/discover/` 打印本机发现结果（`CCF_NOSP=1` 关闭 screen 预览）——**在有用户会话的机器上必须加 `CCF_NOSP=1`** |
| `internal/record` | `spool_test.go`、`tmuxparse_test.go`、`direct_test.go` | spool 续传 / 边界 / 截断、`%output` 解析、direct 文件交接；`namespace_test.go` 的 `TestMain` 隔离 `TMUX_TMPDIR`/`SCREENDIR`；`integration_test.go` 真实 tmux/screen 录制（只碰 `ccf-test-`） |
| `internal/events` | `event_test.go`、`install_test.go`、`server_test.go`、`table_test.go` | 事件口 HTTP、hook/notify **幂等**安装（追加不覆盖、写前备份）、状态机、Claude/Codex 事件解析 |
| `internal/sys` | `parse_test.go`、`handlers_test.go`、`kill_unix_test.go`、`integration_linux_test.go` | ps/指标解析、RPC 处理、kill 语义（只对自己 spawn 的子进程） |
| `internal/fileops` | `fileops_test.go`、`git_test.go`、`tail_test.go` | 文件读写 / 删改移、git 状态、tail 流——均在 `t.TempDir()` 内 |
| `internal/fwd` | `fwd_test.go` | 端口转发反代请求 / 响应缓冲、体积上限 |
| `internal/rustdesk` | `parse_test.go` | 设备 id / 版本解析（`Setenv("HOME")` 隔离配置路径） |
| `internal/hub`（新增） | `admin_test.go`、`eventdedup_test.go`、`push_events_test.go`、`update_test.go`、`forward_test.go`、`tail_test.go`、`store_cjk_test.go` | 管理面鉴权与隔离、事件按 id 去重、推送触发 / 节流、更新下发与 VERSION 比对、端口转发、file.tail 中继、SQLite 中文存取 |
| `cmd/ccf-sign` | `main_test.go` | manifest 生成 / 签名与 agent 侧验签字节一致 |

前端没有自动化测试；改动后用 `node --check` 做语法检查，再在桌面浏览器和手机上手动走一遍（见 [§8](#8-前端约束)）。

---

## 5. 测试安全规则

> [!CAUTION]
> **按“开发机上有人正在工作”来写测试。** 开发机上可能同时运行着正式的 Hub、Agent，以及**正在使用的 tmux / screen 会话**。任何误操作都会直接破坏别人的工作。以下规则没有例外。

### 5.1 规则

1. **只能操作 `ccf-test-` 前缀的会话。** 测试中新建的 tmux/screen 会话必须以 `ccf-test-` 开头；任何发送输入、重命名、结束、attach、**录制观察** 的操作只能指向这类会话。集成测试里的 `mustTest()` 会拒绝非测试会话——新写的测试也要走同样的检查。**绝不 send/kill/rename/attach 用户真实 screen 会话。**
2. **禁止对 screen 执行 `hardcopy`**（`screen -X hardcopy`）：它会在用户的 display 上闪提示，且中文会乱码。需要画面内容请用 `discover.ScreenCapture`。
3. **禁止在用户会话上执行 `screen -Q`**（会在用户终端弹消息）、`screen -X stuff`（等于替用户打字）、`screen -X quit` / `tmux kill-session`（结束会话）、`screen -X log on`（闪提示）。
4. **只读命令可以随便用**：`screen -ls`、`tmux ls`、`ps`。
5. **临时 / 压测 agent 必须三者齐隔离 `HOME` + `TMUX_TMPDIR` + `SCREENDIR`**：
   - `TMUX_TMPDIR`/`SCREENDIR` 指向独立临时目录 → agent 看到的是空的 tmux/screen 命名空间，发现 / 录制都碰不到用户真实会话（`internal/{record,agent,control}/namespace_test.go` 的 `TestMain` 已这样做；临时目录要短，否则 screen socket 路径超长）；
   - `HOME` 指向临时目录 → `hooks install` 写的是临时 `~/.claude`、`~/.codex`，rec-spool、RustDesk 探测也落在临时目录，不污染真实配置。
   只缺其一都不够：只隔离命名空间仍会写真实 `~/.claude`；只隔离 HOME 仍会录到真实会话。
6. **测试服务器只听 `127.0.0.1` + 临时目录**：本地 Hub 用 `--listen 127.0.0.1:<端口>`、`--data <临时目录>`，不要监听 `0.0.0.0` 或公网，不要占用生产的 8787；本地开发建议 `--record=false --push=false`（§3.2）。
7. **绝不碰 `/opt/cc-fleet` 与 `/var/lib/cc-fleet-hub`，不动生产服务**：不要重启 `cc-fleet-hub` 系统服务和本机 `cc-fleet-agent` 用户服务，不改这两个目录、nginx 配置——发布时除外（见第 10 节）。
8. 本地起 Agent 时加 **`--screen-preview=false`**，避免对用户的 screen 会话做截屏。
9. **`proc.kill` 只测自己 spawn 的子进程**：测试里先 spawn 一个自己的子进程再 kill，绝不对任意 pid 发信号。**文件类测试只在 `t.TempDir()` 内**读写删，不碰真实用户文件。
10. 测试结束后确认没有残留：`screen -ls | grep ccf-test-`、`tmux ls 2>/dev/null | grep ccf-test-` 应为空（在隔离命名空间里跑的测试已自动随临时目录清掉）。

### 5.2 测试如何保证不碰用户会话

- 集成测试的发现逻辑都带 `discover.Options{PreviewOnly: ...}`，只对 `ccf-test-` 会话做预览截屏
  （`internal/control/integration_test.go` 的 `isTestName`、`internal/agent/integration_test.go` 的 `testBackend`）。
  新写的测试如需起 Agent 或调用 `Discover`，必须沿用这两个过滤器。
- `internal/{record,agent,control}/namespace_test.go` 的 `TestMain` 把 `TMUX_TMPDIR`/`SCREENDIR` 指向临时目录，
  让测试跑在独立的 tmux/screen 命名空间里——即便本机有生产 agent 在录制，也不会与测试的 `ccf-test-` 会话互相干扰。
- 所有会修改状态的调用前都经过 `mustTest`，非 `ccf-test-` 会话直接让测试失败。
- 录制同样只观察 `ccf-test-`：`internal/record` 的集成测试在隔离命名空间里建 `ccf-test-` 会话再录制。
- `screen -X hardcopy` 已从代码中移除，不要重新引入。

---

## 6. 契约变更流程

`internal/proto/proto.go` 是线上契约（Agent↔Hub 消息、RPC 方法与参数、浏览器↔Hub 的 HTTP/WS 结构、名字规则）的唯一权威定义，[PROTOCOL.md](PROTOCOL.md) 是它的文字版。

1. **先改契约，再写实现。** 并行开发时由主会话先改 `proto.go` + `PROTOCOL.md` 并提交，其他人按新契约开发。
2. **`proto.go` 与 `PROTOCOL.md` 在同一个提交里同时修改**，内容逐项对应（字段、默认值、错误语义、HTTP 状态码）。
3. 名字规则等常量在前端有镜像（`web/static/js/util.js` 的 `NAME_RE`、`MACHINE_NAME_RE`、`USER_RE`、`MIN_PASSWORD_LEN`），改 proto 时一起改。
4. 兼容性：已部署的 Agent 不会自动升级。优先做**向后兼容**的变更（新增可选字段、新增方法 / 消息类型；双方对未知消息类型都只记日志不断线）。不兼容的变更要提升 `proto.Version`，并在 Hub 侧处理旧版本。
5. 只有实现细节（不影响线上格式）的改动不需要改 PROTOCOL.md，但若改变了对外可观察的行为（如 attach 命令、超时），也要同步文档。

---

## 7. 新增 RPC 方法的步骤

有两条路径，视方法归属：**会话类方法**走 `agent.Backend`（§7.1），**系统控制类独立功能包**走 `rpcm4` 注册表（§7.2）。

### 7.1 会话类方法（经 Backend，如 `session.foo`）

1. **proto**（`internal/proto/proto.go`）：加 `MethodSessionFoo = "session.foo"` 常量、参数 / 结果结构体；用户可直接调用的方法加入 `UserMethods` 白名单。同时更新 `PROTOCOL.md` 的 RPC 方法表（第 6 节流程）。
2. **control**（`internal/control/`）：实现 `Foo(ctx, p)`，tmux 与 screen 分别处理；先 `resolve()` 校验会话存在；外部命令一律经 `run`（即 `discover.Run`，带超时、清理环境、错误里带 stderr）。注意第 12 节的 tmux / screen 坑。Windows ConPTY 后端在 `backend_windows.go` 对应实现。
3. **agent**（`internal/agent/`）：`Backend` 接口加方法；各平台 Backend 实现；`conn.call()` 的 `switch` 加分支（`decode` 参数 → 调 Backend → 改变会话状态的操作调用 `c.triggerRefresh()`）；测试里的 `fakeBackend` 同步实现。
4. **hub**：通过 `/api/machines/{name}/call` 转发的方法只需在 `proto.UserMethods` 里——Hub 不认识的方法一律 400 `method not allowed`。像 `term.open` 这种不允许前端直接调用的方法**不要**加入白名单，而是给 Hub 新增专门的 handler。
5. **前端**：用 `api.js` 的 `call(machine, 'session.foo', params)`；错误用 `errMsg(e)` 展示；遵守第 8 节的约束；新增静态文件要加进 `sw.js` 的 `ASSETS` 并提升缓存版本。
6. **测试**：
   - `internal/control`：纯函数单测 + 集成测试（只用 `ccf-test-` 会话，经 `mustTest` 检查）；
   - `internal/agent`：用 `fakeBackend` 测分发与 `resp`；
   - `internal/hub`：方法在白名单内可转发、跨用户不可调用、审计记录正确；
   - 跑 `go test -short -race ./...` 和相关集成测试。

### 7.2 功能包方法（经 rpcm4，如 M4 的 `sys.*`/`file.*`）

把一类系统控制能力做成**独立包**，不让 agent 包依赖它、也不让它依赖 agent 包（靠 `internal/rpcm4` 解耦，见 [ARCHITECTURE §16](ARCHITECTURE.md)）：

1. **proto**：同上加常量 / 结构体；用户可调的加入 `UserMethods`（`fwd.http` 这类仅 hub 内部调用的**不要**加）。
2. **新功能包**（如 `internal/foo`）：只依赖 `internal/{rpcm4,proto}`（及 `discover`/`control` 工具）。在包的 `init()` 里 `rpcm4.Register(proto.MethodFoo, handleFoo)`；`handleFoo(env rpcm4.Env, params json.RawMessage) (any, error)` 里 `json.Unmarshal` 参数、干活、返回结果结构体。
   - 需要 agent→hub 字节流（像 `file.tail`）时用 `env.OpenStream(id)` 拿 `rpcm4.Stream`，起 goroutine 写它，`env.Context()` / `Stream.Context()` 被取消时停流。
   - 改变会话的操作调 `env.TriggerRefresh()`。
3. **装载**：在 `internal/agent/m4.go` 的空导入块里加 `_ "ccfleet/internal/foo"`，使其 `init()` 注册生效（`callM4` 会经 `rpcm4.Lookup` 找到）。**不改 agent 的 `switch`**。
4. **hub**：用户可调的方法同 §7.1 第 4 步（在 `UserMethods` 里即可经 `/api/call` 转发，管理员带 `owner`）；需要专门反代 / 流端点的（`/fwd/`、`/ws/tail`）在 hub 另写 handler。
5. **前端 / 测试**：同 §7.1；功能包自带单测（纯函数 + 处理器），涉及进程 / 文件的遵守第 5 节（`proc.kill` 只杀自己 spawn 的子进程、文件只在 `t.TempDir()`）。

---

## 8. 前端约束

### 8.1 CSP 与无构建

- CSP 为 `script-src 'self'`（无 `'unsafe-inline'`、无 `'unsafe-eval'`）：
  - **不能有内联 `<script>`**，不能用 `onclick="…"` 这类内联事件属性，不能用 `eval` / `new Function`；
  - 事件一律在 JS 里 `addEventListener`，或通过 `util.js` 的 `h(tag, {onclick: fn})` 绑定（它调用的是 `addEventListener`）；
  - 不能引用外部 CDN 的脚本、字体、样式；第三方库放进 `web/static/vendor/`。
- `style-src` 允许 `'unsafe-inline'`，可以设置 `element.style`。
- `connect-src` 只允许同源 HTTP 与同源 `ws(s)://`。
- **无构建**：原生 ES module，浏览器直接加载；不引入 npm 依赖、打包器、TypeScript、JSX。所有请求用**相对路径**（`api/...`、`ws/term`），以便 Hub 挂在子路径下也能工作。
- 用户可见的文案用简体中文；代码注释用英文。

### 8.2 手机适配要点

- 页面高度跟随 `visualViewport`（软键盘弹出时终端不被遮挡），`index.html` 的 viewport 含 `viewport-fit=cover, interactive-widget=resizes-content`，CSS 用 `env(safe-area-inset-*)` 处理刘海与底部横条。
- 快捷键栏按钮在 `mousedown` 时 `preventDefault()`，点击后恢复原焦点——否则软键盘会收起。
- Ctrl 粘滞键要同时兼容 `beforeinput` 和输入法（`input` 事件兜底）。
- 小屏默认字号 12（≥ 600px 为 14），用户可调并持久化在 `localStorage`（`ccf.` 前缀）。
- 轮询在页面隐藏（`document.hidden`）时暂停，重新可见时恢复。
- 以 `(pointer: coarse)` 判断触屏，触屏设备不自动聚焦终端（避免一进页面就弹键盘）。
- 至少在 iOS Safari（含“添加到主屏幕”的独立窗口模式）和 Android Chrome 上实测：登录、总览、新建会话、终端输入、快捷键、快照模式、横竖屏切换。

### 8.3 Service Worker 缓存版本

`web/static/sw.js` 采用网络优先、缓存兜底。**改动任何静态文件后，把 `CACHE` 常量的版本号加一**（当前为 `ccf-static-v2`）；新增静态文件时同时加入 `ASSETS` 列表。激活时会删除旧版本缓存。`sw.js` 永远不能缓存 `api/` 和 `ws/`。

---

## 9. 代码风格

- **gofmt**：所有 Go 代码必须 `gofmt` 过（`gofmt -l .` 无输出），提交前再跑 `go vet ./...`。
- **注释用英文**：Go 与 JS 的代码注释、标识符、commit message 用英文；用户可见的界面文案、安装脚本与 Agent 部分面向用户的日志提示可以用中文。
- **错误信息**：
  - Go 错误用小写开头、不加句号，用 `fmt.Errorf("...: %w", err)` 包装并保留上下文；外部命令的错误带上截断后的 stderr（`discover.Run` 已处理）；
  - 跨边界返回给用户的错误要**人类可读**（RPC 统一 `resp.ok=false, error="…"`）；
  - 涉及安全的错误不泄露细节：登录失败一律 `invalid username or password`，别人的机器一律 `unknown machine`；
  - Hub 日志统一前缀 `hub: `，Agent 日志统一前缀 `agent: `。
- 并发：共享状态用互斥锁保护，写 WebSocket 必须经过各自的写锁；新代码要在 `-race` 下通过。
- 外部命令必须带超时（`discover.Run` 默认 5s），并使用 `CleanEnv()` 去掉 `TMUX`/`STY` 等环境变量。

---

## 10. 发布流程

生产布局：Hub 二进制 `/opt/cc-fleet/bin/cc-fleet-hub`，安装包目录 `/opt/cc-fleet/dist`（公开在 `/dl/`），数据 `/var/lib/cc-fleet-hub`，系统服务 `cc-fleet-hub`。

### 10.1 build-dist.sh 的产出

`scripts/build-dist.sh "$OUT"` 内部 `CGO_ENABLED=0 GOTOOLCHAIN=local`、`-trimpath`、`-ldflags "-s -w -X ccfleet/internal/agent.Version=$ver"`（`$ver` = `git describe --always --dirty`），产出：

- **7 个 agent 二进制**：`cc-fleet-agent-{linux,darwin,windows}-{amd64,arm64}`（windows 为 `.exe`）和 `cc-fleet-agent-android-arm64`；
- `cc-fleet-hub-linux-{amd64,arm64}`，以及给新服务器用的安装包 `cc-fleet-hub-linux.tar.gz`；
- `install.sh`、`install.ps1`；
- **`VERSION`**：Hub 从 `--dist/VERSION` 读当前发布版本，与 agent hello 里的 `agent_version` 比对来决定是否推送更新（[ARCHITECTURE §18](ARCHITECTURE.md)）；
- **`manifest.json`**：由 `cmd/ccf-sign -gen` 扫描 dist 里的 agent 产物生成（键 `"<os>/<arch>"`、各自 SHA-256）；存在发布私钥时用 **Ed25519 签名**（对 `sig=""` 的规范 JSON），否则写**未签名** manifest 并告警（agent 会拒绝未签名的，是安全兜底不是可发布状态）。
  - 私钥位置：`CCF_RELEASE_KEY` 环境变量，否则默认 `.deploy-backups/release-ed25519.key`（**gitignore，绝不入库、绝不打印**）；私钥**不会**被拷进 dist。
  - 与之配对的**公钥**编译进 agent（`agent.UpdatePublicKey`）；换 key 必须同时更新这个编译常量，否则存量 agent 验签失败、不再自动更新。

```sh
cd ~/cc-fleet
export PATH="$HOME/.local/go/bin:$PATH" GOTOOLCHAIN=local

# 0) 发布前：工作区干净、测试通过
git status --short
go test -short -race ./...

# 1) 构建到临时目录
OUT=$(mktemp -d /tmp/ccf-dist.XXXX)
scripts/build-dist.sh "$OUT"
ls -l "$OUT"   # 核对 6 个 agent + hub + VERSION + manifest.json（且日志里是 "signed"，不是 UNSIGNED）
```

> **windows agent 构建失败不要被忽略。** 脚本对 windows 用 `|| true` 跳过失败（历史上 `internal/sys` 未 windows 可编译时如此），
> 现在 Windows agent 已落地，正常发布应产出 `cc-fleet-agent-windows-{amd64,arm64}.exe`。看到 `WARNING: windows/... build failed` 要当成回归排查，
> **不要**用 `| head` / `| tail` 之类管道截断脚本输出把这条告警吞掉（§13.2）。

### 10.2 部署

```sh
# 2) 备份当前版本（用于回滚）
cp -a /opt/cc-fleet/bin/cc-fleet-hub /opt/cc-fleet/bin/cc-fleet-hub.prev
rm -rf /opt/cc-fleet/dist.prev && cp -a /opt/cc-fleet/dist /opt/cc-fleet/dist.prev

# 3) 替换 Hub 二进制（先写新文件再 rename，避免覆盖正在运行的可执行文件）
install -m 0755 "$OUT/cc-fleet-hub-linux-amd64" /opt/cc-fleet/bin/cc-fleet-hub.new
mv -f /opt/cc-fleet/bin/cc-fleet-hub.new /opt/cc-fleet/bin/cc-fleet-hub

# 4) 更新 dist：拷 agent 二进制、install.sh/.ps1、VERSION、manifest.json —— 但绝不把 hub 二进制放进 dist（dist 公开下载）
install -m 0755 "$OUT"/cc-fleet-agent-* "$OUT/install.sh" "$OUT/install.ps1" /opt/cc-fleet/dist/
install -m 0644 "$OUT/VERSION" "$OUT/manifest.json" /opt/cc-fleet/dist/

# 5) 重启 Hub
sudo systemctl restart cc-fleet-hub
```

> **VERSION 与二进制必须一起更新。** Hub 一旦读到新的 `VERSION`，就会向所有版本不符的在线 agent 推送更新；
> 若此时 `/dl/` 里还是旧 manifest / 旧二进制，agent 验签或版本比对会反复失败。顺序上先把 agent 产物 + manifest + VERSION 一起就位再重启 Hub。

### 10.3 验证

```sh
systemctl status cc-fleet-hub --no-pager
journalctl -u cc-fleet-hub -n 50 --no-pager      # 应看到 listening，以及各 agent 重新 connected
curl -s -o /dev/null -w '%{http_code}\n' https://fleet.example.com/api/me          # 401（未登录）
curl -s -o /dev/null -w '%{http_code}\n' https://fleet.example.com/dl/install.sh   # 200
curl -s https://fleet.example.com/dl/VERSION                                        # 新版本号
curl -s https://fleet.example.com/dl/manifest.json | head -c 200                    # 有 "sig" 字段（已签名）
curl -sI https://fleet.example.com/ | grep -i content-security-policy              # CSP 含 wss://，不含 ws://
```

然后在手机上：登录 → 总览能看到在线机器 → 打开一个 `ccf-test-` 会话的终端并输入 → 关闭。
注意：Hub 重启会清空内存中的登录会话，**所有用户需要重新登录**；Agent 会在退避后（通常数秒内）自动重连。审计 / 事件 / 录像索引在 `fleet.db`，重启不丢。

改了前端的发布，还要确认 `sw.js` 的缓存版本已提升，否则已安装 PWA 的用户第一次打开可能还是旧页面。

**Agent 自动更新**：存量 agent 不再需要手动升级——重连后 hub 比对 `VERSION` 推送 `update` 帧，agent 验签 manifest、校验 SHA-256、原子自替换后退出，由服务管理器在新二进制上重启（[ARCHITECTURE §18](ARCHITECTURE.md)）。
发布后观察 `journalctl -u cc-fleet-hub` 里各 agent 的版本是否收敛。仍可手动重跑安装脚本（重复执行即升级，Windows 用 `install.ps1`）作为兜底：

```sh
( . ~/.config/cc-fleet/agent.env; curl -fsSL "$CCF_HUB/dl/install.sh" | CCF_HUB="$CCF_HUB" CCF_TOKEN="$CCF_TOKEN" sh )
```

### 10.4 回滚

```sh
mv -f /opt/cc-fleet/bin/cc-fleet-hub.prev /opt/cc-fleet/bin/cc-fleet-hub
rm -rf /opt/cc-fleet/dist && mv /opt/cc-fleet/dist.prev /opt/cc-fleet/dist
sudo systemctl restart cc-fleet-hub
```

- 恢复 `dist.prev` 会把 `VERSION` 也退回旧值，agent 随之回滚到旧二进制（版本比对驱动，无需手动）。
- `config.json` 的格式在当前版本间兼容（旧格式会被自动迁移，但**新格式不能被迁移前的旧版本读取**）。如果某次发布改变了配置格式，发布前额外备份 `/var/lib/cc-fleet-hub/config.json`，回滚时一并恢复。
- `fleet.db` 的 schema 迁移是**加法式**（`CREATE ... IF NOT EXISTS`、守卫过的 `ADD COLUMN`），回滚到旧 hub 一般能继续读写（旧版只是不碰新表 / 新列）；但若某次发布引入了旧版无法处理的结构，发布前额外备份 `fleet.db`（连 `-wal`/`-shm`）。
- 回滚后同样按 §10.3 验证。

---

## 11. 多 agent 并行开发的协作约定

本项目习惯用“主会话 + 多个并行开发 agent + 集成测试 agent + 代码评审”的方式推进：

1. **先定契约**：主会话先写好 `internal/proto/proto.go` 与 `docs/PROTOCOL.md` 并提交。开发 agent 不改 proto；发现契约不够用就在报告里提出，由主会话统一修改。
2. **按目录分工，互不重叠**，例如：
   - 机器端：`internal/discover`、`internal/control`、`internal/agent`、`cmd/agent`
   - 机器端功能包（经 `rpcm4` 解耦，可独立开发）：`internal/record`、`internal/events`、`internal/sys`、`internal/fileops`、`internal/fwd`、`internal/rustdesk`
   - 中枢：`internal/hub`、`cmd/hub`
   - 前端：`web/`
   - 部署 / 发布：`deploy/`、`scripts/`、`cmd/ccf-sign`
   - 文档：`docs/` 下各自负责的文件
   每个 agent 只改自己的目录，各自带单测（Hub 用假 agent、Agent 用假 Hub / 假 Backend、功能包用 `rpcm4` 假 Env，不必等对方完成）。
3. **公共约束写进每个 agent 的 prompt**：第 5 节测试安全规则、只用 `127.0.0.1`、不动生产服务、不 commit。
4. **集成测试**：由单独的测试 agent 在本机起 Hub + Agent（临时数据目录、`--screen-preview=false`），按验证清单把端到端流程走一遍，失败项退回对应模块修复。
5. **评审**：用 `/code-review` 对整体改动做一次评审，修掉确认的问题后再由主会话提交 git commit。

---

## 12. 常见坑

以下都是实测踩出来的，代码里只看得到“怎么做”，看不出“为什么不能改回简单做法”。修改相关代码前先读这里和 [ARCHITECTURE.md](ARCHITECTURE.md) 对应章节。

1. **screen 的 `hardcopy` 不能用来取画面**：screen 4.09 对宽字符只写低字节（`中` → `-`），不可恢复。改用 `discover.ScreenCapture`：以窗口**当前尺寸**临时 `screen -x` 一个隐形 display，读整屏重绘，用内置 VT 模型渲染。已在真实用户会话上验证：窗口尺寸不变，其他 display 收到 0 字节。
2. **不能用 `screen -Q info` 查窗口尺寸**：会在用户终端上弹消息。改为对窗口进程的 tty 只读打开后做 `TIOCGWINSZ`。
3. **截屏的保护措施一个都不能删**：窗口尺寸不一致不截、状态行多给一行、`autodetach off` 时不截 Detached 会话（否则挂断最后一个 display 会结束会话）、事后复查尺寸并进入拒绝名单。
4. **tmux 会话名不能含 `.` 和 `:`**：tmux 会把 `.` 改成 `_`，并把 `.`、`:` 当窗口 / 窗格分隔符。新建与重命名都用 `proto.NameRe` 校验；tmux target 一律写 `=<name>`（精确匹配）或 `=<name>:`（活动窗格）。
5. **`tmux send-keys` 会吞掉参数末尾的 `;`**（当作命令分隔符）：末尾分号用 `send-keys -H 3b` 发送；文本用 `-l --` 按字面发送。
6. **screen `stuff` 的参数会被解析**：`\`、`^`、`$` 必须转义；按 256 字节分块，不能切断 UTF-8。
7. **只读 tmux attach 用 `-f read-only,ignore-size`**（tmux ≥ 3.2），否则手机窄屏会把用户电脑上的窗口缩小。
8. **Agent 的 systemd 用户服务必须 `KillMode=process`**：tmux server、screen 会话由 Agent 拉起，位于同一个 cgroup；默认 KillMode 下重启 Agent 会杀掉用户的所有会话。macOS launchd 对应 `AbandonProcessGroup`。
9. **Agent 启动后必须清除 `CCF_TOKEN` 环境变量**：否则 token 会出现在 Agent 新建的每个用户 shell 里。
10. **`term_close` 可能先于 `term.open` 完成到达**：靠墓碑机制防止孤儿 attach 进程，修改终端流代码时不要绕开它；`term.open` 的读循环必须在 `resp` 发出之后才启动。
11. **浏览器拿不到 WebSocket 握手失败的状态码**：所以 `/ws/term` 的业务失败一律“握手成功 + exit 帧”；只有 401/403/400 在握手前返回。
12. **Hub 读 Agent 帧时绝不能阻塞**：浏览器跟不上就断开该终端，而不是让 Agent 的读循环等它。
13. **Hub 重启会让所有人重新登录**：登录会话只在内存里。
14. **改了前端必须重新构建 Hub 并提升 `sw.js` 缓存版本**：前端是 embed 进二进制的。
15. **401 时 Agent 等 5 分钟再重试**，不要改成立即退出：systemd 会立刻把它拉起，形成重启循环。
16. **录制观察者绝不能写会话**：tmux 录制用只读控制模式客户端（`tmux -C attach -r`），只读 stdout；screen 录制用隐形 display 并跟踪尺寸。发现逻辑要按 `client_flags` 含 `control-mode` 把录制客户端排除在 `Attached` 之外，否则会把会话误判为“有人在看”。
17. **事件 hook 的 `SessionStart`/`UserPromptSubmit` 绝不能往 stdout 写**：输出会被 Claude 当上下文注入。hook 一律 exit 0、日志走 stderr；`hooks install` 必须幂等、追加而非覆盖已有 hook，写前备份。
18. **离线事件靠唯一 id 去重**：agent 每事件一个唯一 id、落盘 spool、收到 `event_ack` 才推进；hub `ON CONFLICT(owner,machine,evid) DO NOTHING` 幂等入库。改相关代码别破坏“至少一次 + 幂等”这对组合，也别给 id 为空的旧事件加进去重索引（用部分唯一索引排除，§13.1）。
19. **agent 自动更新只信编译进二进制的公钥**：验签失败 / SHA-256 不符 / 缺本平台 artifact 一律放弃，绝不应用未验证的二进制。换发布 key 要同时更新 `agent.UpdatePublicKey`，否则存量 agent 全部停更。
20. **交叉编译失败不要被管道吞掉**（§13.2）：`build-dist.sh` 对 windows 用 `|| true`，排查时别再用 `| head`/`| tail` 截断输出把 `WARNING: ... build failed` 盖掉。

---

## 13. 跨平台与 SQLite 注意事项

### 13.1 SQLite 迁移写法

`fleet.db` 的建表与迁移在 `internal/hub/store.go`。表结构见 [ARCHITECTURE §13](ARCHITECTURE.md#13-sqlite-存储模型fleetdb)。写迁移遵循：

- **建表一律 `CREATE TABLE IF NOT EXISTS` / `CREATE INDEX IF NOT EXISTS`**，整段 schema 可重复执行。
- **`ALTER TABLE ... ADD COLUMN` 在 SQLite 里不是幂等的**（重复执行会报 duplicate column）：加列前用 `pragma_table_info` 守卫。现成例子 `hasColumn(table, col)`：

  ```go
  // SELECT name FROM pragma_table_info(?) 枚举列，命中才算已存在
  if has, _ := d.hasColumn("events", "evid"); !has {
      d.sql.Exec(`ALTER TABLE events ADD COLUMN evid TEXT`)
  }
  ```

- **去重 / 唯一约束用 `ON CONFLICT`**：插入走 `INSERT ... ON CONFLICT(...) DO NOTHING`（事件去重）或 `DO UPDATE SET ...=excluded.x`（`meta`、`push_subs` 的 upsert）。
- **要排除部分行时用部分唯一索引**：`CREATE UNIQUE INDEX ... ON events(owner,machine,evid) WHERE evid <> ''`，让没有 id 的旧事件不参与去重、与新 agent 并存。
- 连接：DSN 开 `journal_mode(WAL)` + `busy_timeout(5000)`，`SetMaxOpenConns(1)` 串行化单写者，避免 WAL 下 `database is locked`。`fleet.db` 及 `-wal`/`-shm` 都 chmod 0600。
- 新迁移要有测试（`internal/hub/*_test.go` 用临时目录开库跑一遍 `migrate()`，并验证“再次打开已存在的库”不报错——模拟升级路径）。

### 13.2 Windows 与交叉编译

- **按 build tag 分文件**，不要在一个文件里用 `runtime.GOOS` 分支塞平台专属 syscall。现有拆分：agent 的 `backend_{unix,windows}.go`、`term_{unix,windows}.go`、`update_{unix,windows}.go`、`rec_raw_{linux,darwin,windows}.go`、`conpty_windows.go`、`winsession_windows.go`；`internal/sys` 的 `collect_{linux,darwin,windows}.go`、`kill_{unix,windows}.go`；`internal/discover/screencap_windows.go`、`internal/record/screen_windows.go`。入口统一 `agent.PlatformBackend`。
  - 用 `//go:build unix` 覆盖 Linux+macOS 共用代码，`//go:build windows` 覆盖 Windows；POSIX 信号、PTY、ioctl 这类只在 unix 文件里 import `golang.org/x/sys/unix`，windows 文件里 import `.../windows`。
- **交叉编译要对每个目标实际编译验证**，不只 `go build`（默认只编当前平台）：

  ```sh
  export GOTOOLCHAIN=local CGO_ENABLED=0
  for t in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do
    GOOS=${t%/*} GOARCH=${t#*/} go build ./cmd/agent || echo "FAILED $t"
  done
  # 只检查编译而不出文件：go vet，或 go build -o /dev/null
  ```

- **绝不要用 `| head` / `| tail` 看这类循环的输出**：管道截断会把末尾某个平台的 `FAILED` / 编译器报错吞掉，造成“看起来全过了”。要么让它完整打印，要么把失败收集进变量最后汇总。`build-dist.sh` 对 windows 用 `|| true` + 显式 `WARNING`，是为了不让单平台失败中断整次发布——但那条 WARNING 必须被人看到。
- SQLite（`modernc.org/sqlite`）是纯 Go，`CGO_ENABLED=0` 下六个平台都能交叉编译，不需要目标平台的 C 工具链。
