# cc-fleet 远程桌面（自建 RustDesk 中继）

相关文档：[安装部署](INSTALL.md) · [使用文档](USAGE.md) · [接口契约](PROTOCOL.md) · [项目首页](../README.md)

cc-fleet **不内置**图形远程桌面，而是对接 [RustDesk](https://rustdesk.com/)：

- **中继（hbbs/hbbr）由你自行部署**（本文给出 docker 步骤）。
- cc-fleet 只负责**发现与深链**：agent 读出被控端的 RustDesk 设备 id，web 控制页的「远程桌面」面板显示 id 并给出 `rustdesk://<id>` 深链，点击在**你（控制端）本地**的 RustDesk 客户端发起直连。
- cc-fleet **不会**改写 agent 机器上的 RustDesk 配置（只读设备 id）。中继地址 / Key 需要你在两端 RustDesk 客户端里自行填写。

> 关键前提：**被控端与控制端的 RustDesk 必须指向同一台自建中继、填入相同的 Key**，否则深链点开也连不通。

---

## 目录

1. [整体结构](#1-整体结构)
2. [自建中继（docker 部署 hbbs/hbbr）](#2-自建中继docker-部署-hbbshbbr)
3. [拿到服务器公钥（Key）](#3-拿到服务器公钥key)
4. [被控端配置（agent 机器）](#4-被控端配置agent-机器)
5. [控制端配置（你的电脑）](#5-控制端配置你的电脑)
6. [在 cc-fleet 里使用深链](#6-在-cc-fleet-里使用深链)
7. [排障](#7-排障)

---

## 1. 整体结构

```
控制端 RustDesk ─┐                        ┌─ 被控端 RustDesk（装在 agent 机器上）
                 │                        │
                 └──→  自建中继服务器  ←──┘
                       hbbs :21115/21116/21118 (tcp) 21116 (udp)
                       hbbr :21117 (+21119 tcp)
```

- **hbbs**：ID / 信令服务器（注册、打洞、建连协商）。
- **hbbr**：中继服务器（打洞失败时转发流量）。
- cc-fleet 的 hub / agent 与 RustDesk 中继**互不相关**：RustDesk 走自己的端口与连接，cc-fleet 只提供 id 和深链。

需要开放的端口（在中继服务器的防火墙 / 安全组放行）：

| 端口 | 协议 | 用途 |
|---|---|---|
| 21115 | TCP | hbbs：NAT 类型测试 |
| 21116 | TCP + UDP | hbbs：TCP 打洞/连接，UDP ID 注册与心跳 |
| 21117 | TCP | hbbr：中继转发 |
| 21118 | TCP | hbbs：Web 客户端（可选） |
| 21119 | TCP | hbbr：Web 客户端（可选） |

> 21118 / 21119 仅 Web 客户端需要，用桌面客户端可不开。

---

## 2. 自建中继（docker 部署 hbbs/hbbr）

官方镜像为 `rustdesk/rustdesk-server`。最简单的方式是 docker compose，在中继服务器上新建 `docker-compose.yml`：

```yaml
services:
  hbbs:
    image: rustdesk/rustdesk-server:latest
    container_name: hbbs
    command: hbbs            # 若要强制全部走中继、不打洞可加: hbbs -r <中继服务器公网IP或域名>:21117
    network_mode: host       # host 网络最省心，端口与上表一致
    volumes:
      - ./data:/root
    restart: unless-stopped

  hbbr:
    image: rustdesk/rustdesk-server:latest
    container_name: hbbr
    command: hbbr
    network_mode: host
    volumes:
      - ./data:/root
    restart: unless-stopped
```

启动：

```bash
docker compose up -d
docker compose logs -f hbbs   # 看启动日志
```

说明：

- `network_mode: host` 时容器直接用宿主机端口，无需逐个 `-p` 映射；若你的环境不支持 host 网络，改成 `ports:` 把上表端口逐一映射（TCP/UDP 都要）。
- `command: hbbs -r <relay-host>:21117` 的 `-r` 用来告诉 hbbs 中继地址；多数情况下客户端会自动发现，可先不加。
- `-k <key>`：hbbs/hbbr 都支持 `-k _` 自动生成固定密钥对（推荐），或 `-k <你的公钥>` 指定。不加 `-k` 时首次启动会在数据目录生成一对密钥。两个容器共用同一个 `./data` 卷即可共享密钥。
  - 加密钥对示例：把两个 `command` 分别写成 `hbbs -k _` 和 `hbbr -k _`。
- 数据目录 `./data` 会生成 `id_ed25519` / `id_ed25519.pub` 等文件，**务必持久化并备份**（丢了公钥，所有客户端都要重配）。

---

## 3. 拿到服务器公钥（Key）

两端客户端都要填**同一个公钥**，中继才会信任并建连。

```bash
# 在中继服务器的数据目录（上面的 ./data）里
cat data/id_ed25519.pub
```

输出的一串 base64（形如 `xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx=`）就是 **Key**。也可以从 hbbs 启动日志里看到 `Key: xxxx=`。

---

## 4. 被控端配置（agent 机器）

在要被远程控制的机器上安装 RustDesk 客户端，并指向你的自建中继：

1. 安装 RustDesk（各平台安装包见官网；Linux 亦可用发行版包）。
2. 打开 RustDesk → 主界面左上角菜单 → **ID/Relay Server（ID/中继服务器）**，填：
   - **ID Server**：`<中继服务器公网IP或域名>`（端口默认 21116，一般不用写端口）
   - **Relay Server**：留空或同上 `<中继服务器>`
   - **Key**：第 3 步拿到的公钥
3. 保存后，主界面会显示本机的**设备 id**（9–10 位数字）。
4. 建议设置**固定密码**（无人值守访问），否则每次连接需要被控端确认。

> cc-fleet agent 读取 id 的方式（只读，不改配置）：优先执行 `rustdesk --get-id`；取不到时按平台扫描 RustDesk 配置文件 `RustDesk2.toml` 里的 `id =` 行：
> - Linux：`~/.config/rustdesk/RustDesk2.toml`（服务化运行时可能是 `/root/.config/rustdesk/RustDesk2.toml`）
> - macOS：`~/Library/Preferences/com.carriez.RustDesk/RustDesk2.toml`
> - Windows：`%APPDATA%\RustDesk\config\RustDesk2.toml`
>
> 若 agent 以某个用户运行而 RustDesk 装在另一个用户下，agent 可能读不到 id——此时 web 面板会提示「已安装但无法读取设备 id」，请到 RustDesk 界面手动查看。

---

## 5. 控制端配置（你的电脑）

在你**本地**（即点击深链的浏览器所在机器）也安装 RustDesk，并指向**同一台中继、填同一个 Key**（步骤同第 4 节的 ID/Relay Server/Key）。

深链 `rustdesk://<id>` 依赖本机已注册 `rustdesk://` 协议——安装官方客户端后通常会自动注册。若点击深链没反应，手动打开 RustDesk、输入对方 id、点连接即可。

---

## 6. 在 cc-fleet 里使用深链

1. 登录 cc-fleet web，进入目标机器的**控制页**（总览里机器卡片的「⚙ 控制」）。
2. 切到顶部导航的 **「远程桌面」** 面板。该面板调用 `rustdesk.info`（见 [PROTOCOL.md §13.2](PROTOCOL.md)）：
   - **未安装**：提示本机未检测到 RustDesk，并指向本文。
   - **已安装、拿到 id**：显示设备 id（可一键复制），并给出 **「打开远程桌面」** 深链按钮；点击在你本地 RustDesk 直连该设备。
   - **已安装、读不到 id**：提示去 RustDesk 界面查看 id。
3. 面板会始终提醒：控制端与被控端需配置**同一自建中继**（即本文）。

---

## 7. 排障

- **深链点了没反应**：本机未安装 RustDesk 或未注册 `rustdesk://` 协议。手动打开客户端、输入 id 连接；或重装官方客户端。
- **能看到 id 但连不上**：十有八九是两端中继 / Key 不一致，或中继端口没放行。核对第 4、5 节的 ID Server 与 Key，确认 21115–21117（必要时 21118/21119）TCP/UDP 都开放。
- **web 面板显示「无法读取设备 id」**：agent 运行用户与 RustDesk 安装用户不一致，或 RustDesk 尚未首次启动生成配置。到被控端 RustDesk 界面查看 id，或让 agent 以装了 RustDesk 的用户运行。
- **总是走中继、速度慢**：说明 P2P 打洞失败（常见于双方都在严格 NAT 后）。属正常回退；如需强制可用 hbbs 的 `-r` 固定中继地址，带宽由你的中继服务器承担。
- **换过中继服务器 / 丢了公钥**：所有客户端都要用新公钥重配。务必备份中继数据目录里的 `id_ed25519*`。

---

> 安全提示：自建中继与 RustDesk 客户端的安全由你自行负责（固定密码、Key 保密、端口暴露范围）。cc-fleet 仅提供设备 id 发现与深链，不代管 RustDesk 的任何凭据。
