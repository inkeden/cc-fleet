package agent

import (
	"context"
	"net"
	"runtime"
	"testing"
	"time"

	"ccfleet/internal/proto"
)

func TestClampVNCPort(t *testing.T) {
	cases := []struct{ in, want int }{
		{0, 5900}, {-1, 5900}, {70000, 5900}, {65536, 5900},
		{1, 1}, {5900, 5900}, {5901, 5901}, {65535, 65535},
	}
	for _, c := range cases {
		if got := clampVNCPort(c.in); got != c.want {
			t.Errorf("clampVNCPort(%d)=%d want %d", c.in, got, c.want)
		}
	}
}

// TestOpenVNCDialsLoopback verifies vnc.open connects to a loopback listener,
// registers the stream, forwards browser bytes to it, and that close tears it
// down. It also pins the anti-SSRF guarantee: the agent connects to 127.0.0.1
// regardless of anything the hub sends (only the port is a knob).
func TestOpenVNCDialsLoopback(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			accepted <- conn
		}
	}()

	c := testConn(t, &fakeBackend{})
	s, err := c.openVNC(context.Background(), proto.VncOpenParams{Stream: "v1", Port: port})
	if err != nil {
		t.Fatalf("openVNC: %v", err)
	}
	if c.vncStream("v1") != s {
		t.Fatal("stream not registered under its id")
	}

	var server net.Conn
	select {
	case server = <-accepted:
	case <-time.After(2 * time.Second):
		t.Fatal("agent did not dial the loopback listener")
	}
	defer server.Close()

	// The remote end the agent dialed must be loopback.
	if ra, ok := s.nc.RemoteAddr().(*net.TCPAddr); !ok || !ra.IP.IsLoopback() {
		t.Fatalf("agent dialed non-loopback %v", s.nc.RemoteAddr())
	}

	// Browser -> VNC server bytes (term_in path).
	s.write([]byte("RFB 003.008\n"))
	_ = server.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 64)
	n, err := server.Read(buf)
	if err != nil || string(buf[:n]) != "RFB 003.008\n" {
		t.Fatalf("server read=%q err=%v", string(buf[:n]), err)
	}

	// Hub-initiated close tears the stream down and deregisters it.
	s.close()
	if c.vncStream("v1") != nil {
		t.Fatal("stream still registered after close")
	}
}

// TestCloseVNCFromHubUnknownFallsThrough confirms closeVNCFromHub returns nil
// for a non-VNC id, so the dispatcher falls through to the terminal path.
func TestCloseVNCFromHubUnknownFallsThrough(t *testing.T) {
	c := testConn(t, &fakeBackend{})
	if got := c.closeVNCFromHub("nope"); got != nil {
		t.Fatalf("closeVNCFromHub(unknown)=%v want nil", got)
	}
}

func TestVncHintPerOS(t *testing.T) {
	// The hint is advisory text; just ensure it is non-empty for the current OS.
	if vncHint() == "" {
		t.Fatal("vncHint returned empty")
	}
}

// TestEnsureVNCAlreadyRunning: when a loopback server already answers on the
// port, ensure reports ready without touching the OS-specific start paths.
// (The already-running check runs before the GOOS switch, so this holds on any
// platform.)
func TestEnsureVNCAlreadyRunning(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	// A real RFB server greets each connection with its ProtocolVersion; the
	// detector requires that, so the fake must send it.
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte("RFB 003.008\n"))
			_ = c.Close()
		}
	}()

	res := ensureVNC(context.Background(), proto.VncEnsureParams{Port: port})
	if !res.Ready || res.Port != port || res.Action != "already-running" {
		t.Fatalf("ensureVNC(running port)=%+v want ready on %d, action already-running", res, port)
	}
}

// freeLoopbackPort returns a port with nothing listening on it (the listener is
// opened then immediately closed), so ensure's probe fails deterministically.
func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

// TestEnsureVNCLinuxNoDisplay: with no X11 DISPLAY, the Linux path reports
// need=display instead of trying (and failing) to start x11vnc.
func TestEnsureVNCLinuxNoDisplay(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux-only path")
	}
	t.Setenv("DISPLAY", "")
	res := ensureVNC(context.Background(), proto.VncEnsureParams{Port: freeLoopbackPort(t)})
	if res.Ready || res.Need != "display" {
		t.Fatalf("ensureVNC(no DISPLAY)=%+v want not-ready, need=display", res)
	}
}

// TestEnsureVNCLinuxNoBinary: with a DISPLAY set but x11vnc not on PATH, the
// Linux path reports need=install with a copy-paste command, and never spawns
// anything. Emptying PATH makes LookPath fail deterministically.
func TestEnsureVNCLinuxNoBinary(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux-only path")
	}
	t.Setenv("DISPLAY", ":0")
	t.Setenv("PATH", "")
	res := ensureVNC(context.Background(), proto.VncEnsureParams{Port: freeLoopbackPort(t)})
	if res.Ready || res.Need != "install" || res.Command == "" {
		t.Fatalf("ensureVNC(no x11vnc)=%+v want not-ready, need=install, command set", res)
	}
}

// TestEnsureVNCDarwinGuidance: the macOS path never claims ready and never
// tries to elevate; it returns manual guidance (with a kickstart command when
// the ARD binary is present on the host).
func TestEnsureVNCDarwinGuidance(t *testing.T) {
	res := ensureVNCDarwin(5900)
	if res.Ready || res.OS != "darwin" || res.Need != "manual" {
		t.Fatalf("ensureVNCDarwin=%+v want not-ready, os=darwin, need=manual", res)
	}
	if res.Note == "" {
		t.Fatal("ensureVNCDarwin: empty note")
	}
}

func TestFirstLine(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""}, {"one", "one"}, {"one\ntwo", "one"}, {"\nx", ""},
	}
	for _, c := range cases {
		if got := firstLine(c.in); got != c.want {
			t.Errorf("firstLine(%q)=%q want %q", c.in, got, c.want)
		}
	}
}
