//go:build !windows

package record

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"

	"ccfleet/internal/control"
	"ccfleet/internal/discover"
	"ccfleet/internal/proto"
)

// SAFETY: every integration test in this file creates and touches only
// sessions named ccf-test-*. It never attaches to, resizes or sends anything
// to a user's session. userScreens() snapshots the user's sessions so each
// test can prove it left them untouched.

func userScreens(t *testing.T) map[string]bool {
	t.Helper()
	out, _ := exec.Command("screen", "-ls").CombinedOutput()
	m := map[string]bool{}
	for _, e := range discover.ParseScreenLS(string(out), nil) {
		if !strings.HasPrefix(e.Name, "ccf-test-") {
			m[e.ID()] = true
		}
	}
	return m
}

func assertUserScreensIntact(t *testing.T, before map[string]bool) {
	t.Helper()
	after := userScreens(t)
	for id := range before {
		if !after[id] {
			t.Errorf("SAFETY: user screen session %s disappeared during the test", id)
		}
	}
	if len(after) != len(before) {
		t.Errorf("SAFETY: user screen session count changed %d -> %d", len(before), len(after))
	}
}

func tmuxWinSize(t *testing.T, name string) string {
	t.Helper()
	cmd := exec.Command("tmux", "display-message", "-p", "-t", "="+name, "#{window_width}x#{window_height}")
	cmd.Env = discover.CleanEnv()
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("tmux display-message: %v", err)
	}
	return strings.TrimSpace(string(out))
}

func TestIntegrationTmuxRecord(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	if !discover.Has("tmux") {
		t.Skip("tmux not installed")
	}
	ctx := context.Background()
	name := fmt.Sprintf("ccf-test-rec-tmux-%d", os.Getpid())
	s, err := control.Create(ctx, proto.CreateParams{Kind: proto.KindTmux, Name: name, Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(s.Name, "ccf-test-") {
		t.Fatalf("SAFETY: unexpected session %+v", s)
	}
	t.Cleanup(func() { _ = control.Kill(context.Background(), proto.TargetParams{Session: s.ID}) })

	w0 := tmuxWinSize(t, name)

	var mu sync.Mutex
	var buf []byte
	emit := func(ev proto.RecEvent) {
		if ev.Dir != "o" {
			t.Errorf("tmux recorder emitted non-output event: %+v", ev)
		}
		mu.Lock()
		buf = append(buf, ev.Data...)
		mu.Unlock()
	}
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); recordTmux(rctx, s, emit, t.Logf) }()

	time.Sleep(800 * time.Millisecond) // let the control client attach

	if err := control.Send(ctx, proto.SendParams{Session: s.ID, Text: "printf '中文录制\\n'", Enter: true}); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(6 * time.Second)
	for {
		mu.Lock()
		got := string(buf)
		mu.Unlock()
		if strings.Contains(got, "中文录制") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("recorder did not capture the Chinese output; got %q", got)
		}
		time.Sleep(100 * time.Millisecond)
	}

	if w1 := tmuxWinSize(t, name); w1 != w0 {
		t.Fatalf("window size changed during recording: %s -> %s", w0, w1)
	}

	// The control-mode recording client must not count as attached.
	if att, ok := control.TmuxNonControlAttached(ctx); ok && att[name] {
		t.Fatalf("recording control client is counted as attached for %s", name)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("recorder did not stop")
	}

	// The session must still be alive (detaching the observer never kills it).
	if _, err := control.Lookup(ctx, s.ID); err != nil {
		t.Fatalf("session gone after recorder stopped: %v", err)
	}
}

// TestIntegrationCodexApprovalOSC9 drives the whole shipped Codex-approval
// chain against a real tmux session: the Recorder attaches a control-mode
// observer, the session's program emits a real OSC 9 approval notification, and
// the per-pane scanner in launchLocked must fire the approval hook. This proves
// the live path (real tmux %output passthrough -> scanner), not just a
// synthesised byte feed. SAFETY: ccf-test- session only.
func TestIntegrationCodexApprovalOSC9(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	if !discover.Has("tmux") {
		t.Skip("tmux not installed")
	}
	ctx := context.Background()
	name := fmt.Sprintf("ccf-test-codex-osc9-%d", os.Getpid())
	s, err := control.Create(ctx, proto.CreateParams{Kind: proto.KindTmux, Name: name, Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(s.Name, "ccf-test-") {
		t.Fatalf("SAFETY: unexpected session %+v", s)
	}
	t.Cleanup(func() { _ = control.Kill(context.Background(), proto.TargetParams{Session: s.ID}) })

	r, err := New(t.TempDir(), DefaultSpoolMaxBytes, t.Logf)
	if err != nil {
		t.Fatalf("new recorder: %v", err)
	}
	defer r.Close()
	got := make(chan string, 4)
	r.SetApprovalHook(func(_, detail string) { got <- detail })

	s.Agent = "codex" // engage the OSC 9 tee for this session
	r.Update([]proto.Session{s})
	time.Sleep(800 * time.Millisecond) // let the control-mode client attach

	// The session's program emits a genuine OSC 9 approval notification exactly
	// as Codex does inside tmux: the OSC 9 wrapped in a tmux DCS passthrough with
	// doubled inner ESC (terminal_capabilities::escaped_dcs), BEL-terminated, with
	// Codex's real "Approval requested: <cmd>" body. The single-quoted printf arg
	// is never executed; only the escape is written to the pane. The echoed
	// command line holds literal "\033" (not real ESC bytes), so the scanner
	// matches only the executed output.
	if err := control.Send(ctx, proto.SendParams{
		Session: s.ID,
		Text:    `printf '\033Ptmux;\033\033]9;Approval requested: run npm test\007\033\\'`,
		Enter:   true,
	}); err != nil {
		t.Fatal(err)
	}

	select {
	case d := <-got:
		if !strings.Contains(d, "Approval requested") {
			t.Fatalf("approval detail %q missing phrase", d)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("approval not detected from real tmux OSC 9 output")
	}
}

func TestIntegrationScreenRecord(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	if !discover.Has("screen") {
		t.Skip("screen not installed")
	}
	ctx := context.Background()
	before := userScreens(t)
	t.Cleanup(func() { assertUserScreensIntact(t, before) })

	name := fmt.Sprintf("ccf-test-rec-screen-%d", os.Getpid())
	s, err := control.Create(ctx, proto.CreateParams{Kind: proto.KindScreen, Name: name, Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(s.Name, "ccf-test-") {
		t.Fatalf("SAFETY: unexpected session %+v", s)
	}
	t.Cleanup(func() { _ = control.Kill(context.Background(), proto.TargetParams{Session: s.ID}) })

	_, rest, err := discover.ParseID(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(rest[:strings.IndexByte(rest, '.')])

	// A simulated user display at 80x24.
	userCmd := exec.Command("screen", "-U", "-x", rest)
	userCmd.Env = append(discover.CleanEnv(), "TERM=xterm-256color")
	userPty, err := pty.StartWithSize(userCmd, &pty.Winsize{Cols: 80, Rows: 24})
	if err != nil {
		t.Fatalf("attach simulated user display: %v", err)
	}
	t.Cleanup(func() {
		_ = userCmd.Process.Signal(syscall.SIGHUP)
		_ = userPty.Close()
		_, _ = userCmd.Process.Wait()
	})

	var umu sync.Mutex
	var userBytes int
	go func() {
		b := make([]byte, 4096)
		for {
			n, rerr := userPty.Read(b)
			umu.Lock()
			userBytes += n
			umu.Unlock()
			if rerr != nil {
				return
			}
		}
	}()
	time.Sleep(1200 * time.Millisecond) // let the user display settle

	wc, wr, err := screenWindowSize(pid)
	if err != nil {
		t.Fatalf("window size: %v", err)
	}
	t.Logf("window size with user display: %dx%d", wc, wr)

	umu.Lock()
	before0 := userBytes
	umu.Unlock()

	// Attach the invisible recording display.
	s.Attached = true
	sr, err := newScreenRecorder(s)
	if err != nil {
		t.Fatalf("recorder attach: %v", err)
	}
	var rmu sync.Mutex
	var rbuf []byte
	emit := func(ev proto.RecEvent) {
		rmu.Lock()
		rbuf = append(rbuf, ev.Data...)
		rmu.Unlock()
	}
	rctx, cancel := context.WithCancel(ctx)
	rdone := make(chan struct{})
	go func() { defer close(rdone); sr.run(rctx, emit, t.Logf) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-rdone:
		case <-time.After(5 * time.Second):
			t.Error("screen recorder did not stop")
		}
	})

	// The recorder's attach must not spill output to the user's display.
	time.Sleep(1500 * time.Millisecond)
	umu.Lock()
	spill := userBytes - before0
	umu.Unlock()
	t.Logf("user display received %d bytes while the recorder attached", spill)
	if spill > 16 {
		t.Fatalf("recorder attach spilled %d bytes to the user display", spill)
	}

	// The window size must be unchanged by the recorder.
	if wc2, wr2, err := screenWindowSize(pid); err != nil || wc2 != wc || wr2 != wr {
		t.Fatalf("window resized by recorder: %dx%d -> %dx%d (err %v)", wc, wr, wc2, wr2, err)
	}

	// The recorder must capture real session output.
	if err := control.Send(ctx, proto.SendParams{Session: s.ID, Text: "printf '中文录制\\n'", Enter: true}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(6 * time.Second)
	for {
		rmu.Lock()
		got := string(rbuf)
		rmu.Unlock()
		if strings.Contains(got, "中文录制") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("recorder did not capture the Chinese output; got %q", got)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Grow the user display: the recording display must follow (never pin small).
	if err := pty.Setsize(userPty, &pty.Winsize{Cols: 100, Rows: 30}); err != nil {
		t.Fatalf("grow user display: %v", err)
	}
	grown := false
	for i := 0; i < 40; i++ {
		if c, r := sr.size(); c >= 100 && r >= 30 {
			grown = true
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !grown {
		c, r := sr.size()
		t.Errorf("recording display did not follow the user growing to 100x30 (now %dx%d)", c, r)
	}
}
