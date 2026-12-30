package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"ccfleet/internal/proto"
)

func TestNormalizeHubURL(t *testing.T) {
	cases := map[string]string{
		"ws://host:8787":             "ws://host:8787/ws/agent",
		"wss://h.example/":           "wss://h.example/ws/agent",
		"http://host:8787":           "ws://host:8787/ws/agent",
		"https://h.example/prefix/":  "wss://h.example/prefix/ws/agent",
		"https://h.example/ws/agent": "wss://h.example/ws/agent",
		"host:8787":                  "ws://host:8787/ws/agent",
		" HTTP://Host ":              "ws://Host/ws/agent",
	}
	for in, want := range cases {
		got, err := NormalizeHubURL(in)
		if err != nil || got != want {
			t.Errorf("NormalizeHubURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "ftp://x", "ws://"} {
		if _, err := NormalizeHubURL(bad); err == nil {
			t.Errorf("NormalizeHubURL(%q) accepted", bad)
		}
	}
}

func TestJitter(t *testing.T) {
	for i := 0; i < 100; i++ {
		d := jitter(10 * time.Second)
		if d < 8*time.Second || d > 12*time.Second {
			t.Fatalf("jitter out of range: %s", d)
		}
		if jitter(time.Hour) > maxBackoff {
			t.Fatal("jitter above cap")
		}
	}
}

// ---- fake backend ----

type fakeBackend struct {
	mu       sync.Mutex
	sessions []proto.Session
	calls    []string
	attach   []string
}

func (f *fakeBackend) Sessions(ctx context.Context) ([]proto.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]proto.Session(nil), f.sessions...), nil
}
func (f *fakeBackend) record(s string) {
	f.mu.Lock()
	f.calls = append(f.calls, s)
	f.mu.Unlock()
}
func (f *fakeBackend) Create(ctx context.Context, p proto.CreateParams) (proto.Session, error) {
	f.record("create " + p.Name)
	s := proto.Session{ID: p.Kind + ":" + p.Name, Kind: p.Kind, Name: p.Name}
	f.mu.Lock()
	f.sessions = append(f.sessions, s)
	f.mu.Unlock()
	return s, nil
}
func (f *fakeBackend) Kill(ctx context.Context, p proto.TargetParams) error {
	f.record("kill " + p.Session)
	return errors.New("no such session")
}
func (f *fakeBackend) Rename(ctx context.Context, p proto.RenameParams) (proto.Session, error) {
	f.record("rename " + p.Session + " " + p.Name)
	return proto.Session{ID: "tmux:" + p.Name, Name: p.Name}, nil
}
func (f *fakeBackend) Send(ctx context.Context, p proto.SendParams) error {
	f.record("send " + p.Text)
	return nil
}
func (f *fakeBackend) Snapshot(ctx context.Context, p proto.SnapshotParams) (proto.Snapshot, error) {
	return proto.Snapshot{Session: p.Session, Text: "snap"}, nil
}
func (f *fakeBackend) AttachCommand(ctx context.Context, session string, readonly bool) ([]string, error) {
	if session == "missing" {
		return nil, errors.New("session missing not found")
	}
	return f.attach, nil
}

// ---- fake hub ----

type fakeHub struct {
	t       *testing.T
	srv     *httptest.Server
	conns   chan *hubConn
	auth    atomic.Value // last Authorization header
	rejectN atomic.Int32 // reject this many connections with 401
}

type hubConn struct {
	ws  *websocket.Conn
	in  chan proto.Msg
	wmu sync.Mutex
}

func newFakeHub(t *testing.T) *fakeHub {
	h := &fakeHub{t: t, conns: make(chan *hubConn, 10)}
	up := websocket.Upgrader{}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ws/agent" {
			http.NotFound(w, r)
			return
		}
		h.auth.Store(r.Header.Get("Authorization"))
		if h.rejectN.Load() > 0 {
			h.rejectN.Add(-1)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		c := &hubConn{ws: ws, in: make(chan proto.Msg, 1000)}
		go func() {
			defer close(c.in)
			for {
				var m proto.Msg
				if err := ws.ReadJSON(&m); err != nil {
					return
				}
				c.in <- m
			}
		}()
		h.conns <- c
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (c *hubConn) send(t *testing.T, m proto.Msg) {
	t.Helper()
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if err := c.ws.WriteJSON(m); err != nil {
		t.Fatalf("hub send: %v", err)
	}
}

// next waits for the next message matching pred (others are skipped).
func (c *hubConn) next(t *testing.T, timeout time.Duration, pred func(proto.Msg) bool) proto.Msg {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case m, ok := <-c.in:
			if !ok {
				t.Fatal("agent connection closed")
			}
			if pred(m) {
				return m
			}
		case <-deadline:
			t.Fatal("timeout waiting for message")
		}
	}
}

func typ(tp string) func(proto.Msg) bool { return func(m proto.Msg) bool { return m.Type == tp } }

func respFor(id string) func(proto.Msg) bool {
	return func(m proto.Msg) bool { return m.Type == proto.TypeResp && m.ID == id }
}

func (c *hubConn) call(t *testing.T, id, method string, params any) proto.Msg {
	t.Helper()
	b, _ := json.Marshal(params)
	c.send(t, proto.Msg{Type: proto.TypeReq, ID: id, Method: method, Params: b})
	return c.next(t, 15*time.Second, respFor(id))
}

func startAgent(t *testing.T, h *fakeHub, be Backend, poll time.Duration, mods ...func(*Config)) (*Agent, context.CancelFunc, chan error) {
	t.Helper()
	cfg := Config{
		HubURL:  h.srv.URL, // http:// -> ws://.../ws/agent
		Token:   "tok123",
		Poll:    poll,
		Backend: be,
		Logf:    t.Logf,
	}
	for _, m := range mods {
		m(&cfg)
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("agent did not stop")
		}
	})
	return a, cancel, done
}

func waitConn(t *testing.T, h *fakeHub, timeout time.Duration) *hubConn {
	t.Helper()
	select {
	case c := <-h.conns:
		return c
	case <-time.After(timeout):
		t.Fatal("agent did not connect")
	}
	return nil
}

func TestAgentProtocol(t *testing.T) {
	h := newFakeHub(t)
	be := &fakeBackend{sessions: []proto.Session{{ID: "tmux:a", Kind: "tmux", Name: "a"}}}
	startAgent(t, h, be, 50*time.Millisecond)
	c := waitConn(t, h, 5*time.Second)

	if got := h.auth.Load(); got != "Bearer tok123" {
		t.Fatalf("Authorization = %v", got)
	}
	hello := c.next(t, 2*time.Second, func(proto.Msg) bool { return true })
	if hello.Type != proto.TypeHello || hello.Machine == nil || hello.Machine.AgentVersion != Version || hello.Machine.Proto != proto.Version {
		t.Fatalf("first frame not hello: %+v", hello)
	}
	s := c.next(t, 2*time.Second, typ(proto.TypeSessions))
	if len(s.Sessions) != 1 || s.Sessions[0].ID != "tmux:a" {
		t.Fatalf("sessions %+v", s.Sessions)
	}

	// Unchanged sessions are not resent on every poll.
	time.Sleep(300 * time.Millisecond)
	for len(c.in) > 0 {
		if m := <-c.in; m.Type == proto.TypeSessions {
			t.Fatal("unchanged sessions resent")
		}
	}

	// RPCs.
	r := c.call(t, "1", proto.MethodSessionCreate, proto.CreateParams{Kind: "tmux", Name: "b"})
	var created proto.Session
	if !r.OK || json.Unmarshal(r.Data, &created) != nil || created.ID != "tmux:b" {
		t.Fatalf("create resp %+v", r)
	}
	// Change is pushed promptly.
	s = c.next(t, 3*time.Second, typ(proto.TypeSessions))
	if len(s.Sessions) != 2 {
		t.Fatalf("sessions after create %+v", s.Sessions)
	}
	r = c.call(t, "2", proto.MethodSessionKill, proto.TargetParams{Session: "tmux:x"})
	if r.OK || r.Error != "no such session" {
		t.Fatalf("kill resp %+v", r)
	}
	r = c.call(t, "3", proto.MethodSessionSnapshot, proto.SnapshotParams{Session: "tmux:a"})
	var snap proto.Snapshot
	if !r.OK || json.Unmarshal(r.Data, &snap) != nil || snap.Text != "snap" {
		t.Fatalf("snapshot resp %+v", r)
	}
	r = c.call(t, "4", proto.MethodSessionSend, proto.SendParams{Session: "tmux:a", Text: "hi"})
	if !r.OK || string(r.Data) != "{}" {
		t.Fatalf("send resp %+v", r)
	}
	r = c.call(t, "5", "session.explode", map[string]string{})
	if r.OK || !strings.Contains(r.Error, "unknown method") {
		t.Fatalf("unknown method resp %+v", r)
	}
	c.send(t, proto.Msg{Type: proto.TypeReq, ID: "6", Method: proto.MethodSessionKill})
	if r = c.next(t, 2*time.Second, respFor("6")); r.OK {
		t.Fatalf("missing params accepted")
	}

	// App-level ping.
	c.send(t, proto.Msg{Type: proto.TypePing})
	c.next(t, 2*time.Second, typ(proto.TypePong))
}

func TestAgentReconnect(t *testing.T) {
	h := newFakeHub(t)
	h.rejectN.Store(1) // first attempt gets 401
	be := &fakeBackend{}
	start := time.Now()
	startAgent(t, h, be, 50*time.Millisecond, func(c *Config) { c.TokenRejectedBackoff = time.Second })
	c := waitConn(t, h, 10*time.Second)
	if time.Since(start) < 700*time.Millisecond {
		t.Fatalf("reconnected without backoff after %s", time.Since(start))
	}
	c.next(t, 2*time.Second, typ(proto.TypeHello))
	// Sessions are sent even when empty.
	c.next(t, 2*time.Second, typ(proto.TypeSessions))

	// Hub drops the connection: agent reconnects.
	c.ws.Close()
	c2 := waitConn(t, h, 10*time.Second)
	c2.next(t, 2*time.Second, typ(proto.TypeHello))
}

func TestTermStream(t *testing.T) {
	h := newFakeHub(t)
	// A shell that prints its size on demand and echoes input via the tty.
	be := &fakeBackend{attach: []string{"sh", "-c", `stty size; echo READY; while read l; do [ "$l" = size ] && stty size; [ "$l" = quit ] && exit 3; echo "got:$l"; done`}}
	startAgent(t, h, be, 50*time.Millisecond)
	c := waitConn(t, h, 5*time.Second)
	c.next(t, 2*time.Second, typ(proto.TypeHello))

	// Collect term_out for a stream until a substring shows up.
	var mu sync.Mutex
	bufs := map[string]*strings.Builder{}
	waitOut := func(stream, sub string) {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			mu.Lock()
			b := bufs[stream]
			ok := b != nil && strings.Contains(b.String(), sub)
			mu.Unlock()
			if ok {
				return
			}
			select {
			case m, ok := <-c.in:
				if !ok {
					t.Fatal("closed")
				}
				if m.Type == proto.TypeTermOut {
					mu.Lock()
					if bufs[m.Stream] == nil {
						bufs[m.Stream] = &strings.Builder{}
					}
					bufs[m.Stream].Write(m.Bytes)
					mu.Unlock()
				}
				if m.Type == proto.TypeTermExit && m.Stream == stream {
					t.Fatalf("stream exited early: %+v (output %q)", m, bufs[stream])
				}
			case <-deadline:
				t.Fatalf("timeout waiting for %q in stream %s; have %q", sub, stream, bufs[stream])
			}
		}
	}

	r := c.call(t, "o1", proto.MethodTermOpen, proto.TermOpenParams{Stream: "s1", Session: "tmux:a", Cols: 100, Rows: 30})
	if !r.OK {
		t.Fatalf("term.open: %+v", r)
	}
	waitOut("s1", "30 100")
	waitOut("s1", "READY")
	c.send(t, proto.Msg{Type: proto.TypeTermIn, Stream: "s1", Bytes: []byte("hello\r")})
	waitOut("s1", "got:hello")
	c.send(t, proto.Msg{Type: proto.TypeTermResize, Stream: "s1", Cols: 120, Rows: 40})
	time.Sleep(100 * time.Millisecond)
	c.send(t, proto.Msg{Type: proto.TypeTermIn, Stream: "s1", Bytes: []byte("size\r")})
	waitOut("s1", "40 120")

	// Duplicate stream id is rejected.
	if r := c.call(t, "o2", proto.MethodTermOpen, proto.TermOpenParams{Stream: "s1", Session: "tmux:a"}); r.OK {
		t.Fatal("duplicate stream accepted")
	}
	// Missing session is an error.
	if r := c.call(t, "o3", proto.MethodTermOpen, proto.TermOpenParams{Stream: "s9", Session: "missing"}); r.OK {
		t.Fatal("missing session accepted")
	}

	// Read-only stream drops input.
	r = c.call(t, "o4", proto.MethodTermOpen, proto.TermOpenParams{Stream: "ro", Session: "tmux:a", ReadOnly: true})
	if !r.OK {
		t.Fatal(r.Error)
	}
	waitOut("ro", "READY")
	c.send(t, proto.Msg{Type: proto.TypeTermIn, Stream: "ro", Bytes: []byte("secret\r")})
	// Process exit -> term_exit with error.
	c.send(t, proto.Msg{Type: proto.TypeTermIn, Stream: "s1", Bytes: []byte("quit\r")})
	var exit proto.Msg
	deadline := time.After(5 * time.Second)
	for exit.Type == "" {
		select {
		case m := <-c.in:
			if m.Type == proto.TypeTermOut && m.Stream == "ro" && strings.Contains(string(m.Bytes), "secret") {
				t.Fatal("read-only stream accepted input")
			}
			if m.Type == proto.TypeTermExit {
				exit = m
			}
		case <-deadline:
			t.Fatal("no term_exit")
		}
	}
	if exit.Stream != "s1" || !strings.Contains(exit.Error, "exit status 3") {
		t.Fatalf("term_exit %+v", exit)
	}

	// term_close ends the read-only stream without term_exit.
	c.send(t, proto.Msg{Type: proto.TypeTermClose, Stream: "ro"})
	timeout := time.After(1500 * time.Millisecond)
	for done := false; !done; {
		select {
		case m := <-c.in:
			if m.Type == proto.TypeTermExit {
				t.Fatalf("unexpected term_exit after term_close: %+v", m)
			}
		case <-timeout:
			done = true
		}
	}
}

func TestStreamsCleanedOnDisconnect(t *testing.T) {
	h := newFakeHub(t)
	be := &fakeBackend{attach: []string{"sh", "-c", "echo $$ ; exec sleep 300"}}
	startAgent(t, h, be, 50*time.Millisecond)
	c := waitConn(t, h, 5*time.Second)
	c.next(t, 2*time.Second, typ(proto.TypeHello))
	if r := c.call(t, "o", proto.MethodTermOpen, proto.TermOpenParams{Stream: "x", Session: "tmux:a"}); !r.OK {
		t.Fatal(r.Error)
	}
	m := c.next(t, 3*time.Second, typ(proto.TypeTermOut))
	pid := strings.TrimSpace(string(m.Bytes))
	c.ws.Close()
	c2 := waitConn(t, h, 10*time.Second)
	_ = c2
	// The sleep process must be gone.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !procAlive(pid) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("attach process %s still alive after disconnect", pid)
}
