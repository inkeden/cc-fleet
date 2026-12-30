# cc-fleet 项目文档

> 状态基线：提交 `34cf86f`（2026-12-12）。文中的提交号来自内部开发仓库，公开仓库里查不到。
> 路线图 M1→M6（含阶段 A）已全部开发完成并上线。产品视角（定位、场景、功能清单、路线图）见 [PRODUCT.md](PRODUCT.md)。

## 1. 项目目标与范围

**目标**：一个人管理分散在各地、多数在 NAT 后的多台机器（Linux、Ubuntu、macOS、Windows），每台机器上有多个项目，
screen / tmux 里跑着长进程以及 Claude Code、Codex CLI。项目要做一个自研平台，让用户在一个网页上（尤其是手机上）
统一查看并完全控制这些会话。

**范围**（按里程碑划分，详见 [PRODUCT.md 路线图](PRODUCT.md#5-路线图里程碑已全部上线)）：

- 已交付（全部上线）：M1 骨架、M2 交互与会话管理、多用户与机器自助接入、部署与一键安装；阶段 A（管理员 + 审计 + 全量录制 + SQLite）、M3 Claude/Codex 状态与推送、M4 系统控制、M5 跨平台、M6 收尾。
- 当前待办主要在用户侧（Windows / macOS 真机验收、RustDesk 中继自建），见[待办清单](#9-待办清单)。

**不在范围内**：自研远程桌面、完整远程 IDE、SaaS 多租户（见 [PRODUCT.md 非目标](PRODUCT.md#7-非目标)）。

## 2. 当前状态

| 项 | 状态 |
|---|---|
| 版本 | 提交 `34cf86f`；agent 版本号构建时注入（`-X ...agent.Version`，发布端写入 `dist/VERSION`）；协议 `proto.Version=1` |
| 部署方式 | nginx 反代 → hub `127.0.0.1:8787` |
| 已完成 | M1→M6 + 阶段 A 全部上线：会话总览 / 终端 / 管理、多用户隔离、机器自助接入、管理员 + 审计 + 全量录制、Claude/Codex 状态与 Web Push、系统控制、跨平台（含 Windows）、agent 自动更新、RustDesk 深链、离线事件补报 |
| 平台 | agent：Linux、macOS（amd64 / arm64）、Windows（ConPTY + 服务）；hub：Linux amd64 |
| 存储 | `config.json`（用户、bcrypt 密码哈希、agent token 的 SHA-256 及归属）+ `audit.jsonl`（兼容导入）+ `fleet.db`（SQLite：审计、活动、事件、录像索引 + FTS5、推送订阅、VAPID/meta）+ `recordings/`（asciicast v2，gzip 切分） |
| 验收 | M1/M2 生产公网验收 89 个检查点通过；阶段 A→M6 每阶段均经集成测试 + `/code-review` + 公网验收；录制带宽压测：hub 约 40 路录制下 CPU 约 10%/核、RSS 约 86MB、gzip 约 13x |
| 下一步 | 用户侧验收（Windows / macOS 真机、RustDesk 自建中继）；hub 数据目录备份方案；评估 Passkey / TOTP |

## 3. 里程碑

| 里程碑 | 内容 | 完成情况 | 对应提交 |
|---|---|---|---|
| M0 契约 | 设计稿、接口契约 `PROTOCOL.md` + `internal/proto`、前端 embed 骨架、xterm.js 资源 | 完成 | `b58af8f` |
| M1 骨架 | agent ↔ hub 协议、tmux / screen 发现（含进程树、Claude / Codex 识别）、总览页、快照、登录认证、每机 token、审计日志 | 完成 | `62091cc` |
| M2 交互与会话管理 | PTY 终端中继 + xterm.js、快捷键栏、快速输入、新建 / 重命名 / 结束会话、启动模板、快照降级 | 完成 | `62091cc`、`c7ca9c1`、`49e7b24` |
| 多用户与部署 | 多用户隔离、网页改密码、网页添加 / 吊销机器、`/dl/` 安装分发、`install.sh`、hub systemd 单元、nginx 配置、构建脚本 | 完成 | `ea2ee70` |
| 生产验收 | 公网 89 个检查点验收，修复 3 个低风险问题 | 完成 | `08beecc` |
| 阶段 A | 管理员角色与停用、审计 / 活动查询、会话全量录制与回放 / 全文搜索 / 实时旁观、存储告警、SQLite（含每机录制开关） | 完成 | `2b1cb8d`（契约）、`101b612`、`c453dbd`、`e39f267`、`83ebbd0` |
| M3 | Claude / Codex hooks、状态识别、活动事件、Web Push 与通知内批准；`hooks install --dir` 项目级配置（历史会话一键 resume 规划中，未实现） | 完成 | `239bd6c`（契约）、`56d1974`、`a188b40`、`d9eebe7` |
| M4 | 系统指标、进程与 kill、服务管理、文件浏览 / 编辑 / `tail -f`、端口转发预览（单机、结构化；多机批量命令规划中，未实现） | 完成 | `ce4dadd`（契约）、`a2317a9`、`90a353b` |
| M5 | agent 自动更新（Ed25519 + SHA-256）、Windows ConPTY agent 与服务、`install.ps1`、macOS 实机、移动端打磨 | 完成 | `df7bcc2`（契约）、`72ef6ed` |
| M6 | 离线事件补报（至少一次 + 去重）、RustDesk 集成（设备 id + 深链）、安全复审与录制带宽压测 | 完成 | `e2d2ff6`（契约）、`34cf86f` |

## 4. 时间线

按 `git log`，时间为提交时间（UTC）。

### 2026-12-08：M1 / M2 + 多用户

| 时间 | 提交 | 内容 |
|---|---|---|
| 13:51 | `b58af8f` | docs：设计稿与接口契约；`proto` 包；web embed 骨架 |
| 14:08 | `62091cc` | feat：M1 + M2 的 agent、hub 和移动端 PWA（46 个文件，约 7800 行新增） |
| 14:16 | `c7ca9c1` | fix：端到端集成测试发现的问题。screen hardcopy 预览改为可选，轮询不碰已 attach 的用户 screen；新建会话的环境中清除 `CCF_TOKEN`；screen 会话显示“无预览” |
| 14:47 | `49e7b24` | fix：screen 中文截屏改为隐形截屏 + 宽字符感知的 VT 模型；会话名禁止 `.` 和 `:`；以及代码评审发现的问题（输入大小限制与分块、登出 / 改密码时关闭终端、`--trusted-proxy`、只读流不能 resize、`term_close` 竞态、token 被拒后 5 分钟退避、快照模式按键映射等） |
| 14:56 | `ea2ee70` | feat：多用户 hub、机器自助接入与部署（`install.sh`、hub systemd 单元、nginx 配置、构建脚本；`KillMode=process`） |
| 15:04 | `08beecc` | fix：生产验收发现的问题。审计记录对未知机器的探测、未知 `/api` 路由也先鉴权、HTTPS 下 CSP 只允许 `wss:` |
| 15:27 | `893e0a8` | docs：补齐全套文档；测试绝不捕获用户会话 |

### 2026-12-09：阶段 A（管理员 + 审计 + 录制 + SQLite）、M3（状态与推送）、M4（系统控制）

| 时间 | 提交 | 内容 |
|---|---|---|
| 00:38 | `2b1cb8d` | contract：管理员 API、会话录制与角色（proto + PROTOCOL §6-7） |
| 01:11 | `101b612` | feat(phase-a)：管理员角色、审计 / 活动、会话全量录制、SQLite |
| 01:26 | `c453dbd` | fix(phase-a)：代码评审发现的问题 |
| 01:33 | `e39f267` | fix(phase-a)：集成测试发现的问题（tmux 录制大小、中文搜索） |
| 02:05 | `83ebbd0` | feat(phase-a)：每机录制开关 |
| 02:24 | `239bd6c` | contract：AI 会话状态、活动事件与 Web Push（proto + PROTOCOL §8-10） |
| 02:46 | `56d1974` | feat(phase-b/M3)：AI 会话状态 + 活动事件 + Web Push |
| 02:57 | `a188b40` | fix(phase-b)：代码评审发现的问题 |
| 05:14 | `d9eebe7` | feat(agent)：`hooks install --dir` 项目级 Claude 配置 |
| 05:46 | `ce4dadd` | feat(m4)：锁定协议契约 + agent 分发管线 |
| 06:02 | `a2317a9` | feat(m4)：系统控制 —— 指标、进程、服务、文件、tail、端口转发 |
| 06:21 | `90a353b` | fix(m4)：修复代码评审 + 集成测试发现的问题 |
| 06:51 | `df7bcc2` | feat(m5)：锁定自动更新契约 + 跨平台后端接线 |

### 2026-12-12：M5（跨平台 + 自动更新）、M6（离线补报 + RustDesk）

| 时间 | 提交 | 内容 |
|---|---|---|
| 07:17 | `72ef6ed` | feat(m5)：agent 自动更新、Windows ConPTY agent、移动端打磨 |
| 07:35 | `e2d2ff6` | feat(m6)：锁定离线事件补报 + RustDesk 集成契约 |
| 07:56 | `34cf86f` | feat(m6)：离线事件补报 + RustDesk 集成 |

## 5. 开发流程与分工

采用**主会话 + 多 agent 并行**的方式，M1→M6（含阶段 A）每个阶段都沿用这套流程（契约 → 并行开发 → 集成测试 → 代码评审 → 生产发布 → 公网验收）：

```mermaid
flowchart LR
  A[主会话定接口契约<br/>proto.go + PROTOCOL.md] --> B1[开发 agent A<br/>机器端]
  A --> B2[开发 agent B<br/>中枢]
  A --> B3[开发 agent C<br/>前端]
  B1 --> C[集成测试 agent<br/>端到端验证]
  B2 --> C
  B3 --> C
  C --> D["/code-review 评审<br/>修复确认的问题"]
  D --> E[发布到生产<br/>公网验收]
```

1. **契约先行**：主会话先写好 `internal/proto/proto.go` 和 [PROTOCOL.md](PROTOCOL.md)，作为各方唯一的接口依据。开发 agent 不得自行修改契约，需要改时在报告里提出。
2. **按目录并行开发**：3 个开发 agent 各负责互不重叠的目录：

   | agent | 目录 | 职责 |
   |---|---|---|
   | A 机器端 | `internal/discover`、`internal/control`、`internal/agent`、`cmd/agent` | 会话发现、进程树、会话增删改与快速输入、快照、PTY 终端、断线重连 |
   | B 中枢 | `internal/hub`、`cmd/hub` | 登录与 Cookie、每机 token、RPC 转发、终端中继、审计日志（用假 agent 做单测） |
   | C 前端 | `web/` | 移动优先 PWA：登录、总览、新建会话、终端页与快捷键栏、重命名 / 结束 |

3. **集成测试**：由测试 agent 在本机起 hub + agent，按清单端到端验证 API 和浏览器流程，失败项交回对应模块修复。
4. **代码评审**：用 `/code-review` 对整体改动评审，修复确认的问题后提交。
5. **生产验收**：发布到生产后在公网逐项验收，修复发现的问题。

**测试安全规则**（所有 agent 共同遵守）：测试只使用 `ccf-test-` 前缀的 tmux / screen 会话，绝不对机器上已有的会话执行 send / kill / rename / attach。
临时 agent 还必须隔离 `HOME` + `TMUX_TMPDIR` + `SCREENDIR` 三者——M6 压测脚本曾漏隔离 `SCREENDIR`，导致压测 agent 只读录制到用户真实的 screen 会话（数据已删除、会话无损）。
开发细节见 [DEVELOPMENT.md](DEVELOPMENT.md)。

## 6. 质量保障

### 测试层次

| 层次 | 内容 | 位置 |
|---|---|---|
| 单元测试 | tmux / screen 输出解析、按键映射、VT 模型渲染、hub 鉴权与隔离（用假 agent） | `internal/discover/*_test.go`、`internal/control/control_test.go`、`internal/hub/hub_test.go`、`internal/agent/agent_test.go` |
| 集成测试 | 在真实 tmux / screen 上建 `ccf-test-` 会话，验证控制、发现和终端 | `internal/control/integration_test.go`、`internal/agent/integration_test.go` |
| 评审回归测试 | 针对评审发现的问题补的测试 | `internal/agent/review_test.go`、`internal/hub/hub_test.go` |
| 端到端测试 | 测试 agent 起完整的 hub + agent，跑 API 清单和浏览器流程（手机 / 桌面视口截图） | 测试 agent 执行，不在仓库 |
| 代码评审 | `/code-review` 评审整体改动 | — |
| 生产验收 | 公网环境逐项检查点验收 | — |

### 质量数据

| 环节 | 结果 |
|---|---|
| 第一次集成测试（M1/M2） | API 56 项、浏览器 15 项通过；发现的问题在 `c7ca9c1` 修复 |
| 代码评审（M1/M2） | 发现 9 个问题，全部修复（`49e7b24`） |
| 生产公网验收（M1/M2） | 89 个检查点全部通过；发现 3 个低风险问题，已修复（`08beecc`） |
| 阶段 A → M6 | 每阶段均经集成测试（`fix(...integration...)`）+ `/code-review`（`fix(...code-review...)`）+ 生产发布与公网验收后再进入下一阶段 |
| M6 录制带宽压测 | hub 约 40 路录制下 CPU 约 10%/核、RSS 约 86MB、gzip 压缩约 13x |

## 7. 决策记录（ADR 简表）

| # | 背景 | 决策 | 后果 |
|---|---|---|---|
| 1 | 机器涵盖 Linux / macOS / Windows 和 amd64 / arm64，希望部署零依赖 | hub 和 agent 都用 **Go 单二进制**；前端静态文件 `embed` 进 hub | 交叉编译即可分发，`install.sh` 只需下载一个文件；前端实际实现为原生 JS 模块，无构建步骤 |
| 2 | 机器多数在 NAT 后，没有公网 IP | **agent 主动出站** WebSocket 连接 hub，断线指数退避重连 | 不需要端口映射或 VPN；hub 成为唯一入口，需要公网可达并承担安全与可用性责任（见风险） |
| 3 | screen 4.09 的 `hardcopy` 对宽字符只写出低字节，中文预览乱码；轮询 hardcopy 还可能干扰用户已 attach 的 screen | 改为**隐形截屏**：以窗口当前尺寸临时 attach 一个不可见的 display，读取整屏重绘，用内置 VT 模型还原文字；配套尺寸不一致不截、状态行补行、`autodetach off` 跳过、尺寸变化后永久禁用等保护 | 中文正确；其他 display 收不到字节、窗口不被改尺寸；screen 快照只有可见画面、没有滚动历史；截屏不安全时直接放弃，不再使用 hardcopy |
| 4 | tmux 会把会话名里的 `.` 改成 `_`，并把 `.`、`:` 当作窗口 / pane 分隔符 | 新建和改名时**会话名禁止 `.` 和 `:`**（`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`） | ID 稳定、不会误解析；已有的带点 screen 会话名不受影响 |
| 5 | agent 新建的 tmux / screen 服务进程位于 agent 服务的 cgroup 内，默认停止服务会连带结束这些进程 | agent 的 systemd 单元使用 **`KillMode=process`** | 重启、升级 agent 不会结束任何用户会话 |
| 6 | 多用户共用一个 hub，不能让用户探知别人的机器 | 机器名只在当前用户名下解析，**别人的机器一律按“不存在”处理**（404 / “unknown machine”） | 不泄露机器是否存在；管理员跨用户访问走独立的 `/api/admin/*`（显式 `owner`，已上线） |
| 7 | M1 / M2 数据量小，需要尽快上线 | **存储先用 JSON**（`config.json` + `audit.jsonl`），hub 每 2 秒检查变化并热加载 | 实现简单，CLI 直接改文件即可生效；审计查询、录像索引、推送订阅需要数据库，阶段 A **引入 SQLite（`fleet.db`）**：审计 / 活动 / 事件 / 录像索引 + FTS5 / 推送订阅 / VAPID 密钥，旧 `audit.jsonl` 自动导入，用户 / 机器仍留在 `config.json` |
| 8 | 多个 agent 并行开发，容易互相阻塞或接口不一致 | **契约先行**：`proto.go` + `PROTOCOL.md` 先定（每阶段一个 “lock contract” 提交），开发 agent 不得单方面修改 | 并行开发互不阻塞；契约变更需两边同时改 |
| 9 | 全量录制要还原真实画面却不能让被录制者有任何可感知痕迹 | 复用隐形截屏技术：tmux 走控制模式只读客户端、screen 常驻一个隐形 display 读实时输出；平台新建会话可另包 PTY 代理补录输入，但因重复录制 + 改变进程树而默认不启用（`rec` 子命令备用） | 对用户“零可见”；录像存 `recordings/<owner>/<machine>/<session>/<起始时间>.cast.gz`（asciicast v2，按天 / 大小切分），去 ANSI 文本入 FTS5；界面不提示被录制者，法域合规由运营方自负 |
| 10 | agent 自动更新不能被中间人投毒或下发错误二进制 | 发布端用 **Ed25519 私钥**对 `manifest.json` 签名（私钥不入库），公钥编译进 agent；收到更新后验签 + 按 `os/arch` 下载 + 校验 **SHA-256** + 原子替换自身，由 service 管理器拉起 | 验签 / 校验 / 下载任一失败都放弃更新、保留旧二进制并对坏版本节流；发布新版通常无需逐台重跑安装脚本（生产已实证） |
| 11 | 需要图形桌面，但自研远程桌面成本高、且不愿侵入用户的 RustDesk 配置 | **对接自建 RustDesk**：中继（hbbs/hbbr）由用户自行部署；agent 只读设备 id，web 给出 `rustdesk://<id>` 深链在控制端本地直连 | 不自研桌面、不改写 agent 机器的 RustDesk 配置；代价是两端需指向同一自建中继并填相同 Key（见 [RUSTDESK.md](RUSTDESK.md)） |
| 12 | 临时 agent 跑压测 / 集成测试时可能误碰用户真实 screen / tmux | 临时 agent 必须隔离 `HOME` + `TMUX_TMPDIR` + `SCREENDIR` 三者 | M6 压测脚本漏隔离 `SCREENDIR`，曾只读录制到用户真实 screen 会话（数据已删除、会话无损），此为教训 |

## 8. 风险与对策

| 风险 | 说明 | 现有对策 | 后续计划 |
|---|---|---|---|
| hub 公网暴露 | hub 是唯一入口，暴露在公网 | 只监听 `127.0.0.1`，由 nginx 做 HTTPS 反代；登录限速与失败延迟；Cookie HttpOnly / SameSite=Strict / Secure；同源校验；CSP 等安全头；未知 `/api` 路由也先鉴权；systemd 沙箱加固；M6 已做安全复审 | 评估 Passkey / TOTP 等更强登录方式（早期设计稿中提出，尚未排期） |
| 远程 shell 权限 | 能打开终端即等同于远程 shell，账号或 token 泄露影响大 | agent 以普通用户运行、不装系统级组件；每机独立 token（hub 只存 SHA-256），可随时吊销且立即断线；改密码使其他登录失效；全部操作写审计（记执行者 + 归属者）；M4 危险命令二次确认 | 能力按机器配置可进一步细化（待排期） |
| 录制合规 | 会话全量录制（已上线）会记录用户的终端内容，界面不提示被录制者 | 录制可全局 `--record=false` 或按机器开关；`--recording-retention` 可设保留期 | **录制告知的法域合规义务（如个保法），由运营方自行评估承担** |
| 磁盘增长 | 录像和日志默认永久保留，磁盘持续增长 | 管理页展示存储用量，磁盘剩余低于阈值（默认 `--low-space-gb 20`）告警；录像 gzip 压缩（约 13x）、按天 / 大小切分；`--recording-retention` / `--event-retention` 可设保留期 | 运营方按磁盘情况设置保留期 |
| hub 单点 | 只有一个 hub，挂掉后所有机器都无法访问 | systemd `Restart=always`；会话本身在各机器上运行，不受 hub 故障影响；agent 自动重连；M6 离线事件本地 spool 补报，断线不丢、重连不重 | 数据目录备份方案待定（用户侧） |
| screen 版本差异 | 不同 screen 版本行为不同（如 4.x hardcopy 丢宽字符） | 隐形截屏及多项保护；不安全时直接放弃截屏（不再使用 hardcopy）；`--screen-preview=false` 可关闭预览 | 在更多 screen 版本和 macOS 自带 screen 上做用户侧真机验收 |
| 影响用户已有会话 | 预览、测试或录制操作可能干扰用户正在使用的 screen / tmux | 测试只用 `ccf-test-` 会话；隐形截屏不改尺寸、其他 display 零字节；只读 attach 不 resize；录制已验证“对用户零可见”；临时 agent 隔离 `HOME`+`TMUX_TMPDIR`+`SCREENDIR` | 持续沿用隔离规约（见 §5 测试安全规则） |
| Windows 支持 | 目标机器包含 Windows | agent 用 ConPTY 托管会话，安装为 Windows 服务，`install.ps1`（M5 已上线） | 用户侧 Windows 真机验收 |

## 9. 待办清单

开发里程碑已全部完成：

- [x] 阶段 A：用户角色与停用、管理员 API 与页面、跨用户完全控制（审计记执行者和归属者）
- [x] 阶段 A：引入 SQLite（审计、活动、录像索引），导入旧 `audit.jsonl`；存储用量与告警
- [x] 阶段 A：会话全量录制（tmux 控制模式只读客户端；screen 隐形 display）、回放、全文搜索、实时旁观
- [x] M3：Claude Code hooks / Codex notify 接入、状态识别、Web Push、通知内批准
- [ ] M3：历史会话列表、一键 `claude --resume` / `codex resume`（事件已记录 session id，网页端入口未实现）
- [x] M4：进程与 kill、文件、指标、服务管理、端口转发预览（单机、结构化）
- [ ] M4：多机批量命令执行（未实现）
- [x] M5：Windows agent（ConPTY、服务、`install.ps1`）、macOS 实机、agent 自动更新与签名校验
- [x] M6：RustDesk 深链、离线事件补报、`/code-review` 安全复审、录制带宽压测

剩余待办（主要在用户侧）：

- [ ] 用户侧验收：Windows / macOS 真机长期使用验收
- [ ] 用户侧部署：RustDesk 中继（hbbs/hbbr）自建并在两端填入同一 Key（见 [RUSTDESK.md](RUSTDESK.md)）
- [ ] 运维：hub 数据目录（含 `fleet.db`、`recordings/`）备份方案
- [ ] 安全：评估 Passkey / TOTP 登录（尚未排期）

## 10. 运维信息

| 项 | 值 |
|---|---|
| 访问地址 | 自己的网址，如 `https://fleet.example.com` |
| hub 二进制 | `/opt/cc-fleet/bin/cc-fleet-hub` |
| agent 分发目录 | `/opt/cc-fleet/dist`（对外提供为 `/dl/<文件名>`：`install.sh`、`install.ps1`、`cc-fleet-agent-<os>-<arch>`、`VERSION`、`manifest.json`（Ed25519 签名）） |
| 数据目录 | `/var/lib/cc-fleet-hub`（`config.json`、`audit.jsonl`、`fleet.db`、`recordings/`、`.config.lock`） |
| 服务 | systemd 系统单元 `cc-fleet-hub`（`deploy/cc-fleet-hub.service`），以 `ubuntu` 用户运行，监听 `127.0.0.1:8787`，`--trusted-proxy 127.0.0.1/32` |
| 反向代理 | nginx，站点配置见 `deploy/nginx-cc-fleet.conf`（`/ws/` 单独配置 WebSocket 升级与长超时） |
| 用户与机器管理 | `cc-fleet-hub user ...` / `cc-fleet-hub agent ...`（加 `--data /var/lib/cc-fleet-hub`），见 [USAGE.md](USAGE.md) |

**发布流程**：

1. `scripts/build-dist.sh` 构建 hub 与各平台 agent（含 Windows），复制 `install.sh` / `install.ps1`，写 `VERSION`，并在有发布私钥时生成已签名的 `manifest.json`；
2. 把 hub 二进制放到 `/opt/cc-fleet/bin`，agent 及脚本 / `VERSION` / `manifest.json` 放到 `/opt/cc-fleet/dist`；
3. `systemctl restart cc-fleet-hub`；
4. hub 读 `dist/VERSION`，在各 agent 连接时比对版本并下发自动更新（agent 验签 + 校验 SHA-256 + 原子替换自身，由 service 管理器拉起）；无需逐台重跑安装脚本，手动重跑仍可用于强制 / 离线升级（`KillMode=process` 保证会话不受影响）；
5. 在公网做验收。

部署细节见 [INSTALL.md](INSTALL.md)，构建、测试与发布流程见 [DEVELOPMENT.md](DEVELOPMENT.md)。
