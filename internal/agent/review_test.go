package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"

	"ccfleet/internal/proto"
)

func TestTokenRejectedBackoff(t *testing.T) {
	if a, _ := New(Config{HubURL: "h:1", Token: "x", Machine: &proto.Machine{}}); a.cfg.TokenRejectedBackoff != 5*time.Minute {
		t.Fatalf("default token backoff %s", a.cfg.TokenRejectedBackoff)
	}
	h := newFakeHub(t)
	h.rejectN.Store(1)
	var mu sync.Mutex
	var logs []string
	start := time.Now()
	_, _, done := startAgent(t, h, &fakeBackend{}, time.Second, func(c *Config) {
		c.TokenRejectedBackoff = 1500 * time.Millisecond
		c.Logf = func(f string, a ...any) {
			mu.Lock()
			logs = append(logs, fmt.Sprintf(f, a...))
			mu.Unlock()
		}
	})
	c := waitConn(t, h, 10*time.Second)
	if el := time.Since(start); el < 1400*time.Millisecond {
		t.Fatalf("retried after %s despite 401", el)
	}
	select {
	case err := <-done:
		t.Fatalf("agent exited on 401: %v", err)
	default:
	}
	c.next(t, 2*time.Second, typ(proto.TypeHello))
	mu.Lock()
	all := strings.Join(logs, "\n")
	mu.Unlock()
	if !strings.Contains(all, "token 被拒绝（可能已吊销）") || !strings.Contains(all, "1.5s 后重试") {
		t.Fatalf("401 not logged clearly:\n%s", all)
	}
	if fmtWait(5*time.Minute) != "5 分钟" {
		t.Fatalf("fmtWait(5m) = %q", fmtWait(5*time.Minute))
	}
}

// gatedBackend blocks AttachCommand until released.
type gatedBackend struct {
	fakeBackend
	entered chan struct{}
	release chan struct{}
}

func (g *gatedBackend) AttachCommand(ctx context.Context, session string, readonly bool) ([]string, error) {
	close(g.entered)
	<-g.release
	return g.fakeBackend.AttachCommand(ctx, session, readonly)
}

func testConn(t *testing.T, be Backend) *conn {
	ctx, cancel := context.WithCancel(context.Background())
	c := &conn{a: &Agent{cfg: Config{Backend: be, Logf: t.Logf}}, ctx: ctx, cancel: cancel,
		streams: map[string]*stream{}, refresh: make(chan struct{}, 1)}
	t.Cleanup(func() { cancel(); c.closeAllStreams() })
	return c
}

func TestTermCloseBeforeOpen(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "started")
	attach := []string{"sh", "-c", "touch " + marker + "; exec sleep 300"}

	// term_close overtakes a term.open that is still resolving the session.
	g := &gatedBackend{fakeBackend: fakeBackend{attach: attach}, entered: make(chan struct{}), release: make(chan struct{})}
	c := testConn(t, g)
	errc := make(chan error, 1)
	go func() {
		_, err := c.openStream(context.Background(), proto.TermOpenParams{Stream: "late", Session: "tmux:a"})
		errc <- err
	}()
	<-g.entered
	c.dispatch(&proto.Msg{Type: proto.TypeTermClose, Stream: "late"})
	close(g.release)
	if err := <-errc; err != errClosedBeforeOpen {
		t.Fatalf("openStream after term_close: %v", err)
	}
	if c.stream("late") != nil || len(c.tombstones) != 0 {
		t.Fatalf("stream registered or tombstone kept: %v %v", c.streams, c.tombstones)
	}
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("attach process was started for a closed stream")
	}

	// term_close before term.open arrives at all.
	c2 := testConn(t, &fakeBackend{attach: attach})
	c2.dispatch(&proto.Msg{Type: proto.TypeTermClose, Stream: "gone"})
	if _, err := c2.openStream(context.Background(), proto.TermOpenParams{Stream: "gone", Session: "tmux:a"}); err != errClosedBeforeOpen {
		t.Fatalf("openStream: %v", err)
	}
	// The id is consumed: a later (hypothetical) reuse is not blocked.
	s, err := c2.openStream(context.Background(), proto.TermOpenParams{Stream: "gone", Session: "tmux:a"})
	if err != nil {
		t.Fatal(err)
	}
	s.close()
}

func TestTermCloseRaceAtRegistration(t *testing.T) {
	// term_close arrives after AttachCommand but before registration: the
	// started process must be torn down at registration.
	c := testConn(t, &fakeBackend{attach: []string{"sleep", "300"}})
	c.smu.Lock() // hold registration
	errc := make(chan error, 1)
	go func() {
		_, err := c.openStream(context.Background(), proto.TermOpenParams{Stream: "r", Session: "tmux:a"})
		errc <- err
	}()
	time.Sleep(300 * time.Millisecond) // process started, blocked on smu
	c.tombstones = map[string]struct{}{"r": {}}
	c.tombOrder = []string{"r"}
	c.smu.Unlock()
	select {
	case err := <-errc:
		if err != errClosedBeforeOpen {
			t.Fatalf("openStream: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("openStream stuck")
	}
	if c.stream("r") != nil {
		t.Fatal("closed stream registered")
	}
}

func TestTombstonesBounded(t *testing.T) {
	c := testConn(t, &fakeBackend{})
	for i := 0; i < maxTombstones+50; i++ {
		c.dispatch(&proto.Msg{Type: proto.TypeTermClose, Stream: fmt.Sprint("id", i)})
	}
	c.dispatch(&proto.Msg{Type: proto.TypeTermClose, Stream: "id300"}) // duplicate
	if len(c.tombstones) != maxTombstones || len(c.tombOrder) != maxTombstones {
		t.Fatalf("tombstones %d/%d, want %d", len(c.tombstones), len(c.tombOrder), maxTombstones)
	}
	if _, ok := c.tombstones["id0"]; ok {
		t.Fatal("oldest tombstone not evicted")
	}
}

func TestReadOnlyStreamIgnoresResize(t *testing.T) {
	c := testConn(t, &fakeBackend{attach: []string{"sleep", "300"}})
	for _, ro := range []bool{true, false} {
		id := fmt.Sprint("s-", ro)
		s, err := c.openStream(context.Background(), proto.TermOpenParams{Stream: id, Session: "tmux:a", Cols: 80, Rows: 24, ReadOnly: ro})
		if err != nil {
			t.Fatal(err)
		}
		c.dispatch(&proto.Msg{Type: proto.TypeTermResize, Stream: id, Cols: 20, Rows: 5})
		rows, cols, err := pty.Getsize(s.pty)
		if err != nil {
			t.Fatal(err)
		}
		if ro && (cols != 80 || rows != 24) {
			t.Fatalf("read-only stream resized to %dx%d", cols, rows)
		}
		if !ro && (cols != 20 || rows != 5) {
			t.Fatalf("writable stream not resized: %dx%d", cols, rows)
		}
	}
}

func TestTmuxReadOnlyArgv(t *testing.T) {
	ro := []string{"tmux", "-u", "attach-session", "-r", "-t", "=x"}
	want := []string{"tmux", "-u", "attach-session", "-f", "read-only,ignore-size", "-t", "=x"}
	if got := tmuxReadOnlyArgv(ro, true); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q", got)
	}
	if got := tmuxReadOnlyArgv(ro, false); !reflect.DeepEqual(got, ro) {
		t.Fatalf("old tmux: got %q", got)
	}
	for _, argv := range [][]string{
		{"screen", "-U", "-x", "123.x"},
		{"tmux", "-u", "attach-session", "-t", "-r"}, // "-r" is the target name
		{"/usr/bin/tmux", "-u", "new-session", "-r"},
	} {
		if got := tmuxReadOnlyArgv(argv, true); !reflect.DeepEqual(got, argv) {
			t.Errorf("%q rewritten to %q", argv, got)
		}
	}
	if got := tmuxReadOnlyArgv([]string{"/usr/local/bin/tmux", "a", "-r"}, true); !reflect.DeepEqual(got,
		[]string{"/usr/local/bin/tmux", "a", "-f", "read-only,ignore-size"}) {
		t.Errorf("got %q", got)
	}
	for v, ok := range map[string]bool{
		"tmux 3.6\n": true, "tmux 3.2": true, "tmux 3.2a": true, "tmux 3.1c": false, "tmux 2.9a": false,
		"tmux next-3.4": true, "tmux 4.0": true, "tmux master": true, "": false, "garbage": false,
	} {
		if tmuxVersionAtLeast32(v) != ok {
			t.Errorf("tmuxVersionAtLeast32(%q) != %v", v, ok)
		}
	}
}
