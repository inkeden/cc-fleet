//go:build !windows

package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"ccfleet/internal/control"
	"ccfleet/internal/discover"
	"ccfleet/internal/proto"
)

func procAlive(pid string) bool {
	n, err := strconv.Atoi(pid)
	if err != nil {
		return false
	}
	return syscall.Kill(n, 0) == nil
}

// TestIntegrationTerm attaches to real tmux and screen sessions through the
// agent. SAFETY: only sessions named ccf-test-* are created and touched.
func TestIntegrationTerm(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	for _, kind := range []string{proto.KindTmux, proto.KindScreen} {
		kind := kind
		t.Run(kind, func(t *testing.T) {
			if !discover.Has(kind) {
				t.Skipf("%s not installed", kind)
			}
			ctx := context.Background()
			name := fmt.Sprintf("ccf-test-term-%s-%d", kind, os.Getpid())
			s, err := control.Create(ctx, proto.CreateParams{Kind: kind, Name: name, Cwd: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			id := s.ID
			if !strings.HasPrefix(s.Name, "ccf-test-") {
				t.Fatalf("SAFETY: unexpected session %+v", s)
			}
			t.Cleanup(func() { _ = control.Kill(context.Background(), proto.TargetParams{Session: id}) })

			h := newFakeHub(t)
			startAgent(t, h, testBackend, time.Second)
			c := waitConn(t, h, 5*time.Second)
			c.next(t, 2*time.Second, typ(proto.TypeHello))
			sm := c.next(t, 10*time.Second, typ(proto.TypeSessions))
			found := false
			for _, x := range sm.Sessions {
				found = found || x.ID == id
			}
			if !found {
				t.Fatalf("session %s not reported", id)
			}

			r := c.call(t, "o", proto.MethodTermOpen, proto.TermOpenParams{Stream: "t1", Session: id, Cols: 100, Rows: 30})
			if !r.OK {
				t.Fatalf("term.open: %s", r.Error)
			}
			c.send(t, proto.Msg{Type: proto.TypeTermIn, Stream: "t1", Bytes: []byte("echo term-$((6*7))\r")})
			var acc strings.Builder
			deadline := time.After(8 * time.Second)
			for !strings.Contains(acc.String(), "term-42") {
				select {
				case m := <-c.in:
					if m.Type == proto.TypeTermOut && m.Stream == "t1" {
						acc.Write(m.Bytes)
					}
					if m.Type == proto.TypeTermExit {
						t.Fatalf("term exited: %+v; output %q", m, acc.String())
					}
				case <-deadline:
					t.Fatalf("no echo output; got %q", acc.String())
				}
			}
			c.send(t, proto.Msg{Type: proto.TypeTermResize, Stream: "t1", Cols: 120, Rows: 40})
			// (Growing only: screen 4.x drops the window's top lines when a
			// display shrinks it, which would make the snapshot check flaky.)
			time.Sleep(300 * time.Millisecond)
			c.send(t, proto.Msg{Type: proto.TypeTermClose, Stream: "t1"})
			time.Sleep(2500 * time.Millisecond)
			// The session must survive the client going away.
			sess, err := control.Lookup(ctx, id)
			if err != nil {
				t.Fatalf("session gone after term_close: %v", err)
			}
			if sess.Attached {
				t.Fatalf("session still attached after term_close: %+v", sess)
			}
			snap, err := control.Snapshot(ctx, proto.SnapshotParams{Session: id})
			if err != nil || !strings.Contains(snap.Text, "term-42") {
				t.Fatalf("snapshot %q %v (stream output %q)", snap.Text, err, acc.String())
			}
		})
	}
}

// TestIntegrationTmuxReadOnly checks that a read-only stream attaches with
// read-only,ignore-size on tmux >= 3.2 and that resize from it is ignored.
// SAFETY: only a session named ccf-test-* is created and touched.
func TestIntegrationTmuxReadOnly(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	if !discover.Has(proto.KindTmux) {
		t.Skip("tmux not installed")
	}
	ctx := context.Background()
	name := fmt.Sprintf("ccf-test-ro-%d", os.Getpid())
	s, err := control.Create(ctx, proto.CreateParams{Kind: proto.KindTmux, Name: name, Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(s.Name, "ccf-test-") {
		t.Fatalf("SAFETY: unexpected session %+v", s)
	}
	id := s.ID
	t.Cleanup(func() { _ = control.Kill(context.Background(), proto.TargetParams{Session: id}) })

	argv, err := LocalBackend{}.AttachCommand(ctx, id, true)
	if err != nil {
		t.Fatal(err)
	}
	supported := tmuxSupportsAttachFlags()
	if joined := strings.Join(argv, " "); supported != strings.Contains(joined, "-f read-only,ignore-size") ||
		supported == strings.Contains(" "+joined+" ", " -r ") {
		t.Fatalf("read-only argv %q (tmux >= 3.2: %v)", argv, supported)
	}

	h := newFakeHub(t)
	startAgent(t, h, testBackend, time.Second)
	c := waitConn(t, h, 5*time.Second)
	c.next(t, 2*time.Second, typ(proto.TypeHello))
	r := c.call(t, "o", proto.MethodTermOpen, proto.TermOpenParams{Stream: "ro", Session: id, Cols: 100, Rows: 30, ReadOnly: true})
	if !r.OK {
		t.Fatalf("term.open: %s", r.Error)
	}
	c.send(t, proto.Msg{Type: proto.TypeTermResize, Stream: "ro", Cols: 20, Rows: 5})
	var flags string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cmd := exec.Command("tmux", "list-clients", "-F", "#{session_name}|#{client_flags}|#{client_width}x#{client_height}")
		cmd.Env = discover.CleanEnv()
		out, _ := cmd.Output()
		for _, line := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(line, name+"|") {
				flags = line
			}
		}
		if flags != "" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if flags == "" {
		t.Fatal("read-only client not attached")
	}
	t.Logf("client: %s", flags)
	if !strings.Contains(flags, "readonly") && !strings.Contains(flags, "read-only") {
		t.Fatalf("client not read-only: %s", flags)
	}
	if supported && !strings.Contains(flags, "ignore-size") {
		t.Fatalf("client lacks ignore-size: %s", flags)
	}
	if strings.HasSuffix(flags, "|20x5") {
		t.Fatalf("read-only client was resized: %s", flags)
	}
	c.send(t, proto.Msg{Type: proto.TypeTermClose, Stream: "ro"})
}

// testBackend limits previews to ccf-test- sessions so integration tests never
// capture (attach to) a user's real screen sessions.
var testBackend = LocalBackend{Discover: discover.Options{
	PreviewOnly: func(name string) bool { return strings.HasPrefix(name, "ccf-test-") },
}}
