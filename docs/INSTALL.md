# cc-fleet 安装文档

**一句话**：在一台 Linux 服务器上用一条命令装好 **Hub**（用内网 IP、公网 IP 或域名访问都可以），然后在每台要管理的机器上用网页生成的**一条 `curl … | sh` 命令**装好 **Agent**。Agent 主动出站连 Hub，被管理的机器不需要开放任何入站端口。

相关文档：[使用文档](USAGE.md) · [说明文档](GUIDE.md) · [接口契约](PROTOCOL.md) · [项目首页](../README.md) · [架构](ARCHITECTURE.md) · [开发](DEVELOPMENT.md)

本文用 `https://fleet.example.com` 作示例地址，请换成自己的；参考部署方式为 nginx → `127.0.0.1:8787`，证书由 certbot 管理。

---

## 目录

- [一键安装 Hub（推荐）](#一键安装-hub推荐)
1. [环境要求](#1-环境要求)
2. [部署 Hub](#2-部署-hub)
3. [安装 Agent](#3-安装-agent)
4. [排障清单](#4-排障清单)

---

## 一键安装 Hub（推荐）

服务器只需要 64 位 Linux（x86_64 或 ARM64，自动识别）+ systemd，不用装 Go、nginx 或数据库。把 `cc-fleet-hub-linux.tar.gz` 拷上去（由 `sh scripts/build-dist.sh` 生成，在 `dist/` 里），然后：

```sh
tar xzf cc-fleet-hub-linux.tar.gz && cd cc-fleet-hub
sudo ./install-hub.sh [网址]
```

| 访问方式 | 命令 | 谁能访问 |
|---|---|---|
| 内网 IP | `sudo ./install-hub.sh`（自动识别，端口 8787） | 同一内网或 VPN 里的设备 |
| URL | `sudo ./install-hub.sh https://fleet.example.com` | 能访问该网址的设备；域名要先解析到服务器 |
| 公网 IP | `sudo ./install-hub.sh https://203.0.113.10` | 任何能上网的设备 |

- **https 证书**：事先把完整证书链和私钥放到安装包目录，命名为 `cert.pem`、`key.pem`。证书必须包含所用的域名或 IP，并且受系统信任；自签名证书会导致被控机器连接失败。
- **端口**：默认 443，可写在网址里，如 `https://fleet.example.com:8443`。防火墙和云安全组要放行。
- 装完会显示网址、用户名 `admin` 和随机密码（只显示一次）。

**只用内网 IP 时，外网机器能加入吗？** 不能直接加入，因为 Agent 要主动连到 Hub。需要让 Hub 有外网能访问的地址（公网 IP 或 URL），或者把双方接入同一个 VPN / [Tailscale](#210-无域名部署tailscale)。反过来，Hub 在公网时，内网机器只要能上网就能加入，不用开放端口。

**以后的操作**：

| 要做什么 | 怎么做 |
|---|---|
| 升级 | 解压新安装包，运行 `sudo ./install-hub.sh`；用户、机器、密码都保留 |
| 换证书 | 把新的 `cert.pem`、`key.pem` 放进安装包目录，再运行 `sudo ./install-hub.sh` |
| 换网址 | `sudo ./install-hub.sh 新网址`；或改 `/var/lib/cc-fleet-hub/server.json` 里的 `url`，再 `sudo systemctl restart cc-fleet-hub` |
| 重置密码 | `sudo -u cc-fleet /opt/cc-fleet/bin/cc-fleet-hub user passwd admin --random --data /var/lib/cc-fleet-hub` |
| 看日志 | `journalctl -u cc-fleet-hub -n 50` |

> 换网址后，已接入的机器仍会连旧地址。旧地址失效时，要在这些机器上用新命令重新接入。

装好后直接看 [3. 安装 Agent](#3-安装-agent)。第 1、2 节是手动部署的说明，适合已有 nginx 或需要自定义的情况。

---

## 1. 环境要求

| 组件 | 要求 |
|---|---|
| **构建机** | Go ≥ 1.22（`go.mod` 为 `go 1.22.12`），`git`（用于版本号，可选）。产物全部 `CGO_ENABLED=0` 静态编译 |
| **Hub 服务器** | Linux amd64 或 arm64（下文命令以 amd64 为例）、systemd、nginx（或其他支持 WebSocket 的反代）、一个域名 + 证书（certbot）。没有域名时可用 Tailscale 代替 nginx、域名和证书，见 [2.10](#210-无域名部署tailscale) |
| **Agent 机器** | Linux / macOS / Windows，amd64 或 arm64。Linux/macOS：`curl`（安装用）+ 至少一个 `tmux`/`screen`（Linux 推荐 systemd 用户服务，macOS 用 launchd）。Windows 10/11 或 Server：无需 tmux/screen，用 ConPTY 托管会话，`install.ps1` 注册为 Windows 服务（见 §下方 Windows 小节）|
| **浏览器/手机** | 现代浏览器（Safari / Chrome / Edge / Firefox）。要“添加到主屏幕”当 App 用，Hub 必须走 HTTPS |

参考：生产环境里 agent 机器上是 tmux 3.6、screen 4.09.01。tmux ≥ 3.2 时只读终端不会改变窗口尺寸（见 [GUIDE.md](GUIDE.md#7-已知限制)）。

---

## 2. 部署 Hub

> 本节是**手动部署（高级）**。一般情况用上面的[一键安装](#一键安装-hub推荐)即可。

### 2.1 总览

| 项 | 参考部署取值 |
|---|---|
| 程序 | `/opt/cc-fleet/bin/cc-fleet-hub` |
| 安装包目录（公开在 `/dl/`） | `/opt/cc-fleet/dist` |
| 数据目录 | `/var/lib/cc-fleet-hub`（`config.json`、`audit.jsonl`、`.config.lock`，权限 0700/0600） |
| 系统服务 | `cc-fleet-hub`（`/etc/systemd/system/cc-fleet-hub.service`），以 `ubuntu` 用户运行 |
| 监听 | `127.0.0.1:8787`，只给本机 nginx 访问 |
| 反代 | nginx 站点 `/etc/nginx/sites-available/cc-fleet` |

### 2.2 构建

在仓库根目录：

```sh
export PATH=$HOME/.local/go/bin:$PATH   # 如果 Go 装在这里
sh scripts/build-dist.sh               # 默认输出到 ./dist，也可 sh scripts/build-dist.sh /path/to/out
```

产物：

| 文件 | 用途 |
|---|---|
| `cc-fleet-hub-linux-amd64` / `-arm64` | Hub 程序（**不要**放进公开的 dist 目录） |
| `cc-fleet-agent-linux-amd64` / `-linux-arm64` / `-darwin-amd64` / `-darwin-arm64` / `-windows-amd64.exe` / `-windows-arm64.exe` / `-android-arm64` | Agent 程序，供 `install.sh` / `install.ps1` 下载 |
| `install.sh` | Agent 安装脚本（复制自 `deploy/install.sh`，Linux / macOS / Android） |
| `install.ps1` | Agent 安装脚本（复制自 `deploy/install.ps1`，Windows） |
| `VERSION` | 本次发布的版本串（`git describe`），hub 读它决定何时通知 agent 自动更新 |
| `manifest.json` | 各二进制的 SHA-256 清单，有签名密钥时带 Ed25519 签名，供 agent 自动更新时验签 |

> `build-dist.sh` 用 `-ldflags "-X ccfleet/internal/agent.Version=$(git describe --always --dirty)"` 把版本串写进二进制，所以**发布包里的 Agent 自报的就是该 git describe 串**（如 `cc-fleet-agent 34cf86f`）。只有本地直接 `go build`（不加 ldflags）时才会退回代码里的占位默认值 `0.1.0`。

### 2.3 安装到 /opt/cc-fleet

```sh
# 程序
sudo install -D -m 755 dist/cc-fleet-hub-linux-amd64 /opt/cc-fleet/bin/cc-fleet-hub

# 公开下载目录：agent 二进制、安装脚本和自动更新清单
sudo install -d -m 755 /opt/cc-fleet/dist
sudo install -m 755 dist/cc-fleet-agent-* dist/install.sh dist/install*.ps1 dist/VERSION dist/manifest.json /opt/cc-fleet/dist/

# 数据目录：属主必须是运行服务的用户（下例为 ubuntu），权限 0700
sudo install -d -o ubuntu -g ubuntu -m 700 /var/lib/cc-fleet-hub
```

> 参考部署中 `/opt/cc-fleet` 整个属于 `ubuntu`，因此上述 `install` 也可以不加 `sudo`。用 `install`（先删后建）而不是 `cp` 覆盖正在运行的程序，可以避免 “Text file busy”。

### 2.4 systemd 单元

把 `deploy/cc-fleet-hub.service` 复制到 `/etc/systemd/system/`，按需修改 `User=`/`Group=`：

```sh
sudo cp deploy/cc-fleet-hub.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now cc-fleet-hub
systemctl status cc-fleet-hub
journalctl -u cc-fleet-hub -f
```

单元内容（`deploy/cc-fleet-hub.service`）：

```ini
[Service]
User=ubuntu
Group=ubuntu
ExecStart=/opt/cc-fleet/bin/cc-fleet-hub serve --listen 127.0.0.1:8787 --data /var/lib/cc-fleet-hub --dist /opt/cc-fleet/dist --trusted-proxy 127.0.0.1/32
Restart=always
RestartSec=3
NoNewPrivileges=yes
ProtectSystem=strict
...
UMask=0077
```

逐项说明：

| 配置 | 作用 |
|---|---|
| `After=` / `Wants=network-online.target` | 网络就绪后再启动 |
| `User=ubuntu` / `Group=ubuntu` | 以普通用户运行，不用 root；必须与数据目录属主一致 |
| `ExecStart=… serve …` | 见下文 [serve 参数](#25-serve-参数) |
| `Restart=always`、`RestartSec=3` | 异常退出 3 秒后自动拉起 |
| `NoNewPrivileges=yes` | 进程及子进程无法再提权（setuid 等无效） |
| `ProtectSystem=strict` | 整个文件系统只读挂载给本服务…… |
| `ReadWritePaths=/var/lib/cc-fleet-hub` | ……只有数据目录可写（`config.json`、`audit.jsonl`、锁文件） |
| `ProtectHome=yes` | 看不到 `/home`、`/root`、`/run/user`。所以**数据目录不能放在家目录**，需要用 `--data` 指到 `/var/lib/…` |
| `PrivateTmp=yes` | 独立的 `/tmp` |
| `PrivateDevices=yes` | 看不到物理设备 |
| `ProtectKernelTunables=yes` / `ProtectKernelModules=yes` / `ProtectControlGroups=yes` | 禁止改 `/proc/sys`、加载内核模块、写 cgroup |
| `RestrictSUIDSGID=yes` | 不能创建 setuid/setgid 文件 |
| `LockPersonality=yes` | 锁定执行域（personality） |
| `UMask=0077` | 新建文件默认只有属主可读写 |
| `WantedBy=multi-user.target` | 开机自启 |

### 2.5 serve 参数

```text
cc-fleet-hub serve [--listen 127.0.0.1:8787] [--data DIR] [--tls-cert FILE --tls-key FILE]
                   [--trusted-proxy CIDR[,CIDR...]]... [--dist DIR]
```

| 参数 | 默认 | 说明 |
|---|---|---|
| `--listen` | `127.0.0.1:8787` | 监听地址。有反代时保持 127.0.0.1。不写此参数且数据目录里有 `server.json` 时，按其中 `url` 的端口监听所有网卡，https 使用 `<数据目录>/tls/cert.pem` 和 `key.pem` |
| `--data` | `~/.local/share/cc-fleet-hub` | 数据目录（不存在会以 0700 创建）。systemd 部署必须指定 |
| `--trusted-proxy` | 无 | 反代的地址（CIDR 或单个 IP，可重复或逗号分隔）。见下 |
| `--dist` | 无 | 把该目录**第一层的普通文件**公开在 `/dl/<文件名>`，不列目录、不需登录。必须是已存在的目录，否则启动报错 |
| `--tls-cert` / `--tls-key` | 无 | Hub 自己终止 TLS。两个必须一起给，否则报错 `--tls-cert and --tls-key must be given together` |

**`--trusted-proxy` 什么时候必须加**：Hub 在反代后面时。只有 TCP 对端落在这些 CIDR 内，Hub 才会：

- 取 `X-Forwarded-For` 中**最右边一个不是受信代理**的地址作为客户端 IP，用于登录限速和审计日志；
- 采信 `X-Forwarded-Proto`，从而给 Cookie 加 `Secure`、发送 HSTS 头、CSP 只放行 `wss://`。

不加时转发头一律忽略，所有用户的 IP 都记成 `127.0.0.1`，**共用一个登录限速桶**（一个人输错 10 次，所有人被锁 5 分钟），Cookie 也不带 `Secure`。nginx 与 Hub 同机时用 `--trusted-proxy 127.0.0.1/32`（需要 IPv6 回环时 `127.0.0.1/32,::1/128`）。

**`--tls-cert` / `--tls-key` 的用法**：不想装 nginx（例如内网、Tailscale）时，Hub 可以直接提供 HTTPS：

```sh
cc-fleet-hub serve --listen 0.0.0.0:8443 --data /var/lib/cc-fleet-hub \
  --tls-cert /path/fullchain.pem --tls-key /path/privkey.pem --dist /opt/cc-fleet/dist
```

此时不需要 `--trusted-proxy`。注意证书文件要对服务用户可读；在上面的 systemd 加固下，`/etc/letsencrypt` 可读但私钥通常只有 root 可读，需要自行处理权限。推荐做法仍是 nginx 终止 TLS。

**`--dist` 的用法**：网页“添加机器”生成的安装命令依赖 `<网址>/dl/install.sh` 和 `<网址>/dl/cc-fleet-agent-<os>-<arch>`。不给 `--dist` 时 `/dl/*` 全部 404，一键安装不可用（仍可手动运行 agent）。

### 2.6 nginx

参考配置：`deploy/nginx-cc-fleet.conf`。要点：

| 要点 | 配置 | 不这样做的后果 |
|---|---|---|
| `/ws/` 单独一个 location，升级 WebSocket | `proxy_http_version 1.1;` `proxy_set_header Upgrade $http_upgrade;` `proxy_set_header Connection $ccf_connection_upgrade;`（配合文件顶部的 `map`） | agent 连不上；网页终端永远降级为快照模式 |
| WebSocket 长超时 | `proxy_read_timeout 3600s; proxy_send_timeout 3600s;` | 空闲连接被 nginx 定时切断（默认 60s） |
| WebSocket 不缓冲 | `proxy_buffering off;` | 终端输出卡顿 |
| 保留 Host | `proxy_set_header Host $host;` | 浏览器终端的同源校验失败（403），POST 也会被拒 |
| 转发客户端 IP/协议 | `X-Forwarded-For $proxy_add_x_forwarded_for;` `X-Forwarded-Proto $scheme;` | 限速/审计看不到真实 IP；Cookie 不带 Secure（需配合 `--trusted-proxy`） |
| 请求体上限 | `client_max_body_size 1m;` | — |
| 其余路径 | `location /` 普通反代，`proxy_read_timeout 60s` | — |

启用：

```sh
sudo cp deploy/nginx-cc-fleet.conf /etc/nginx/sites-available/cc-fleet
# 修改 server_name 为你的域名
sudo ln -s ../sites-available/cc-fleet /etc/nginx/sites-enabled/
sudo nginx -t && sudo systemctl reload nginx
```

### 2.7 证书（certbot）

```sh
sudo certbot --nginx -d cc-tools.example.com
```

certbot 会在该 `server` 段里追加 `listen 443 ssl` 和证书路径（标记 `# managed by Certbot`），并新增一个 80 → 443 的 301 跳转段。续期由 certbot 自带的定时任务完成，无需额外配置。

验证：

```sh
curl -sI https://cc-tools.example.com/ | head -1            # 期望 200
curl -sI https://cc-tools.example.com/dl/install.sh | head -1 # 期望 200（配置了 --dist 时）
```

### 2.8 创建第一个用户

没有任何用户时所有登录都返回 401，Hub 日志会提示 ``hub: login refused: no users; run `cc-fleet-hub user add <name>` first``。

CLI 直接读写数据目录，**必须加 `--data /var/lib/cc-fleet-hub`**，并以数据目录属主身份运行：

```sh
sudo -u ubuntu /opt/cc-fleet/bin/cc-fleet-hub user add alice --data /var/lib/cc-fleet-hub
# New password:        （输入时不回显，至少 10 个字符）
# Repeat password:
# user "alice" added in /var/lib/cc-fleet-hub/config.json
```

或者让程序生成随机密码（只打印一次）：

```sh
sudo -u ubuntu /opt/cc-fleet/bin/cc-fleet-hub user add alice --random --data /var/lib/cc-fleet-hub
```

- 用户名规则：`^[a-z][a-z0-9_-]{1,31}$`（小写字母开头，2–32 位）。
- Hub 运行中也可以执行 CLI：有文件锁保护，Hub 每 2 秒检查 `config.json` 并自动重新加载，**无需重启**。
- 其他用户/机器管理命令见 [USAGE.md § 管理员 CLI](USAGE.md#9-管理员-cli)。

### 2.9 升级 Hub

```sh
git pull && sh scripts/build-dist.sh
sudo install -m 755 dist/cc-fleet-hub-linux-amd64 /opt/cc-fleet/bin/cc-fleet-hub
sudo install -m 755 dist/cc-fleet-agent-* dist/install.sh dist/install*.ps1 dist/VERSION dist/manifest.json /opt/cc-fleet/dist/
sudo systemctl restart cc-fleet-hub
journalctl -u cc-fleet-hub -n 20 --no-pager
```

重启的影响：

| 对象 | 影响 |
|---|---|
| 各机器上的会话 | **无影响**，会话在 agent 所在机器上，不在 Hub |
| Agent | 断线后自动重连（指数退避 1s → 30s） |
| 浏览器 | 登录状态只存在 Hub 内存中，**重启后所有人需重新登录**；打开中的终端断开 |
| 数据 | `config.json`、`audit.jsonl` 保留 |

更新 `/opt/cc-fleet/dist` 后，各机器上的 agent 不会自动升级，需按 [3.5](#35-升级-agent) 重新运行安装命令。

### 2.10 无域名部署（Tailscale）

适合没有域名、机器又分散在不同网络的情况。Hub 仍只监听 `127.0.0.1:8787`，由 `tailscale serve` 代替 nginx 提供 `https://<主机名>.<tailnet>.ts.net`。不需要买域名，也不需要开放公网端口；因为是 HTTPS，推送通知和“添加到主屏幕”的前提仍然满足。

> 本节依据 Hub 代码和 Tailscale 官方文档整理，尚未在真实 tailnet 上端到端验收。

**1. 组网**：Hub 服务器、所有被管机器、用来访问网页的电脑和手机，都安装 [Tailscale](https://tailscale.com/download) 并加入同一个 tailnet。然后在 Tailscale 管理后台的 DNS 页面开启 **MagicDNS** 和 **HTTPS Certificates**。

> 申请证书后，设备的完整域名会进入公开的证书透明度日志，主机名里不要带敏感信息。

**2. 安装 Hub**：按 [2.2](#22-构建)–[2.4](#24-systemd-单元) 执行，跳过 2.6 nginx 和 2.7 certbot。`deploy/cc-fleet-hub.service` 自带的 `--listen 127.0.0.1:8787` 和 `--trusted-proxy 127.0.0.1/32` 可直接使用。

**3. 开启 HTTPS 入口**（在 Hub 服务器上）：

```sh
sudo tailscale serve --bg 8787
tailscale serve status        # 显示 https://<主机名>.<tailnet>.ts.net
```

`--bg` 使配置在后台持续生效，重启后自动恢复。撤销用 `sudo tailscale serve reset`（会清空本机全部 serve 配置）。

> 只用 `serve`，**不要用 `tailscale funnel`**：后者会把 Hub 暴露到整个公网。

**4. 创建用户并接入机器**：按 [2.8](#28-创建第一个用户) 创建用户，用上面的 `ts.net` 地址打开网页登录，再按 [3.1](#31-一键安装推荐) 添加机器。网页按当前访问地址生成安装命令，所以务必从 `ts.net` 地址打开，不要用 `127.0.0.1`。

**5. 验证**（在另一台已加入 tailnet 的设备上）：

```sh
curl -sI https://<主机名>.<tailnet>.ts.net/ | head -1                # 期望 200
curl -sI https://<主机名>.<tailnet>.ts.net/dl/install.sh | head -1   # 期望 200
```

再确认机器显示“在线”、能打开实时终端（说明 WebSocket 正常），且未加入 tailnet 的设备打不开该地址。

---

## 3. 安装 Agent

### 3.1 一键安装（推荐）

1. 网页右上角用户菜单 → **机器管理** → **＋ 添加机器**，输入机器名（如 `macbook`、`aws-dev`）。
2. 弹窗里选择系统（Linux / macOS / Windows / Android），会显示对应的一条命令，**只显示这一次**，立即复制。
3. 在目标机器上，**以要管理其会话的那个系统用户**（不要用 root，除非就是要管 root 的会话）运行：

```sh
curl -fsSL https://cc-tools.example.com/dl/install.sh | CCF_HUB=https://cc-tools.example.com CCF_TOKEN=<token> sh
```

几秒后刷新网页，机器显示“在线”。

`install.sh` 做的事：

| 步骤 | 说明 |
|---|---|
| 检查 | `CCF_HUB`、`CCF_TOKEN` 必须有，token 必须以 `ccf_` 开头；系统只认 Linux / macOS / Android（Termux），架构只认 amd64/arm64；没有 tmux 和 screen 时只提示不退出；以 root 运行时警告 |
| 下载 | `$CCF_HUB/dl/cc-fleet-agent-<os>-<arch>` → 试运行 `--version` → 放到 `~/.local/bin/cc-fleet-agent` |
| 写配置 | `~/.config/cc-fleet/agent.env`（0600），内容是 `CCF_HUB`、`CCF_TOKEN`，以及**安装时这个 shell 的** `PATH`（前面加上 `~/.local/bin`）、`LANG`（缺省 `C.UTF-8`）、`SHELL`（缺省 `/bin/sh`） |
| Linux + systemd 用户服务 | 写 `~/.config/systemd/user/cc-fleet-agent.service`，`enable` + `restart`；尝试 `loginctl enable-linger` |
| Linux 无 systemd 用户服务 | 用守护脚本 `~/.config/cc-fleet/run.sh` 在后台运行，agent 退出或自动更新后会重新拉起；日志 `~/.config/cc-fleet/agent.log`；**重启后不会自动运行**，需再跑一次脚本 |
| Android（Termux） | 自动安装 tmux；同样用 `run.sh` 在后台运行，并写好 Termux:Boot 开机脚本 |
| macOS | 写 `~/Library/LaunchAgents/com.ccfleet.agent.plist`，`launchctl bootout` 旧的再 `bootstrap`；日志 `~/.config/cc-fleet/agent.log` |

> 为什么记录安装时的 `PATH`/`LANG`/`SHELL`：服务进程没有交互登录环境，记录下来才能让 agent 找到 `tmux`、`screen`、`claude`、`codex`，并让新会话使用 UTF-8。如果之后装了新工具到别的目录，编辑 `agent.env` 里的 `PATH` 再重启服务。

生成的 systemd 用户单元：

```ini
[Service]
EnvironmentFile=%h/.config/cc-fleet/agent.env
ExecStart=%h/.local/bin/cc-fleet-agent
Restart=always
RestartSec=5
KillMode=process

[Install]
WantedBy=default.target
```

**`KillMode=process` 的意义**：由 agent 创建的会话（网页“新建会话”）的 tmux/screen 服务进程是 agent 的子进程，处在这个服务的 cgroup 里。systemd 默认 `KillMode=control-group` 会在 stop/restart 时杀掉整个 cgroup —— 也就是把你正在跑 Claude Code 的会话一起杀掉。`KillMode=process` 只杀 agent 主进程，会话保留。macOS 的 plist 里 `AbandonProcessGroup=true` 起同样作用。

**linger 的意义**：systemd 用户服务默认只在该用户有登录会话时运行，SSH 退出后会被停止。`loginctl enable-linger <用户>` 让用户服务开机即启动、注销后继续运行。脚本会自动尝试；如果没有权限会提示：

```sh
sudo loginctl enable-linger $(id -un)
loginctl show-user $(id -un) -p Linger   # 期望 Linger=yes
```

常用命令：

```sh
# Linux (systemd)
systemctl --user status cc-fleet-agent
journalctl --user -u cc-fleet-agent -f
systemctl --user restart cc-fleet-agent

# macOS (launchd)
launchctl print gui/$(id -u)/com.ccfleet.agent
tail -f ~/.config/cc-fleet/agent.log
launchctl kickstart -k gui/$(id -u)/com.ccfleet.agent   # 重启
```

**Windows（ConPTY 托管会话 + Windows 服务）**

Windows 没有 tmux/screen，agent 用 ConPTY **自管托管会话**：网页“新建会话”会起一个 PowerShell/cmd 并由 agent 进程持有，多个浏览器可共享同一会话（后加入者会先收到当前屏幕快照）。`install.sh` 不支持 Windows；Windows 用 `install.ps1`，在**管理员** PowerShell 里运行：

```powershell
$env:CCF_HUB='https://cc-tools.example.com'; $env:CCF_TOKEN='<token>'
iwr https://cc-tools.example.com/dl/install.ps1 -UseBasicParsing | iex
```

`install.ps1` 把 `cc-fleet-agent-windows-<arch>.exe` 下载到 `%LOCALAPPDATA%\cc-fleet\`，写 `agent.env`（用 `icacls` 收紧到当前用户 / SYSTEM / Administrators），并注册为**开机自启、失败自动重启**的 Windows 服务 `cc-fleet-agent`（服务以 LocalSystem 运行，`agent.env`/`agent.log` 与 exe 同目录）。常用命令：

```powershell
Get-Service cc-fleet-agent
Get-Content -Wait "$env:LOCALAPPDATA\cc-fleet\agent.log"
Restart-Service cc-fleet-agent
```

> 注册 Windows 服务需要管理员权限（脚本会检查）。`arm64` 与 `amd64` 均支持；暂不支持 32 位 x86。

**Android（Termux，待真机验收）**

只能控制 Termux 里的命令行，不能控制手机屏幕，也看不到其他 App。需要 64 位 ARM 手机。

1. 从 [F-Droid](https://f-droid.org/packages/com.termux/) 安装 Termux。
2. 在网页“添加机器”里选 **Android**，把命令粘贴到 Termux 运行，缺少的 tmux 会自动安装。
3. 在手机的电池设置里把 Termux 设为“不限制”，否则锁屏后可能掉线。
4. 想开机自动连接：再从 F-Droid 安装 [Termux:Boot](https://f-droid.org/packages/com.termux.boot/)，并打开一次。

日志：`tail -f ~/.config/cc-fleet/agent.log`。Android 12 及以上可能会主动结束 Termux 的后台进程（显示 `signal 9`），这时机器会离线，打开 Termux 运行 `sh ~/.config/cc-fleet/run.sh &` 即可恢复。

### 3.2 手动前台运行（调试用）

```sh
cc-fleet-agent --hub https://cc-tools.example.com --token <token>
# 或
CCF_HUB=https://cc-tools.example.com CCF_TOKEN=<token> cc-fleet-agent
```

成功时日志：`cc-fleet-agent <版本串> starting, hub wss://…/ws/agent`（发布包里的版本串形如 `34cf86f`） → `agent: connected to wss://…/ws/agent`。`Ctrl-C` 退出。注意同一用户的同名机器同时只能有一个连接，后连的会把先连的挤掉，调试前先停掉服务。

### 3.3 参数与环境变量

`cc-fleet-agent --help`：

| 参数 | 环境变量 | 默认 | 说明 |
|---|---|---|---|
| `--hub URL` | `CCF_HUB` | — | 必填。支持 `ws://`、`wss://`、`http://`、`https://`（http/https 自动转为 ws/wss），路径自动补 `/ws/agent` |
| `--token TOKEN` | `CCF_TOKEN` | — | 必填，`ccf_` 开头。启动后 agent 会从自身环境中删除 `CCF_TOKEN`，它创建的会话里看不到 token |
| `--poll 3s` | — | `3s` | 会话发现间隔，最小 `500ms` |
| `--screen-preview=false` | — | `true` | 关闭 screen 会话的“隐形截屏”预览（见 [GUIDE.md § screen 预览](GUIDE.md#5-screen-预览的隐形截屏)） |
| `--version` | — | — | 打印版本后退出 |

在服务模式下修改参数：编辑 `~/.config/systemd/user/cc-fleet-agent.service` 的 `ExecStart=`（如 `ExecStart=%h/.local/bin/cc-fleet-agent --screen-preview=false`），然后 `systemctl --user daemon-reload && systemctl --user restart cc-fleet-agent`。注意重新运行 `install.sh` 会覆盖这个单元文件。

### 3.4 换 token

token 丢失或泄露：网页“机器管理”里**吊销**该机器 → 用同一个名字重新**添加** → 在机器上运行新的安装命令。`install.sh` 重复执行即覆盖 `agent.env` 并重启服务，会话不受影响。

只改配置文件也可以：

```sh
# 编辑 CCF_TOKEN='ccf_xxx' 一行
${EDITOR:-vi} ~/.config/cc-fleet/agent.env
systemctl --user restart cc-fleet-agent                      # Linux
launchctl kickstart -k gui/$(id -u)/com.ccfleet.agent        # macOS
```

### 3.5 升级 Agent

Hub 的 `/opt/cc-fleet/dist` 更新后，在每台机器上用现有配置重新跑安装脚本：

```sh
eval "$(grep -E '^CCF_(HUB|TOKEN)=' ~/.config/cc-fleet/agent.env)"
curl -fsSL "$CCF_HUB/dl/install.sh" | CCF_HUB="$CCF_HUB" CCF_TOKEN="$CCF_TOKEN" sh
```

服务重启期间网页上该机器短暂离线、已打开的终端断开，会话本身不受影响（`KillMode=process`）。“机器管理”页可看到每台机器的 agent 版本。

> **自己从源码构建时，自动更新默认不可用。** Agent 内置的是上游的验签公钥，你没有对应的私钥，签不出它认可的清单。升级 Hub 后，请在各机器上重跑上面的安装命令。要启用自动更新，先生成自己的 Ed25519 密钥，把公钥写进 `internal/agent/update.go` 的 `UpdatePublicKey`，构建时用 `CCF_RELEASE_KEY` 指定私钥文件；私钥不要提交到仓库。

**自动更新（M5 起，推荐）**：发布新版本后，Hub 读取 `dist/VERSION`，在每台 agent 连接时（及周期性）比对其上报版本，不同则通过 WebSocket 下发更新通知。agent 收到后拉取 `/dl/manifest.json`（**Ed25519 签名**，公钥编译进 agent）验签 → 按本机 `os/arch` 下载对应二进制 → 校验 **SHA-256** → **原子替换**自身 → 退出，由 systemd / launchd / Windows 服务在新二进制上自动拉起。公钥为空、验签失败、SHA-256 不符或下载失败都会**放弃更新、保留旧二进制继续运行**（安全兜底），并对同一坏版本做节流。因此发布新版后通常**无需**逐台重跑安装脚本；手动重跑仍有效，用于强制或离线升级。发布端用 Ed25519 私钥对 manifest 签名（私钥不入库，见 `scripts/build-dist.sh` 与 `cmd/ccf-sign`）。Windows 下运行中的 `.exe` 不能原地覆盖，自更新会先把旧 exe 改名为唯一的 `.old-<时间戳>` 再写入新 exe，退出后由服务拉起，残留的 `.old-*` 后续清扫。

### 3.6 卸载 Agent

先在网页“机器管理”里**吊销**这台机器（否则它会一直以“离线”显示）。然后在机器上：

**Linux（systemd 用户服务）**

```sh
systemctl --user disable --now cc-fleet-agent
rm -f ~/.config/systemd/user/cc-fleet-agent.service
systemctl --user daemon-reload
rm -f ~/.local/bin/cc-fleet-agent
rm -rf ~/.config/cc-fleet
# 可选：如果该用户没有其他需要常驻的用户服务
# sudo loginctl disable-linger $(id -un)
```

**Linux（无 systemd）和 Android（Termux）**

```sh
kill "$(cat ~/.config/cc-fleet/run.pid)"   # 先停守护脚本，否则 agent 会被重新拉起
rm -f ~/.termux/boot/cc-fleet
pkill -u "$(id -u)" -x cc-fleet-agent
rm -f ~/.local/bin/cc-fleet-agent
rm -rf ~/.config/cc-fleet
```

**macOS（launchd）**

```sh
launchctl bootout gui/$(id -u)/com.ccfleet.agent
rm -f ~/Library/LaunchAgents/com.ccfleet.agent.plist
rm -f ~/.local/bin/cc-fleet-agent
rm -rf ~/.config/cc-fleet
```

**Windows（服务）** —— 在管理员 PowerShell 里：

```powershell
& "$env:LOCALAPPDATA\cc-fleet\cc-fleet-agent.exe" service uninstall
Remove-Item -Recurse "$env:LOCALAPPDATA\cc-fleet"
```

卸载不会结束任何 tmux/screen 会话；需要时自己 `tmux kill-session -t <名字>` / `screen -S <名字> -X quit`。Windows 上卸载服务会一并结束 agent 自管的 ConPTY 会话（它们随 agent 进程存续）。

---

## 4. 排障清单

先看日志：

```sh
journalctl -u cc-fleet-hub -f                 # Hub
journalctl --user -u cc-fleet-agent -f        # Agent (Linux)
tail -f ~/.config/cc-fleet/agent.log          # Agent (macOS / nohup)
sudo tail -f /var/log/nginx/error.log         # nginx
```

| 现象 | 可能原因 | 处理 |
|---|---|---|
| **网页 502 Bad Gateway** | Hub 没在运行，或 nginx `proxy_pass` 与 `--listen` 不一致 | `systemctl status cc-fleet-hub`；`curl -sI http://127.0.0.1:8787/`；看 `journalctl -u cc-fleet-hub` 是否有 `--dist: …` 之类的启动错误 |
| **机器一直“从未连接”/“离线”** | agent 没运行 | `systemctl --user status cc-fleet-agent`，看日志 |
| | token 错或已吊销：日志 `token 被拒绝（可能已吊销）… HTTP 401`，之后**每 5 分钟**才重试 | 重新添加机器、重跑安装命令（[3.4](#34-换-token)）。Hub 日志对应 `agent connection with invalid token` |
| | 反代没升级 WebSocket：日志 `agent: disconnected: dial …: websocket: bad handshake (HTTP 4xx/5xx)` | 检查 nginx `/ws/` 段的 `Upgrade`/`Connection` 头 |
| | SSH 退出后 agent 就停了 | 未开启 linger：`sudo loginctl enable-linger $(id -un)` |
| | `systemctl --user` 报 `Failed to connect to bus`（如经 `su`/`sudo -u` 进入） | 用该用户直接 SSH 登录后再执行安装；或先 `enable-linger` 后重新登录 |
| | 机器每隔约 1 分钟掉线重连 | 反代对 `/ws/` 的读超时太短，设 `proxy_read_timeout 3600s` |
| | 两处跑着同名 agent，互相挤掉 | Hub 只保留最新连接。停掉多余的那个（例如前台调试的） |
| **浏览器 401 / 被踢回登录页** | 登录过期（空闲 12 小时或满 7 天）；Hub 重启过；在别处改过密码；用户被删除 | 重新登录 |
| | 一个用户都没有 | `cc-fleet-hub user add … --data /var/lib/cc-fleet-hub` |
| **登录提示 too many failed logins（429）** | 1 分钟内同一 IP 失败 10 次，锁 5 分钟；或同一 IP 并发登录超过 2 个 | 等 5 分钟。反代后没加 `--trusted-proxy` 时所有人共用一个 IP 桶，务必加上 |
| **终端总是“快照模式”，提示“无法建立终端连接”** | WebSocket 未升级，或 Host 没透传导致同源校验 403 | nginx `/ws/` 段补齐 `Upgrade`、`Connection`、`Host $host` |
| **终端提示“连接超时”后进入快照模式** | 10 秒内没收到任何终端输出：attach 失败或机器很慢 | 菜单 → 重试实时终端；看 agent 日志 |
| **screen 会话没有预览（“（无预览）”）** | 预览每 20 秒刷新一次，刚创建的会话要等一会 | 稍等 |
| | agent 用了 `--screen-preview=false` | 去掉该参数 |
| | 该会话各窗口尺寸不一致；或 screenrc 设了 `autodetach off` 且会话处于 Detached；或截屏后发现窗口尺寸变了（此后该会话不再截屏，直到 agent 重启） | 属于保护措施，打开会话页查看即可 |
| **中文乱码 / 方块** | `agent.env` 里 `LANG` 是 `C`/`POSIX` | 改成 `LANG='C.UTF-8'`（或 `zh_CN.UTF-8`），重启 agent；已有会话需在会话里重新 `export LANG=…` 或重建 |
| | 手机缺少等宽中文字体，显示错位 | 属于字体问题，内容本身正确；可调小字号 |
| **新建会话报 `cwd "…" is not a directory`** | 工作目录不存在（`~` 会展开为家目录） | 改成存在的目录 |
| **新建会话后 `claude`/`codex` 找不到** | 服务的 `PATH` 不含它的目录（会话用登录 shell，一般会读 `~/.profile`；没写在 profile 里的 PATH 不生效） | 把路径加入 `~/.profile`，或编辑 `agent.env` 的 `PATH` 后重启 agent |
| **`/dl/install.sh` 404** | `serve` 没加 `--dist`，或文件不在该目录第一层 | 见 [2.5](#25-serve-参数) |
| **手机上无法“添加到主屏幕”成 App** | 不是 HTTPS（service worker 只在安全上下文注册） | 部署 HTTPS |
