# cc-fleet

**English** | [简体中文](README.zh-CN.md)

**See and control every tmux / screen session on all your machines from one web page, including Claude Code, Codex CLI and long-running jobs. Built for phones first.**

Your machines can be anywhere, including behind NAT. A small agent on each one connects out to your own hub, so they need no public IP, port forwarding or VPN.

| Sessions | Machines | Approve from your phone |
|---|---|---|
| ![Session overview](docs/images/mobile-overview.png) | ![Machine list](docs/images/mobile-machines.png) | ![Approval buttons](docs/images/mobile-approval.png) |

Screenshots use test data. The web interface and the installers are currently in Chinese only.

## Features

- **All sessions in one place**: every tmux and screen session, grouped by machine, with its directory, command and last output line. Search and filter by status.
- **Live terminal**: open any session in the browser alongside existing attachments, or view it read-only. Touch keys for Esc, Tab, Ctrl and arrows.
- **Claude Code and Codex aware**: shows whether a session is running, waiting for input or waiting for approval. Approve or reject from the page or from a push notification.
- **Session management**: create, rename, end and snapshot sessions, with templates for Claude, Codex and a plain shell.
- **System tools**: processes, services, metrics, files, `tail -f` and temporary port previews.
- **Remote desktop**: VNC in the browser with nothing to install on the viewing side, or a link into your own RustDesk setup.
- **Recording and replay**: session output is recorded; administrators can replay, search and watch live.
- **Multiple accounts**: each account sees only its own machines. Administrators can manage everything, and actions are audited.
- **Simple to deploy**: the hub and the agent are single Go binaries, and the web app is built into the hub.

## How it works

```mermaid
flowchart LR
    B["Browser / phone"] -->|"HTTPS + WebSocket"| H["Hub<br/>web app, accounts, recordings"]
    A1["Agent on Linux / macOS"] -->|"outbound WebSocket"| H
    A2["Agent on Windows"] -->|"outbound WebSocket"| H
    A1 --- S1["tmux / screen"]
    A2 --- S2["ConPTY sessions"]
```

Sessions run on your machines, not in the hub. Restarting the hub does not end them, and neither does restarting an agent on Linux or macOS.

## Supported platforms

| Role | Platforms |
|---|---|
| Hub | Linux x86_64 or ARM64, with systemd |
| Controlled machine | Linux, macOS and Windows (x86_64, ARM64); Android ARM64 inside Termux, command line only |
| Controlling device | Any modern browser on a phone, tablet or computer |

The macOS agent, the Android agent and the ARM64 hub build and pass automated checks, but have not yet been tested on real devices.

## Quick start

### 1. Build the package

You need Git and Go 1.22.12 or later. No C compiler or Node.js is required.

```sh
git clone https://github.com/inkeden/cc-fleet.git
cd cc-fleet
sh scripts/build-dist.sh
```

This creates `dist/cc-fleet-hub-linux.tar.gz`, which contains the hub and the agents for every platform.

### 2. Install the hub

Copy the package to a Linux server, then:

```sh
tar xzf cc-fleet-hub-linux.tar.gz && cd cc-fleet-hub
```

Run the one line that matches how you will reach it:

```sh
sudo ./install-hub.sh                             # private IP, detected automatically
sudo ./install-hub.sh https://fleet.example.com   # your own domain
sudo ./install-hub.sh https://203.0.113.10        # public IP
```

For `https`, first put a trusted certificate and its key in the same directory as `cert.pem` and `key.pem`. The installer prints the address, the user name and a password that is shown only once.

### 3. Add machines

Open the address, sign in, and go to **机器管理 (Machines) → 添加机器 (Add machine)**. Enter a name, choose the system, and run the command it shows on that machine.

### 4. Use it from your phone

Open the same address in the phone's browser. Over HTTPS you can also add it to the home screen and turn on notifications.

Already running nginx, or have no domain? See [manual deployment](docs/INSTALL.md#2-部署-hub) and [Tailscale](docs/INSTALL.md#210-无域名部署tailscale).

## Upgrading

- **Hub**: build a new package, extract it on the server and run `sudo ./install-hub.sh` again. Accounts, machines and passwords are kept.
- **Agents**: rerun the install command on each machine. Automatic updates only accept releases signed with the key that matches the public key built into the agent, so they do not work for your own builds until you [set up your own key](docs/INSTALL.md#35-升级-agent).

## Security and privacy

Anyone who can sign in can run commands on that account's machines. Please read this before you expose a hub to the internet.

- **Use HTTPS** for anything beyond a trusted private network.
- **Recording is on by default.** Output from every session is stored on the hub with no time limit, and people using a session are not told. Turn it off per machine on the web page, or for the whole hub with `--record=false`. Check the rules that apply to you before recording other people.
- **Administrators can see and control all accounts' machines** by design.
- **Accounts are separated per machine.** Two accounts whose agents run as the same system user on one machine see the same sessions, so give each person their own system user.
- **Run agents as a normal user.** An agent running as root gives its account control of the whole machine.
- **Port previews are public links.** Anyone who has the link can open it until it expires or is revoked.

If you find a vulnerability, do not post the details in a public issue. Use private vulnerability reporting under the repository's **Security** tab if it is enabled.

## Development

```sh
go vet ./cmd/... ./internal/...
go test -short ./...
```

Read the [test safety rules](docs/DEVELOPMENT.md#5-测试安全规则) before you run the full test suite or a development agent on a machine with sessions you care about.

## Documentation

The detailed documentation is currently in Chinese.

| Document | Contents |
|---|---|
| [INSTALL](docs/INSTALL.md) | Installation, HTTPS, upgrades, removal and troubleshooting |
| [USAGE](docs/USAGE.md) | Every page and the command line |
| [GUIDE](docs/GUIDE.md) | Concepts, permissions, recording, limitations and FAQ |
| [ARCHITECTURE](docs/ARCHITECTURE.md) | Components, protocols and security design |
| [PROTOCOL](docs/PROTOCOL.md) | WebSocket messages and HTTP API |
| [DEVELOPMENT](docs/DEVELOPMENT.md) | Code layout, testing and releases |
| [RUSTDESK](docs/RUSTDESK.md) | Using your own RustDesk relay |
| [PRODUCT](docs/PRODUCT.md), [PROJECT](docs/PROJECT.md), [DESIGN](docs/DESIGN.md) | Product scope, project history and the original design |

## License

[MIT](LICENSE). Bundled third-party code keeps its own license; see [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
