#!/bin/sh
# cc-fleet agent installer (Linux / macOS / Android with Termux).
#
#   curl -fsSL https://HUB/dl/install.sh | CCF_HUB=https://HUB CCF_TOKEN=ccf_... sh
#
# Installs ~/.local/bin/cc-fleet-agent, stores the hub URL and token in
# ~/.config/cc-fleet/agent.env (mode 0600) and runs the agent as a per-user
# service (systemd --user on Linux, launchd on macOS, a restart loop on Android
# and on Linux without systemd). Re-running upgrades the
# binary and/or replaces the token. Nothing is installed system-wide.
set -eu

say() { printf '[cc-fleet] %s\n' "$*"; }
die() { printf '[cc-fleet] 错误: %s\n' "$*" >&2; exit 1; }

[ -n "${CCF_HUB:-}" ] || die "需要环境变量 CCF_HUB（例如 https://cc-tools.example.com）"
[ -n "${CCF_TOKEN:-}" ] || die "需要环境变量 CCF_TOKEN（在网页「机器管理 → 添加机器」中生成）"
case "$CCF_TOKEN" in ccf_*) ;; *) die "CCF_TOKEN 格式不对（应以 ccf_ 开头）" ;; esac
CCF_HUB=${CCF_HUB%/}
[ "$(id -u)" != 0 ] || say "警告: 正以 root 运行；agent 将以 root 身份管理 root 的会话"

os=$(uname -s | tr 'A-Z' 'a-z')
case "$os" in linux|darwin) ;; *) die "暂不支持的系统: $os（目前支持 Linux / macOS / Android）" ;; esac
case "$(uname -o 2>/dev/null)" in Android) os=android ;; esac
arch=$(uname -m)
case "$arch" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) die "暂不支持的 CPU 架构: $arch" ;;
esac
command -v curl >/dev/null 2>&1 || die "需要 curl"
if [ "$os" = android ]; then
  case "${PREFIX:-}" in */com.termux/*) ;; *) die "请在 Termux 里运行" ;; esac
  [ "$arch" = arm64 ] || die "Android 只支持 64 位 ARM 手机"
  if ! command -v tmux >/dev/null 2>&1 || ! command -v pkill >/dev/null 2>&1; then
    say "安装 tmux ..."
    # stdin is this script when run as "curl | sh": keep pkg away from it.
    pkg install -y tmux procps </dev/null || die "安装 tmux 失败，请先运行: pkg update && pkg install tmux procps"
  fi
fi
if ! command -v tmux >/dev/null 2>&1 && ! command -v screen >/dev/null 2>&1; then
  say "提示: 本机未安装 tmux 或 screen，安装后才能新建/管理会话"
fi

bindir="$HOME/.local/bin"
confdir="$HOME/.config/cc-fleet"
bin="$bindir/cc-fleet-agent"
mkdir -p "$bindir" "$confdir"

say "下载 cc-fleet-agent ($os/$arch) ..."
tmp=$(mktemp "${TMPDIR:-/tmp}/cc-fleet-agent.XXXXXX")
trap 'rm -f "$tmp"' EXIT
curl -fsSL "$CCF_HUB/dl/cc-fleet-agent-$os-$arch" -o "$tmp" || die "下载失败: $CCF_HUB/dl/cc-fleet-agent-$os-$arch"
chmod 755 "$tmp"
"$tmp" --version >/dev/null 2>&1 || die "下载的程序无法运行"
mv -f "$tmp" "$bin"
trap - EXIT

# Environment for the service. PATH/LANG/SHELL are captured from this shell so
# tmux/screen/claude/codex resolve the same way as in an interactive login.
umask 077
envfile="$confdir/agent.env"
{
  printf "CCF_HUB='%s'\n" "$CCF_HUB"
  printf "CCF_TOKEN='%s'\n" "$CCF_TOKEN"
  printf "PATH='%s'\n" "$bindir:$PATH"
  printf "LANG='%s'\n" "${LANG:-C.UTF-8}"
  printf "SHELL='%s'\n" "${SHELL:-/bin/sh}"
  if [ "$os" = android ]; then
    printf "PREFIX='%s'\n" "$PREFIX"
    printf "TMPDIR='%s'\n" "${TMPDIR:-$PREFIX/tmp}"
  fi
} > "$envfile"
chmod 600 "$envfile"
umask 022

# start_loop runs the agent without a service manager: a small loop restarts it
# when it exits, which is also how an automatic update takes effect.
start_loop() {
  cat > "$confdir/run.sh" <<'EOF'
#!/bin/sh
# Written by cc-fleet install.sh. Keeps cc-fleet-agent running (one instance).
dir="$HOME/.config/cc-fleet"
old=$(cat "$dir/run.pid" 2>/dev/null)
if [ -n "$old" ] && [ "$old" != "$$" ] && tr '\0' ' ' <"/proc/$old/cmdline" 2>/dev/null | grep -q 'cc-fleet/run\.sh'; then
  exit 0
fi
echo $$ >"$dir/run.pid"
set -a; . "$dir/agent.env"; set +a
while :; do
  if [ "$(wc -c <"$dir/agent.log" 2>/dev/null || echo 0)" -gt 5000000 ]; then : >"$dir/agent.log"; fi
  "$HOME/.local/bin/cc-fleet-agent" >>"$dir/agent.log" 2>&1
  sleep 5
done
EOF
  old=$(cat "$confdir/run.pid" 2>/dev/null) || old=
  if [ -n "$old" ] && tr '\0' ' ' <"/proc/$old/cmdline" 2>/dev/null | grep -q 'cc-fleet/run\.sh'; then
    kill "$old" 2>/dev/null || true
  fi
  rm -f "$confdir/run.pid"
  pkill -u "$(id -u)" -x cc-fleet-agent 2>/dev/null || true
  nohup sh "$confdir/run.sh" </dev/null >/dev/null 2>&1 &
}

if [ "$os" = android ]; then
  termux-wake-lock </dev/null 2>/dev/null || true   # keep running with the screen off
  mkdir -p "$HOME/.termux/boot"
  cat > "$HOME/.termux/boot/cc-fleet" <<EOF
#!$PREFIX/bin/sh
termux-wake-lock
nohup sh "\$HOME/.config/cc-fleet/run.sh" </dev/null >/dev/null 2>&1 &
EOF
  chmod 700 "$HOME/.termux/boot/cc-fleet"
  start_loop
  say "已在后台启动。日志: $confdir/agent.log"
  say "请在手机的电池设置里把 Termux 设为“不限制”，否则锁屏后可能掉线"
  say "想开机自动连接: 再安装 Termux:Boot 并打开一次"
elif [ "$os" = linux ]; then
  if command -v systemctl >/dev/null 2>&1 && systemctl --user show-environment >/dev/null 2>&1; then
    unitdir="$HOME/.config/systemd/user"
    mkdir -p "$unitdir"
    cat > "$unitdir/cc-fleet-agent.service" <<EOF
[Unit]
Description=cc-fleet agent (remote session management)
After=network-online.target

[Service]
EnvironmentFile=%h/.config/cc-fleet/agent.env
ExecStart=%h/.local/bin/cc-fleet-agent
Restart=always
RestartSec=5
# tmux/screen servers started by the agent live in this unit's cgroup:
# stop/restart must only kill the agent itself, never the user's sessions.
KillMode=process

[Install]
WantedBy=default.target
EOF
    systemctl --user daemon-reload
    systemctl --user enable cc-fleet-agent.service >/dev/null 2>&1
    systemctl --user restart cc-fleet-agent.service
    if command -v loginctl >/dev/null 2>&1; then
      if [ "$(loginctl show-user "$(id -un)" -p Linger --value 2>/dev/null)" != yes ]; then
        loginctl enable-linger "$(id -un)" 2>/dev/null \
          || say "提示: 未能开启 linger，注销后 agent 会停止；可执行: sudo loginctl enable-linger $(id -un)"
      fi
    fi
    say "已安装为 systemd 用户服务: systemctl --user status cc-fleet-agent"
    say "查看日志: journalctl --user -u cc-fleet-agent -f"
  else
    start_loop
    say "未检测到 systemd 用户服务，已在后台启动（重启后需重新运行本脚本）。日志: $confdir/agent.log"
  fi
else
  plist="$HOME/Library/LaunchAgents/com.ccfleet.agent.plist"
  mkdir -p "$HOME/Library/LaunchAgents"
  cat > "$plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>com.ccfleet.agent</string>
  <key>ProgramArguments</key>
  <array>
    <string>/bin/sh</string><string>-c</string>
    <string>set -a; . "\$HOME/.config/cc-fleet/agent.env"; set +a; exec "\$HOME/.local/bin/cc-fleet-agent"</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>AbandonProcessGroup</key><true/>
  <key>StandardOutPath</key><string>$confdir/agent.log</string>
  <key>StandardErrorPath</key><string>$confdir/agent.log</string>
</dict>
</plist>
EOF
  launchctl bootout "gui/$(id -u)/com.ccfleet.agent" 2>/dev/null || true
  launchctl print "gui/$(id -u)" >/dev/null 2>&1 ||
    die "这个用户还没有登录 Mac 桌面。请先在屏幕上登录一次，再重新运行本命令"
  # bootout returns before the old job is gone; bootstrap fails until then.
  ok=
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    if launchctl bootstrap "gui/$(id -u)" "$plist" 2>/dev/null; then ok=1; break; fi
    sleep 1
  done
  [ -n "$ok" ] || launchctl bootstrap "gui/$(id -u)" "$plist" || die "启动 launchd 服务失败，原因见上"
  say "已安装为 launchd 服务: launchctl print gui/$(id -u)/com.ccfleet.agent"
  say "日志: $confdir/agent.log"
fi
say "完成。几秒后刷新网页即可看到这台机器。"
