// Package agent is the machine-side cc-fleet client: it keeps an outbound
// WebSocket to the hub, reports sessions and executes RPCs and terminal
// streams (see docs/PROTOCOL.md).
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"ccfleet/internal/discover"
	"ccfleet/internal/events"
	"ccfleet/internal/proto"
	"ccfleet/internal/record"
)

// Version is the agent version reported in hello; release builds override it with
// -ldflags "-X ccfleet/internal/agent.Version=<git describe>".
var Version = "0.1.0"

const (
	DefaultPoll       = 3 * time.Second
	resendInterval    = 30 * time.Second // send sessions at least this often
	pingInterval      = 20 * time.Second // app-level ping
	readTimeout       = 75 * time.Second // no frame from hub for this long => reconnect
	writeTimeout      = 10 * time.Second
	reqTimeout        = 14 * time.Second // hub gives up after 15s
	discoverTimeout   = 20 * time.Second
	minBackoff        = 1 * time.Second
	maxBackoff        = 30 * time.Second
	stableConnection  = 30 * time.Second // reset backoff after a connection lived this long
	handshakeTimeout  = 15 * time.Second
	termReadBufSize   = 32 * 1024
	termCloseGrace    = 2 * time.Second
	defaultTermCols   = 80
	defaultTermRows   = 24
	maxTermDimension  = 1000
	refreshAfterWrite = 300 * time.Millisecond
	// DefaultTokenRejectedBackoff is the retry interval after the hub
	// answers 401 (token revoked or wrong): retrying fast is pointless, and
	// exiting would only make systemd restart us in a loop.
	DefaultTokenRejectedBackoff = 5 * time.Minute
	maxTombstones               = 256 // remembered term_close ids of not-yet-registered streams
)

// errTokenRejected is returned by runOnce when the hub answers HTTP 401.
var errTokenRejected = errors.New("hub rejected token (HTTP 401)")

// Config configures an Agent.
type Config struct {
	HubURL  string        // as given by the user; normalized by New
	Token   string        // agent bearer token
	Poll    time.Duration // discovery interval (default 3s)
	Backend Backend       // default LocalBackend{}
	Logf    func(format string, args ...any)
	Machine *proto.Machine // default: describe this host
	// TokenRejectedBackoff is the reconnect delay after HTTP 401
	// (default DefaultTokenRejectedBackoff).
	TokenRejectedBackoff time.Duration

	// RecordDir is the local spool directory for session recording. When "",
	// the agent does not record (tests leave it empty; cmd/agent sets the
	// default state dir). RecordMaxSpool bounds the spool (0 = default).
	RecordDir      string
	RecordMaxSpool int64

	// EventAddr is the loopback address the Claude/Codex event port binds
	// (e.g. "127.0.0.1:0"). When "", the agent does not open the port
	// (tests leave it empty; cmd/agent sets the default). Must be loopback.
	EventAddr string
	// EventPortFiles are where the event port's address and secret are
	// published for this system user's hooks (events.PortFiles). When empty,
	// the port accepts any local caller (tests only).
	EventPortFiles []string

	// EventSpoolDir is the local, durable spool for offline event backfill
	// (at-least-once delivery + hub dedup). When "", the agent forwards events
	// best-effort over the live connection only (tests leave it empty; cmd/agent
	// sets the default). EventSpoolMaxBytes bounds the spool (0 = default).
	EventSpoolDir      string
	EventSpoolMaxBytes int64
}

// Agent connects to the hub and serves it until the context ends.
type Agent struct {
	cfg    Config
	url    string
	dialer *websocket.Dialer
	rec    *record.Recorder // nil when recording is off

	table   *events.Table        // AI session status table (always set)
	evSrv   *events.Server       // event port; nil when EventAddr is ""
	evspool *EventSpool          // durable event spool; nil when EventSpoolDir is ""
	curConn atomic.Pointer[conn] // the live hub connection, for event forwarding

	upd updateState // M5 auto-update throttle + test seams (see update.go)
}

// New validates cfg and returns an Agent.
func New(cfg Config) (*Agent, error) {
	u, err := NormalizeHubURL(cfg.HubURL)
	if err != nil {
		return nil, err
	}
	if cfg.Token == "" {
		return nil, errors.New("agent token is required")
	}
	if cfg.Poll <= 0 {
		cfg.Poll = DefaultPoll
	}
	if cfg.Backend == nil {
		cfg.Backend = LocalBackend{}
	}
	if cfg.Logf == nil {
		cfg.Logf = log.Printf
	}
	if cfg.TokenRejectedBackoff <= 0 {
		cfg.TokenRejectedBackoff = DefaultTokenRejectedBackoff
	}
	if cfg.Machine == nil {
		m := DescribeMachine()
		cfg.Machine = &m
	}
	a := &Agent{
		cfg: cfg,
		url: u,
		dialer: &websocket.Dialer{
			Proxy:            http.ProxyFromEnvironment,
			HandshakeTimeout: handshakeTimeout,
		},
	}
	// Unsent recordings and events belong to the account whose token they were
	// made under; never deliver them to another one.
	if err := claimSpools(cfg.Token, cfg.RecordDir, cfg.EventSpoolDir); err != nil {
		cfg.Logf("agent: recording and offline events disabled: cannot clear the previous account's data: %v", err)
		cfg.RecordDir, cfg.EventSpoolDir = "", ""
		a.cfg = cfg
	}
	if cfg.RecordDir != "" {
		rec, err := record.New(cfg.RecordDir, cfg.RecordMaxSpool, cfg.Logf)
		if err != nil {
			// Recording must never stop the agent from running.
			cfg.Logf("agent: recording disabled: %v", err)
		} else {
			a.rec = rec
		}
	}
	a.table = events.NewTable()
	if cfg.EventSpoolDir != "" {
		sp, err := OpenEventSpool(cfg.EventSpoolDir, cfg.EventSpoolMaxBytes, cfg.Logf)
		if err != nil {
			// The spool must never stop the agent from running; without it
			// events are forwarded best-effort over the live connection.
			cfg.Logf("agent: event spool disabled: %v", err)
		} else {
			a.evspool = sp
		}
	}
	if cfg.EventAddr != "" {
		srv := events.NewServer(a.table, a.forwardEvent, a.refreshSessions, cfg.Logf)
		if len(cfg.EventPortFiles) > 0 {
			if err := srv.UsePortFile(cfg.EventPortFiles); err != nil {
				return nil, err
			}
		}
		if err := srv.Start(cfg.EventAddr); err != nil {
			// The event port is best-effort: warn and keep the agent running.
			cfg.Logf("agent: event port disabled: %v", err)
		} else {
			a.evSrv = srv
			cfg.Logf("agent: event port listening on %s", srv.Addr())
			// Codex never reports approvals through its notify hook, so detect
			// them from the session's output stream (record/osc9.go) and inject
			// a waiting_approval event through the same pipeline as a hook POST,
			// with a TTL backstop so a stale one-tap button cannot keep arming.
			if a.rec != nil {
				a.rec.SetApprovalHook(newCodexApprovals(srv).note)
			}
		}
	}
	return a, nil
}

// forwardEvent delivers a SessionEvent to the hub. With an event spool (the
// default), the event is assigned an id, persisted and then sent by the
// per-connection sender with at-least-once semantics (resent on reconnect, the
// hub dedups by id); nothing is lost across a disconnect or agent restart.
// Without a spool it falls back to a best-effort send over the live connection.
func (a *Agent) forwardEvent(ev *proto.SessionEvent) {
	if a.evspool != nil {
		a.evspool.Append(ev) // assigns id + persists; the sender delivers it
		return
	}
	if c := a.curConn.Load(); c != nil {
		_ = c.send(&proto.Msg{Type: proto.TypeEvent, Event: ev})
	}
}

// refreshSessions nudges the live connection to rediscover and resend sessions
// soon, so a status change shows up near-real-time.
func (a *Agent) refreshSessions() {
	if c := a.curConn.Load(); c != nil {
		c.triggerRefresh()
	}
}

// EventAddr returns the event port's actual listening address ("" when off).
func (a *Agent) EventAddr() string {
	if a.evSrv == nil {
		return ""
	}
	return a.evSrv.Addr()
}

// Recorder returns the session recorder, or nil if recording is off.
func (a *Agent) Recorder() *record.Recorder { return a.rec }

// Close releases agent-wide resources (the recorder). Run does not need it;
// callers that create an Agent without Run may call it.
func (a *Agent) Close() {
	if a.rec != nil {
		a.rec.Close()
	}
	if a.evSrv != nil {
		_ = a.evSrv.Close()
	}
	if a.evspool != nil {
		_ = a.evspool.Close()
	}
}

// URL returns the normalized hub WebSocket URL.
func (a *Agent) URL() string { return a.url }

// NormalizeHubURL turns ws://, wss://, http://, https:// or a bare host[:port]
// into the agent endpoint URL ending in /ws/agent.
func NormalizeHubURL(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", errors.New("hub URL is required")
	}
	if !strings.Contains(s, "://") {
		s = "ws://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("invalid hub URL: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "ws", "http":
		u.Scheme = "ws"
	case "wss", "https":
		u.Scheme = "wss"
	default:
		return "", fmt.Errorf("unsupported hub URL scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return "", fmt.Errorf("hub URL %q has no host", s)
	}
	p := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(p, "/ws/agent") {
		p += "/ws/agent"
	}
	u.Path = p
	u.RawPath = ""
	u.Fragment = ""
	return u.String(), nil
}

// DescribeMachine describes the local host for the hello frame.
func DescribeMachine() proto.Machine {
	host, _ := os.Hostname()
	m := proto.Machine{
		Hostname:     host,
		OS:           runtime.GOOS,
		Arch:         runtime.GOARCH,
		AgentVersion: Version,
		Proto:        proto.Version,
		Kinds:        discover.Kinds(),
	}
	if m.Kinds == nil {
		m.Kinds = []string{}
	}
	if u, err := user.Current(); err == nil {
		m.User = u.Username
		m.Home = u.HomeDir
	}
	if m.Home == "" {
		m.Home, _ = os.UserHomeDir()
	}
	return m
}

// Run connects and reconnects with exponential backoff until ctx is done.
func (a *Agent) Run(ctx context.Context) error {
	if a.rec != nil {
		defer a.rec.Close()
	}
	if a.evSrv != nil {
		defer a.evSrv.Close()
	}
	if a.evspool != nil {
		defer a.evspool.Close()
	}
	backoff := minBackoff
	for {
		start := time.Now()
		err := a.runOnce(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Since(start) >= stableConnection {
			backoff = minBackoff
		}
		var wait time.Duration
		if errors.Is(err, errTokenRejected) {
			wait = a.cfg.TokenRejectedBackoff
			a.cfg.Logf("agent: token 被拒绝（可能已吊销），%s 后重试 (HTTP 401 from %s; check the token or re-register with `cc-fleet-hub agent add`)",
				fmtWait(wait), a.url)
		} else {
			wait = jitter(backoff)
			a.cfg.Logf("agent: disconnected: %v; reconnecting in %s", err, wait.Round(100*time.Millisecond))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// fmtWait renders a wait like "5 分钟" for whole minutes, else Go syntax.
func fmtWait(d time.Duration) string {
	if d >= time.Minute && d%time.Minute == 0 {
		return fmt.Sprintf("%d 分钟", int(d/time.Minute))
	}
	return d.String()
}

// jitter returns d ±20%, capped at maxBackoff.
func jitter(d time.Duration) time.Duration {
	j := time.Duration(float64(d) * (0.8 + 0.4*rand.Float64()))
	if j > maxBackoff {
		j = maxBackoff
	}
	return j
}

// runOnce serves one connection until it breaks.
func (a *Agent) runOnce(ctx context.Context) error {
	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer "+a.cfg.Token)
	ws, resp, err := a.dialer.DialContext(ctx, a.url, hdr)
	if err != nil {
		if resp != nil {
			if resp.StatusCode == http.StatusUnauthorized {
				return errTokenRejected
			}
			return fmt.Errorf("dial %s: %w (HTTP %d)", a.url, err, resp.StatusCode)
		}
		return fmt.Errorf("dial %s: %w", a.url, err)
	}
	a.cfg.Logf("agent: connected to %s", a.url)
	cctx, cancel := context.WithCancel(ctx)
	c := &conn{
		a:       a,
		ws:      ws,
		ctx:     cctx,
		cancel:  cancel,
		streams: map[string]*stream{},
		refresh: make(chan struct{}, 1),
	}
	a.curConn.Store(c)
	defer a.curConn.CompareAndSwap(c, nil)
	return c.serve()
}

// conn is one live hub connection.
type conn struct {
	a      *Agent
	ws     *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc

	wmu sync.Mutex // serializes writes

	smu     sync.Mutex
	streams map[string]*stream
	// vncStreams holds browser-remote-desktop streams (vnc.open); guarded by
	// smu and sharing the tombstone set with terminal streams.
	vncStreams map[string]*vncStream
	// tombstones holds ids the hub closed before they were registered
	// (term_close overtaking a slow term.open); bounded FIFO.
	tombstones map[string]struct{}
	tombOrder  []string

	m4mu      sync.Mutex
	m4streams map[string]*m4stream // active file.tail streams

	refresh chan struct{}
}

func (c *conn) send(m *proto.Msg) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(writeTimeout))
	if err := c.ws.WriteMessage(websocket.TextMessage, b); err != nil {
		c.cancel()
		return err
	}
	return nil
}

func (c *conn) serve() error {
	defer c.ws.Close()
	defer c.cancel()
	defer c.closeAllStreams()
	defer c.closeAllVNCStreams()
	defer c.closeAllM4Streams()

	if err := c.send(&proto.Msg{Type: proto.TypeHello, Machine: c.a.cfg.Machine}); err != nil {
		return fmt.Errorf("send hello: %w", err)
	}

	// Close the socket when the context ends so the blocking read returns.
	go func() {
		<-c.ctx.Done()
		c.wmu.Lock()
		_ = c.ws.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		c.wmu.Unlock()
		c.ws.Close()
	}()
	go c.sessionsLoop()
	go c.pingLoop()
	go c.recSendLoop()
	go c.eventSendLoop()

	_ = c.ws.SetReadDeadline(time.Now().Add(readTimeout))
	c.ws.SetPingHandler(func(data string) error {
		_ = c.ws.SetReadDeadline(time.Now().Add(readTimeout))
		c.wmu.Lock()
		defer c.wmu.Unlock()
		err := c.ws.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(writeTimeout))
		if errors.Is(err, websocket.ErrCloseSent) {
			return nil
		}
		return err
	})
	c.ws.SetPongHandler(func(string) error {
		return c.ws.SetReadDeadline(time.Now().Add(readTimeout))
	})

	for {
		_, data, err := c.ws.ReadMessage()
		if err != nil {
			if c.ctx.Err() != nil {
				return c.ctx.Err()
			}
			return err
		}
		_ = c.ws.SetReadDeadline(time.Now().Add(readTimeout))
		var m proto.Msg
		if err := json.Unmarshal(data, &m); err != nil {
			c.a.cfg.Logf("agent: bad frame from hub: %v", err)
			continue
		}
		c.dispatch(&m)
	}
}

func (c *conn) dispatch(m *proto.Msg) {
	switch m.Type {
	case proto.TypeReq:
		go c.handleReq(m)
	case proto.TypeTermIn:
		if s := c.stream(m.Stream); s != nil {
			s.write(m.Bytes)
		} else if v := c.vncStream(m.Stream); v != nil {
			v.write(m.Bytes)
		}
	case proto.TypeTermResize:
		if s := c.stream(m.Stream); s != nil {
			s.resize(m.Cols, m.Rows)
		}
	case proto.TypeTermClose:
		if v := c.closeVNCFromHub(m.Stream); v != nil {
			go v.close()
		} else if s := c.closeFromHub(m.Stream); s != nil {
			go s.close()
		}
	case proto.TypeStreamClose:
		c.closeM4StreamFromHub(m.Stream)
	case proto.TypeUpdate:
		if m.Update != nil {
			go c.a.handleUpdate(*m.Update)
		}
	case proto.TypeEventAck:
		if c.a.evspool != nil && m.ID != "" {
			c.a.evspool.Ack(m.ID)
		}
	case proto.TypePing:
		go func() { _ = c.send(&proto.Msg{Type: proto.TypePong}) }()
	case proto.TypePong:
	default:
		c.a.cfg.Logf("agent: ignoring frame type %q", m.Type)
	}
}

func (c *conn) pingLoop() {
	t := time.NewTicker(pingInterval)
	defer t.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
			_ = c.send(&proto.Msg{Type: proto.TypePing})
		}
	}
}

// triggerRefresh asks the sessions loop to rediscover soon.
func (c *conn) triggerRefresh() {
	select {
	case c.refresh <- struct{}{}:
	default:
	}
}

func (c *conn) sessionsLoop() {
	var last []byte
	var lastSent time.Time
	t := time.NewTicker(c.a.cfg.Poll)
	defer t.Stop()
	for {
		ctx, cancel := context.WithTimeout(c.ctx, discoverTimeout)
		sess, err := c.a.cfg.Backend.Sessions(ctx)
		cancel()
		if c.ctx.Err() != nil {
			return
		}
		if err != nil {
			c.a.cfg.Logf("agent: discover: %v", err)
		} else {
			if sess == nil {
				sess = []proto.Session{}
			}
			if c.a.rec != nil {
				c.a.rec.Update(sess)
				c.adjustAttached(sess)
			}
			if c.a.table != nil {
				c.a.table.Stamp(sess)
			}
			b, _ := json.Marshal(sess)
			if !bytes.Equal(b, last) || time.Since(lastSent) >= resendInterval {
				if err := c.send(&proto.Msg{Type: proto.TypeSessions, Sessions: sess}); err != nil {
					return
				}
				last, lastSent = b, time.Now()
			}
		}
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
		case <-c.refresh:
			select { // let the change settle (e.g. typed command echoes)
			case <-c.ctx.Done():
				return
			case <-time.After(refreshAfterWrite):
			}
		}
	}
}

func (c *conn) handleReq(m *proto.Msg) {
	ctx, cancel := context.WithTimeout(c.ctx, reqTimeout)
	defer cancel()
	data, after, err := c.call(ctx, m.Method, m.Params)
	resp := &proto.Msg{Type: proto.TypeResp, ID: m.ID}
	if err != nil {
		resp.Error = err.Error()
	} else {
		if data == nil {
			data = struct{}{}
		}
		b, merr := json.Marshal(data)
		if merr != nil {
			resp.Error = "encode result: " + merr.Error()
		} else {
			resp.OK = true
			resp.Data = b
		}
	}
	sendErr := c.send(resp)
	if after != nil {
		after(sendErr == nil && resp.OK)
	}
}

func decode(params json.RawMessage, v any) error {
	if len(params) == 0 {
		return errors.New("missing params")
	}
	if err := json.Unmarshal(params, v); err != nil {
		return fmt.Errorf("invalid params: %w", err)
	}
	return nil
}

// call executes one RPC. after (optional) runs once the response was sent.
func (c *conn) call(ctx context.Context, method string, params json.RawMessage) (data any, after func(ok bool), err error) {
	b := c.a.cfg.Backend
	switch method {
	case proto.MethodSessionCreate:
		var p proto.CreateParams
		if err := decode(params, &p); err != nil {
			return nil, nil, err
		}
		s, err := b.Create(ctx, p)
		if err != nil {
			return nil, nil, err
		}
		c.triggerRefresh()
		return s, nil, nil
	case proto.MethodSessionKill:
		var p proto.TargetParams
		if err := decode(params, &p); err != nil {
			return nil, nil, err
		}
		if err := b.Kill(ctx, p); err != nil {
			return nil, nil, err
		}
		c.triggerRefresh()
		return struct{}{}, nil, nil
	case proto.MethodSessionRename:
		var p proto.RenameParams
		if err := decode(params, &p); err != nil {
			return nil, nil, err
		}
		s, err := b.Rename(ctx, p)
		if err != nil {
			return nil, nil, err
		}
		c.triggerRefresh()
		return s, nil, nil
	case proto.MethodSessionSend:
		var p proto.SendParams
		if err := decode(params, &p); err != nil {
			return nil, nil, err
		}
		if err := b.Send(ctx, p); err != nil {
			return nil, nil, err
		}
		c.triggerRefresh()
		return struct{}{}, nil, nil
	case proto.MethodSessionSnapshot:
		var p proto.SnapshotParams
		if err := decode(params, &p); err != nil {
			return nil, nil, err
		}
		s, err := b.Snapshot(ctx, p)
		if err != nil {
			return nil, nil, err
		}
		return s, nil, nil
	case proto.MethodTermOpen:
		var p proto.TermOpenParams
		if err := decode(params, &p); err != nil {
			return nil, nil, err
		}
		s, err := c.openStream(ctx, p)
		if err != nil {
			return nil, nil, err
		}
		return struct{}{}, func(ok bool) {
			if ok {
				s.start()
			} else if c.removeStream(s.id) != nil {
				go s.close()
			}
		}, nil
	case proto.MethodVncInfo:
		return vncInfo(), nil, nil
	case proto.MethodVncEnsure:
		var p proto.VncEnsureParams
		if err := decode(params, &p); err != nil {
			return nil, nil, err
		}
		return ensureVNC(ctx, p), nil, nil
	case proto.MethodVncOpen:
		var p proto.VncOpenParams
		if err := decode(params, &p); err != nil {
			return nil, nil, err
		}
		s, err := c.openVNC(ctx, p)
		if err != nil {
			return nil, nil, err
		}
		return struct{}{}, func(ok bool) {
			if ok {
				s.start()
			} else {
				s.close()
			}
		}, nil
	case proto.MethodRecordConfig:
		var p proto.RecordConfigParams
		if err := decode(params, &p); err != nil {
			return nil, nil, err
		}
		if c.a.rec != nil {
			c.a.rec.SetEnabled(p.Enabled)
		}
		// Backends that record sessions themselves (the Windows ConPTY backend
		// writes to the spool directly, not via the Recorder's observers) must
		// honor the same switch. The Unix backend records via the Recorder and
		// does not implement recToggler, so this assertion is a no-op there.
		if rt, ok := c.a.cfg.Backend.(recToggler); ok {
			rt.SetRecording(p.Enabled)
		}
		return struct{}{}, nil, nil
	}
	// M4 methods (sys/proc/svc, files/git/tail, fwd) register with rpcm4.
	if data, ok, err := c.callM4(ctx, method, params); ok {
		return data, nil, err
	}
	return nil, nil, fmt.Errorf("unknown method %q", method)
}
