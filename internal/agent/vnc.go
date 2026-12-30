package agent

// Browser remote desktop (vnc.open / vnc.info). The agent dials a loopback VNC
// server and bridges it to the hub as a byte stream, reusing the term_out /
// term_in / term_exit frames (so the hub's termStream pump and /ws/vnc need no
// new frame type). Only loopback is dialed — the agent never connects to an
// arbitrary host — so this cannot be used to reach other machines.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"ccfleet/internal/proto"
)

const (
	defaultVNCPort = 5900
	vncDialTimeout = 5 * time.Second
	vncInfoTimeout = 1 * time.Second
	vncReadChunk   = 32 << 10

	vncStartTimeout = 8 * time.Second       // bound on the x11vnc start command
	vncWaitTotal    = 4 * time.Second       // how long to poll for the port after starting
	vncWaitStep     = 250 * time.Millisecond
)

// clampVNCPort returns a valid TCP port, defaulting to 5900 for 0/out-of-range.
func clampVNCPort(p int) int {
	if p <= 0 || p > 65535 {
		return defaultVNCPort
	}
	return p
}

// vncStream bridges one loopback VNC TCP connection to a hub stream id.
type vncStream struct {
	c    *conn
	id   string
	nc   net.Conn
	once sync.Once
}

// openVNC dials 127.0.0.1:<port> and registers the stream. It shares the term
// stream registry's tombstone set so a term_close that raced ahead of a slow
// vnc.open aborts the dial instead of leaking an open socket.
func (c *conn) openVNC(ctx context.Context, p proto.VncOpenParams) (*vncStream, error) {
	port := clampVNCPort(p.Port)
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	d := net.Dialer{Timeout: vncDialTimeout}
	nc, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("dial vnc %s: %w", addr, err)
	}
	s := &vncStream{c: c, id: p.Stream, nc: nc}
	if err := c.registerVNC(s); err != nil {
		_ = nc.Close()
		return nil, err
	}
	return s, nil
}

func (c *conn) registerVNC(s *vncStream) error {
	c.smu.Lock()
	defer c.smu.Unlock()
	if c.vncStreams == nil {
		c.vncStreams = map[string]*vncStream{}
	}
	if _, dup := c.vncStreams[s.id]; dup {
		return fmt.Errorf("stream %q already open", s.id)
	}
	if c.takeTombstoneLocked(s.id) {
		return errClosedBeforeOpen
	}
	if c.ctx.Err() != nil {
		return c.ctx.Err()
	}
	c.vncStreams[s.id] = s
	return nil
}

func (c *conn) vncStream(id string) *vncStream {
	c.smu.Lock()
	defer c.smu.Unlock()
	return c.vncStreams[id]
}

// closeVNCFromHub removes a vnc stream the hub closed (term_close). It returns
// nil when id is not a vnc stream, so the caller falls through to the terminal
// closeFromHub (which also records a tombstone).
func (c *conn) closeVNCFromHub(id string) *vncStream {
	c.smu.Lock()
	defer c.smu.Unlock()
	if s := c.vncStreams[id]; s != nil {
		delete(c.vncStreams, id)
		return s
	}
	return nil
}

func (c *conn) removeVNCIf(s *vncStream) {
	c.smu.Lock()
	defer c.smu.Unlock()
	if c.vncStreams[s.id] == s {
		delete(c.vncStreams, s.id)
	}
}

func (c *conn) closeAllVNCStreams() {
	c.smu.Lock()
	all := c.vncStreams
	c.vncStreams = map[string]*vncStream{}
	c.smu.Unlock()
	for _, s := range all {
		s.once.Do(func() { _ = s.nc.Close() })
	}
}

// start begins pumping VNC server output to the hub.
func (s *vncStream) start() { go s.pump() }

func (s *vncStream) pump() {
	buf := make([]byte, vncReadChunk)
	for {
		n, err := s.nc.Read(buf)
		if n > 0 {
			out := make([]byte, n)
			copy(out, buf[:n])
			if werr := s.c.send(&proto.Msg{Type: proto.TypeTermOut, Stream: s.id, Bytes: out}); werr != nil {
				s.shutdown(false, nil)
				return
			}
		}
		if err != nil {
			s.shutdown(true, err)
			return
		}
	}
}

// write forwards browser bytes (term_in) to the VNC server.
func (s *vncStream) write(b []byte) {
	if len(b) == 0 {
		return
	}
	_ = s.nc.SetWriteDeadline(time.Now().Add(browserVNCWriteTimeout))
	if _, err := s.nc.Write(b); err != nil {
		s.shutdown(true, err)
	}
}

// close is for a hub-initiated term_close: tear down without a term_exit.
func (s *vncStream) close() { s.shutdown(false, nil) }

// shutdown closes the socket once; when sendExit is set it tells the hub the
// stream ended with a term_exit (clean EOF/closed sockets carry no error text).
func (s *vncStream) shutdown(sendExit bool, err error) {
	s.once.Do(func() {
		_ = s.nc.Close()
		s.c.removeVNCIf(s)
		if !sendExit {
			return
		}
		m := &proto.Msg{Type: proto.TypeTermExit, Stream: s.id}
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
			m.Error = err.Error()
		}
		_ = s.c.send(m)
	})
}

const browserVNCWriteTimeout = 10 * time.Second

// vncProbePorts are the loopback ports vnc.info probes, covering the common VNC
// displays (:0=5900, :1=5901, :2=5902). A closed loopback port is refused
// immediately, so probing a few costs nothing when none is up.
var vncProbePorts = []int{defaultVNCPort, 5901, 5902}

// vncInfo probes the loopback VNC ports for vnc.info and reports the first one
// that speaks RFB (so a server on :1/:2, not just the 5900 default, is detected
// and its port flows back to the UI).
func vncInfo() proto.VncInfo {
	for _, port := range vncProbePorts {
		if vncListening(port) {
			return proto.VncInfo{Available: true, Port: port, OS: runtime.GOOS}
		}
	}
	return proto.VncInfo{Available: false, OS: runtime.GOOS, Note: vncHint()}
}

func vncHint() string {
	switch runtime.GOOS {
	case "darwin":
		return "未检测到 VNC：在「系统设置 → 通用 → 共享」开启「屏幕共享」（监听 5900）后重试。"
	case "linux":
		return "未检测到 VNC：在 X11 会话里运行 `x11vnc -localhost -rfbport 5900`（Wayland 暂不支持）后重试。"
	case "android":
		return "Android 只支持控制 Termux 里的命令行，不支持远程桌面。"
	default:
		return "未检测到本机 VNC 服务（回环 5900）。"
	}
}

// vncListening reports whether a loopback VNC server is answering on the port
// right now. It does not just check that the TCP port is open: an RFB server
// greets a new connection with its ProtocolVersion ("RFB 003.008\n"), so we read
// that prefix and require it. This keeps an unrelated loopback service that
// happens to sit on 5900/5901/5902 from being misreported as a VNC desktop
// (which would then feed non-RFB bytes to the browser's noVNC and fail).
func vncListening(port int) bool {
	nc, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), vncInfoTimeout)
	if err != nil {
		return false
	}
	defer nc.Close()
	_ = nc.SetReadDeadline(time.Now().Add(vncInfoTimeout))
	var buf [4]byte
	if _, err := io.ReadFull(nc, buf[:]); err != nil {
		return false
	}
	return string(buf[:]) == "RFB "
}

// ensureVNC makes a loopback VNC server reachable for the one-click "open web
// remote desktop" button. When one is already up it just reports ready. On
// Linux with an X11 session and x11vnc installed it starts x11vnc itself, bound
// to loopback only. Where the agent cannot start one (needs admin, no install,
// no GUI) it returns what is missing plus a copy-paste command — it never runs
// sudo and never installs packages on its own.
func ensureVNC(ctx context.Context, p proto.VncEnsureParams) proto.VncEnsure {
	port := clampVNCPort(p.Port)
	if vncListening(port) {
		return proto.VncEnsure{Ready: true, Port: port, OS: runtime.GOOS, Action: "already-running",
			Note: "VNC 服务已在运行，可直接打开网页远程桌面。"}
	}
	switch runtime.GOOS {
	case "linux":
		return ensureVNCLinux(ctx, port)
	case "darwin":
		return ensureVNCDarwin(port)
	case "windows":
		return proto.VncEnsure{Ready: false, Port: port, OS: "windows", Action: "none", Need: "install",
			Note: "Windows 无内置 VNC。可用下方的一键安装脚本（以管理员运行）自动安装 TightVNC、只绑定 127.0.0.1 并设访问密码；或自行安装第三方 VNC 服务端绑定到 127.0.0.1。装好后点「完成后重试」。"}
	case "android":
		return proto.VncEnsure{Ready: false, Port: port, OS: "android", Action: "none", Need: "display", Note: vncHint()}
	default:
		return proto.VncEnsure{Ready: false, Port: port, OS: runtime.GOOS, Action: "none", Need: "manual",
			Note: "当前系统暂不支持一键开启 VNC，请手动启动一个只监听 127.0.0.1 的 VNC 服务。"}
	}
}

// ardKickstart is the Apple Remote Desktop "kickstart" binary; present on every
// standard macOS, it is the supported way to enable Screen Sharing + a legacy
// VNC password from the command line (what noVNC authenticates against).
const ardKickstart = "/System/Library/CoreServices/RemoteManagement/ARDAgent.app/Contents/Resources/kickstart"

// ensureVNCDarwin cannot start Screen Sharing itself (it is a system service
// that needs admin rights, and the agent must never run sudo on its own), so it
// returns a ready-to-run admin one-liner. The kickstart form enables legacy VNC
// with a password, because macOS Screen Sharing otherwise authenticates with
// the Mac's account credentials, which a plain RFB client like noVNC cannot use.
func ensureVNCDarwin(port int) proto.VncEnsure {
	// Read the password interactively (read -s) rather than bake a placeholder
	// into the command: a forgotten placeholder would silently set the VNC
	// password to literal bytes and then fail every noVNC login.
	cmd := "read -rsp '设置VNC密码(最长8位): ' VNCPW; echo; sudo " + ardKickstart +
		" -activate -configure -access -on" +
		" -clientopts -setvnclegacy -vnclegacy yes -setvncpw -vncpw \"$VNCPW\"" +
		" -restart -agent -privs -all"
	note := "macOS 的「屏幕共享」是系统服务，需管理员开启，agent 不会自行提权。" +
		"在终端以管理员执行一次右侧命令（它会先提示你输入要设的 VNC 密码，最长 8 位，再开启屏幕共享并设置该密码），" +
		"然后回来点「完成后重试」——打开网页桌面时 noVNC 会提示输入这个密码。" +
		"也可在「系统设置 → 通用 → 共享」里打开「屏幕共享」，并在「电脑设置…」勾选「VNC 显示程序可使用密码控制屏幕」。"
	if _, err := os.Stat(ardKickstart); err != nil {
		note = "未找到 macOS 的远程管理组件（" + ardKickstart + "）。请在「系统设置 → 通用 → 共享」里手动打开「屏幕共享」，并设置 VNC 密码后重试。"
		return proto.VncEnsure{Ready: false, Port: port, OS: "darwin", Action: "none", Need: "manual", Note: note}
	}
	return proto.VncEnsure{Ready: false, Port: port, OS: "darwin", Action: "none", Need: "manual",
		Command: cmd, Note: note}
}

// ensureVNCLinux starts x11vnc bound to loopback, if it can. It requires an X11
// DISPLAY (Wayland/headless cannot be shared this way) and x11vnc on PATH; it
// does not install packages.
func ensureVNCLinux(ctx context.Context, port int) proto.VncEnsure {
	if os.Getenv("DISPLAY") == "" {
		return proto.VncEnsure{Ready: false, Port: port, OS: "linux", Action: "none", Need: "display",
			Note: "未检测到图形会话（DISPLAY 为空）：这台机器没有可共享的 X11 桌面（无头服务器或 Wayland 会话）。请在带图形界面的 X11 会话里使用。"}
	}
	bin, err := exec.LookPath("x11vnc")
	if err != nil {
		return proto.VncEnsure{Ready: false, Port: port, OS: "linux", Action: "none", Need: "install",
			Command: "sudo apt-get install -y x11vnc   # Debian/Ubuntu；Fedora 用 dnf、Arch 用 pacman",
			Note: "未安装 x11vnc。装好后再点一次「一键开启」即可自动拉起（只监听 127.0.0.1）。"}
	}
	// -localhost: bind 127.0.0.1 only (never the network). -nopw: no RFB password
	// (access is gated by cc-fleet login + the loopback-only bind). -forever: keep
	// serving across client disconnects. -bg: daemonize and return once ready.
	_, stderr, runErr := runVNCCmd(ctx, bin,
		"-localhost", "-rfbport", strconv.Itoa(port),
		"-nopw", "-forever", "-shared", "-bg", "-quiet", "-noxdamage")
	// -bg forks; poll the port to confirm it actually came up.
	deadline := time.Now().Add(vncWaitTotal)
	for time.Now().Before(deadline) {
		if vncListening(port) {
			return proto.VncEnsure{Ready: true, Port: port, OS: "linux", Action: "started",
				Note: "已启动 x11vnc（只监听 127.0.0.1、无 RFB 密码，访问由 cc-fleet 登录鉴权保护）。"}
		}
		time.Sleep(vncWaitStep)
	}
	msg := "启动 x11vnc 后端口仍未就绪"
	if runErr != nil {
		msg = "启动 x11vnc 失败：" + strings.TrimSpace(firstLine(stderr))
		if strings.TrimSpace(stderr) == "" {
			msg = "启动 x11vnc 失败：" + runErr.Error()
		}
	}
	return proto.VncEnsure{Ready: false, Port: port, OS: "linux", Action: "none", Need: "manual",
		Command: "x11vnc -localhost -rfbport " + strconv.Itoa(port) + " -forever",
		Note: msg + "。请在被控端的 X11 会话里手动运行右侧命令（常见原因：XAUTHORITY 不对或当前非 X11 会话）。"}
}

// runVNCCmd runs name under a bounded child of ctx and returns stdout/stderr.
func runVNCCmd(ctx context.Context, name string, args ...string) (stdout, stderr string, err error) {
	cctx, cancel := context.WithTimeout(ctx, vncStartTimeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, name, args...)
	var out, errb strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err = cmd.Run()
	return out.String(), errb.String(), err
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
