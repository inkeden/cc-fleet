#!/bin/sh
# cc-fleet hub installer (Linux x86_64 or ARM64, with systemd).
#
#   sudo ./install-hub.sh                              LAN: http://<this machine's IP>:8787
#   sudo ./install-hub.sh https://fleet.example.com    your own address (domain or public IP)
#
# For https put the certificate next to this script as cert.pem (full chain)
# and key.pem. Re-run any time to upgrade, change the address or renew the
# certificate; users, machines and passwords are kept.
set -eu

say()  { printf '[cc-fleet] %s\n' "$*"; }
warn() { printf '[cc-fleet] 警告: %s\n' "$*" >&2; }
die()  { printf '[cc-fleet] 错误: %s\n' "$*" >&2; exit 1; }

src=$(cd "$(dirname "$0")" && pwd)
prefix=/opt/cc-fleet
data=/var/lib/cc-fleet-hub
unit=/etc/systemd/system/cc-fleet-hub.service
svcuser=cc-fleet
marker='# managed by cc-fleet install-hub.sh'
case "$(uname -m)" in
  x86_64|amd64)  arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *)             arch= ;;
esac
new="$src/cc-fleet-hub-linux-$arch"

# --- checks: nothing on the system is changed before they all pass ----------
[ $# -le 1 ] || die "用法: sudo ./install-hub.sh [网址]"
case "${1:-}" in -*) die "用法: sudo ./install-hub.sh [网址]" ;; esac
[ "$(id -u)" = 0 ] || die "请用 sudo 运行"
[ "$(uname -s)" = Linux ] && [ -n "$arch" ] || die "Hub 只支持 64 位 Linux（x86_64 或 ARM64），本机是 $(uname -s) $(uname -m)"
[ -d /run/systemd/system ] || die "需要 systemd"
for f in "cc-fleet-hub-linux-$arch" install.sh install.ps1 install-vnc.ps1 VERSION manifest.json; do
  [ -f "$src/$f" ] || die "安装包不完整，缺少 $f（请完整解压后再运行）"
done

managed=0
if [ -f "$unit" ] && grep -qxF "$marker" "$unit"; then
  managed=1
elif [ -e "$unit" ] || [ -e "$prefix/bin/cc-fleet-hub" ] || [ -e "$data/config.json" ]; then
  die "本机已有手动安装的 Hub，为避免覆盖已停止。请按 docs/INSTALL.md 的手动方式升级"
fi

is_private() {
  case "$1" in
    10.*|192.168.*|127.*|169.254.*|172.1[6-9].*|172.2[0-9].*|172.3[01].*) return 0 ;;
    100.6[4-9].*|100.[7-9][0-9].*|100.1[01][0-9].*|100.12[0-7].*) return 0 ;;
  esac
  return 1
}

url=${1:-}
if [ -z "$url" ] && [ -f "$data/server.json" ]; then
  url=$("$prefix/bin/cc-fleet-hub" config url --data "$data") || die "$data/server.json 有误，请带上网址重新运行"
fi
if [ -z "$url" ]; then
  ip=$(ip -4 route get 1.1.1.1 2>/dev/null | sed -n 's/.* src \([0-9.]*\).*/\1/p' | head -n1)
  [ -n "$ip" ] || ip=$(hostname -I 2>/dev/null | tr ' ' '\n' | grep -E '^[0-9]+\.' | head -n1) || true
  [ -n "$ip" ] || die "没能识别内网 IP，请指定网址，例如: sudo ./install-hub.sh http://192.168.1.10:8787"
  is_private "$ip" || die "本机 IP $ip 是公网地址，请准备证书后指定网址: sudo ./install-hub.sh https://$ip"
  url="http://$ip:8787"
fi

# Validate the address and certificate in a scratch directory first.
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
chmod 755 "$new"   # run in place: /tmp is often mounted noexec
"$new" help >/dev/null 2>&1 || die "无法运行 $new；如果安装包在 /tmp 里，请移到家目录再试"
mkdir -p "$tmp/data/tls"
if [ -f "$src/cert.pem" ] && [ -f "$src/key.pem" ]; then
  certdir=$src
else
  certdir="$data/tls"
fi
case "$url" in
  [Hh][Tt][Tt][Pp][Ss]://*)
    if [ ! -f "$certdir/cert.pem" ] || [ ! -f "$certdir/key.pem" ]; then
      die "https 需要证书: 请把证书（完整链）和私钥放到 $src/，命名为 cert.pem 和 key.pem"
    fi
    cp "$certdir/cert.pem" "$certdir/key.pem" "$tmp/data/tls/" ;;
esac
url=$("$new" config url "$url" --data "$tmp/data") || die "网址或证书不可用，原因见上"

scheme=${url%%://*}
hostport=${url#*://}
case "$hostport" in
  \[*\]:*) host=${hostport%:*}; port=${hostport##*:} ;;
  \[*\])   host=$hostport; port= ;;
  *:*)     host=${hostport%:*}; port=${hostport##*:} ;;
  *)       host=$hostport; port= ;;
esac
if [ -z "$port" ]; then
  if [ "$scheme" = https ]; then port=443; else port=80; fi
fi
# A re-run on the same address finds the port held by the hub itself.
current=
if [ "$managed" = 1 ] && systemctl is-active --quiet cc-fleet-hub; then
  current=$("$new" config url --data "$data" 2>/dev/null) || current=
fi
if [ "$url" != "$current" ] && command -v ss >/dev/null 2>&1; then
  if ss -Hltnp "sport = :$port" | grep -v '"cc-fleet-hub"' | grep -q .; then
    die "端口 $port 已被其他程序占用，请换一个端口，例如 $scheme://$host:8443"
  fi
fi

# --- install -----------------------------------------------------------------
say "安装 Hub $(cat "$src/VERSION") ..."
getent group "$svcuser" >/dev/null || groupadd --system "$svcuser"
id "$svcuser" >/dev/null 2>&1 ||
  useradd --system --gid "$svcuser" --home-dir "$data" --no-create-home --shell /usr/sbin/nologin "$svcuser"
install -d -m 755 "$prefix" "$prefix/bin" "$prefix/dist"
install -d -o "$svcuser" -g "$svcuser" -m 700 "$data" "$data/tls"

# The unit goes first: if anything below fails, a re-run recognises the install.
cat > "$unit" <<UNIT
$marker
[Unit]
Description=cc-fleet hub (multi-machine session management)
After=network-online.target
Wants=network-online.target

[Service]
User=$svcuser
Group=$svcuser
ExecStart=$prefix/bin/cc-fleet-hub serve --data $data --dist $prefix/dist
Restart=always
RestartSec=3
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
ReadWritePaths=$data
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
RestrictSUIDSGID=yes
LockPersonality=yes
UMask=0077

[Install]
WantedBy=multi-user.target
UNIT
chmod 644 "$unit"

install -m 755 "$new" "$prefix/bin/cc-fleet-hub"
install -m 755 "$src"/cc-fleet-agent-* "$src/install.sh" "$prefix/dist/"
install -m 644 "$src/install.ps1" "$src/install-vnc.ps1" "$src/manifest.json" "$src/VERSION" "$prefix/dist/"
if [ "$scheme" = https ] && [ "$certdir" = "$src" ]; then
  install -o "$svcuser" -g "$svcuser" -m 600 "$src/cert.pem" "$src/key.pem" "$data/tls/"
fi

# The hub must own its data files, so its CLI always runs as the service user.
hub() { (cd / && setpriv --reuid="$svcuser" --regid="$svcuser" --clear-groups "$prefix/bin/cc-fleet-hub" "$@" --data "$data"); }
hub config url "$url" >/dev/null
password=
if [ -z "$(hub user list 2>/dev/null)" ]; then
  password=$(hub user add admin --admin --random 2>/dev/null) || die "创建管理员失败"
fi

systemctl daemon-reload
systemctl enable cc-fleet-hub >/dev/null 2>&1
systemctl restart cc-fleet-hub

# --- self-check --------------------------------------------------------------
ok=0
for _ in 1 2 3 4 5 6 7 8 9 10; do
  sleep 1
  if ! command -v curl >/dev/null 2>&1; then
    if systemctl is-active --quiet cc-fleet-hub; then ok=1; fi
  elif curl -ksS --noproxy '*' -o /dev/null --max-time 3 "$scheme://127.0.0.1:$port/" 2>/dev/null; then
    ok=1; break
  fi
done

echo
if [ "$ok" = 1 ]; then
  say "安装完成"
else
  journalctl -u cc-fleet-hub -n 15 --no-pager >&2 || true
fi
echo "  网址:   $url"
if [ -n "$password" ]; then
  echo "  用户名: admin"
  echo "  密码:   $password   （只显示这一次，请保存）"
else
  echo "  用户和密码保持不变"
fi
echo
[ "$ok" = 1 ] || die "Hub 没有正常启动，原因见上面的日志"
say "请确认防火墙/安全组已放行 TCP $port。然后用浏览器打开网址，点「添加机器」"

if [ "$scheme" = https ]; then
  if command -v curl >/dev/null 2>&1 &&
     ! curl -sS --noproxy '*' -o /dev/null --max-time 5 --resolve "$host:$port:127.0.0.1" "$url/" 2>/dev/null; then
    warn "系统不信任这张证书（自签名、过期或缺少中间证书），被控机器会连接失败"
  fi
elif is_private "$host"; then
  say "这是内网地址，只有同一内网（或 VPN）里的机器和手机能访问"
else
  warn "http 不加密，密码和终端内容可能被窃听；公网请改用 https"
fi
