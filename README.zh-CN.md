# cc-fleet

[English](README.md) | **简体中文**

**在一个网页上查看和控制所有机器的 tmux / screen 会话，包括 Claude Code、Codex CLI 和长时间运行的任务。优先为手机设计。**

机器可以在任何地方，在 NAT 后面也可以。每台机器上的 Agent 会主动连接你自己的 Hub，不需要公网 IP、端口映射或 VPN。

| 会话总览 | 机器管理 | 在手机上批准 |
|---|---|---|
| ![会话总览](docs/images/mobile-overview.png) | ![机器管理](docs/images/mobile-machines.png) | ![批准按钮](docs/images/mobile-approval.png) |

截图使用测试数据。网页界面和安装脚本目前只有中文。

## 功能

- **会话集中查看**：按机器列出所有 tmux 和 screen 会话，显示目录、命令和最后一行输出，可搜索、按状态筛选。
- **实时终端**：在浏览器中打开任意会话，与已有连接共存，也可以只读查看；手机上有 Esc、Tab、Ctrl 和方向键。
- **识别 Claude Code 和 Codex**：显示会话正在运行、等待输入还是等待批准，可在网页或推送通知里直接批准、拒绝。
- **会话管理**：新建、重命名、结束会话和查看快照，自带 Claude、Codex 和 Shell 模板。
- **系统工具**：进程、服务、系统指标、文件、`tail -f` 和临时端口预览。
- **远程桌面**：在浏览器里使用 VNC，控制端不用装软件；也可以跳转到自建的 RustDesk。
- **录制与回放**：录制会话输出，管理员可以回放、搜索和实时旁观。
- **多账号**：每个账号只看到自己的机器；管理员可以管理全部，操作会写入审计日志。
- **部署简单**：Hub 和 Agent 都是单个 Go 程序，网页内置在 Hub 里。

## 工作原理

```mermaid
flowchart LR
    B["浏览器 / 手机"] -->|"HTTPS + WebSocket"| H["Hub<br/>网页、账号、录像"]
    A1["Linux / macOS 上的 Agent"] -->|"主动连接 WebSocket"| H
    A2["Windows 上的 Agent"] -->|"主动连接 WebSocket"| H
    A1 --- S1["tmux / screen"]
    A2 --- S2["ConPTY 会话"]
```

会话运行在你的机器上，不在 Hub 里。重启 Hub 不会结束会话；在 Linux 和 macOS 上，重启 Agent 也不会。

## 支持的平台

| 角色 | 平台 |
|---|---|
| Hub | Linux x86_64 或 ARM64，需要 systemd |
| 被控机器 | Linux、macOS、Windows（x86_64、ARM64）；Android ARM64（在 Termux 里，仅命令行） |
| 控制端 | 手机、平板或电脑上的现代浏览器 |

macOS Agent、Android Agent 和 ARM64 Hub 已能构建并通过自动检查，但尚未在真机上验收。

## 快速开始

### 1. 构建安装包

需要 Git 和 Go 1.22.12 或更高版本，不需要 C 编译器或 Node.js。

```sh
git clone https://github.com/inkeden/cc-fleet.git
cd cc-fleet
sh scripts/build-dist.sh
```

生成的 `dist/cc-fleet-hub-linux.tar.gz` 包含 Hub 和所有平台的 Agent。

### 2. 安装 Hub

把安装包拷到一台 Linux 服务器，然后：

```sh
tar xzf cc-fleet-hub-linux.tar.gz && cd cc-fleet-hub
```

按访问方式选一条运行：

```sh
sudo ./install-hub.sh                             # 内网 IP，自动识别
sudo ./install-hub.sh https://fleet.example.com   # 自己的域名
sudo ./install-hub.sh https://203.0.113.10        # 公网 IP
```

使用 `https` 时，先把受信任的证书和私钥放进同一目录，命名为 `cert.pem`、`key.pem`。安装完成后会显示网址、用户名和密码，密码只显示一次。

### 3. 添加机器

打开网址并登录，进入 **机器管理 → 添加机器**，输入名字、选择系统，再到目标机器上运行显示的命令。

### 4. 用手机控制

在手机浏览器里打开同一个网址。使用 HTTPS 时，还可以添加到主屏幕并开启通知。

已有 nginx，或者没有域名？见[手动部署](docs/INSTALL.md#2-部署-hub)和 [Tailscale](docs/INSTALL.md#210-无域名部署tailscale)。

## 升级

- **Hub**：构建新安装包，在服务器上解压后再运行一次 `sudo ./install-hub.sh`，账号、机器和密码都会保留。
- **Agent**：在每台机器上重跑安装命令。自动更新只接受与 Agent 内置公钥匹配的签名，因此自己构建的版本默认不能自动更新，需要先[配置自己的密钥](docs/INSTALL.md#35-升级-agent)。

## 安全与隐私

能登录的人就能在该账号的机器上执行命令。把 Hub 开放到公网前，请先阅读以下内容。

- **使用 HTTPS**：只有可信内网才适合用 HTTP。
- **默认开启录制**：所有会话的输出都会存到 Hub，没有保留期限，使用会话的人不会收到提示。可以在网页上按机器关闭，或用 `--record=false` 全局关闭。录制他人前请先了解适用的规定。
- **管理员能查看和控制所有账号的机器**，这是设计如此。
- **账号之间按机器隔离**：两个账号的 Agent 若用同一个系统用户运行在同一台机器上，会看到相同的会话。多人共用机器时，每人应使用自己的系统用户。
- **用普通用户运行 Agent**：以 root 运行时，对应账号能控制整台机器。
- **端口预览是公开链接**：在过期或吊销前，拿到链接的人都能打开。

发现漏洞时，请不要在公开 Issue 里写细节。如果仓库 **Security** 页面开启了私密漏洞报告，请从那里提交。

## 开发

```sh
go vet ./cmd/... ./internal/...
go test -short ./...
```

如果机器上有重要的会话，运行完整测试或开发版 Agent 前，请先阅读[测试安全规则](docs/DEVELOPMENT.md#5-测试安全规则)。

## 文档

| 文档 | 内容 |
|---|---|
| [INSTALL](docs/INSTALL.md) | 安装、HTTPS、升级、卸载和排障 |
| [USAGE](docs/USAGE.md) | 各页面和命令行的用法 |
| [GUIDE](docs/GUIDE.md) | 基本概念、权限、录制、已知限制和常见问题 |
| [ARCHITECTURE](docs/ARCHITECTURE.md) | 组件、协议和安全设计 |
| [PROTOCOL](docs/PROTOCOL.md) | WebSocket 消息和 HTTP API |
| [DEVELOPMENT](docs/DEVELOPMENT.md) | 代码结构、测试和发布 |
| [RUSTDESK](docs/RUSTDESK.md) | 使用自建 RustDesk 中继 |
| [PRODUCT](docs/PRODUCT.md)、[PROJECT](docs/PROJECT.md)、[DESIGN](docs/DESIGN.md) | 产品范围、项目历程和早期设计 |

## 许可证

[MIT](LICENSE)。内置的第三方代码沿用各自的许可证，见 [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)。
