package hub

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ccfleet/internal/proto"

	"github.com/gorilla/websocket"
)

const (
	agentWriteTimeout = 10 * time.Second
	agentReadLimit    = 32 << 20 // snapshots with ANSI and long scrollback can be large
)

var (
	errAgentGone    = errors.New("agent disconnected")
	errCallTimeout  = errors.New("agent did not respond in time")
	errStreamExists = errors.New("stream id already in use")
)

var agentUpgrader = websocket.Upgrader{
	ReadBufferSize:  16 << 10,
	WriteBufferSize: 16 << 10,
	// Agents authenticate with a bearer header, which browsers cannot set on
	// WebSocket requests, so there is no cross-site risk here.
	CheckOrigin: func(*http.Request) bool { return true },
}

// agentConn is one live agent WebSocket.
type agentConn struct {
	hub       *Hub
	ws        *websocket.Conn
	owner     string // user the token belongs to
	name      string // machine name within owner
	tokenHash string
	ip        string

	writeMu sync.Mutex
	nextID  atomic.Uint64

	mu      sync.Mutex
	pending map[string]chan proto.Msg
	streams map[string]*termStream

	// ingestMu is held while a frame is being stored, so that a revoked
	// machine cannot add data after its owner's data was set aside.
	ingestMu sync.Mutex

	done      chan struct{}
	once      sync.Once
	reason    string
	attached  atomic.Bool
	recording atomic.Bool // effective per-machine recording switch (global AND not disabled)

	// Auto-update (M5): the agent's reported build version (from hello) and the
	// last dist version we notified it about, so the same version is pushed at
	// most once per connection.
	agentVersion string
	updateMu     sync.Mutex
	notifiedVer  string
}

func (h *Hub) handleAgentWS(w http.ResponseWriter, r *http.Request) {
	ip := h.clientIP(r)
	auth := r.Header.Get("Authorization")
	tok, ok := strings.CutPrefix(auth, "Bearer ")
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	entry, ok := h.config().LookupToken(strings.TrimSpace(tok))
	if !ok {
		h.log.Printf("hub: agent connection with invalid token from %s", ip)
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	ws, err := agentUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return // Upgrade already replied
	}
	c := &agentConn{
		hub:       h,
		ws:        ws,
		owner:     entry.Owner,
		name:      entry.Name,
		tokenHash: entry.TokenHash,
		ip:        ip,
		pending:   map[string]chan proto.Msg{},
		streams:   map[string]*termStream{},
		done:      make(chan struct{}),
	}
	c.run()
}

func (c *agentConn) key() machineKey { return machineKey{c.owner, c.name} }

// run performs the hello handshake and then the read loop. It returns when
// the connection is closed.
func (c *agentConn) run() {
	h := c.hub
	c.ws.SetReadLimit(agentReadLimit)
	_ = c.ws.SetReadDeadline(time.Now().Add(h.opts.HelloTimeout))
	var hello proto.Msg
	if err := c.ws.ReadJSON(&hello); err != nil || hello.Type != proto.TypeHello {
		h.log.Printf("hub: agent %s/%s from %s: expected hello first", c.owner, c.name, c.ip)
		c.closeWS(websocket.ClosePolicyViolation, "expected hello")
		return
	}
	if !h.attach(c, hello.Machine) {
		c.closeWS(websocket.ClosePolicyViolation, "token revoked")
		return
	}
	c.attached.Store(true)
	h.log.Printf("hub: agent %s/%s connected from %s", c.owner, c.name, c.ip)
	h.audit.write(AuditEvent{Event: "agent_connect", User: c.owner, Owner: c.owner, IP: c.ip, Machine: c.name})

	extend := func() { _ = c.ws.SetReadDeadline(time.Now().Add(h.opts.ReadTimeout)) }
	extend()
	c.ws.SetPongHandler(func(string) error { extend(); h.touch(c, nil, false); return nil })
	c.ws.SetPingHandler(func(data string) error {
		extend()
		err := c.ws.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(agentWriteTimeout))
		if err != nil && !errors.Is(err, websocket.ErrCloseSent) {
			return err
		}
		return nil
	})
	go c.pinger()
	// Tell the agent the current (per-machine) recording setting once, after
	// connecting.
	rec := h.machineRecordEnabled(c.owner, c.name)
	c.recording.Store(rec)
	c.sendRecordConfig(rec)

	// Auto-update: remember the agent's build version and, if a newer signed
	// release is published in DistDir, notify it now and on a periodic tick.
	if hello.Machine != nil {
		c.agentVersion = hello.Machine.AgentVersion
	}
	c.checkUpdate()
	go c.updater()

	reason := "connection closed"
	for {
		var m proto.Msg
		if err := c.ws.ReadJSON(&m); err != nil {
			var ne interface{ Timeout() bool }
			if errors.As(err, &ne) && ne.Timeout() {
				reason = "read timeout"
			}
			break
		}
		extend()
		c.handle(&m)
	}
	c.shutdown(reason)
}

func (c *agentConn) handle(m *proto.Msg) {
	h := c.hub
	if m.Type == proto.TypeRec || m.Type == proto.TypeEvent {
		c.ingestMu.Lock()
		defer c.ingestMu.Unlock()
		select {
		case <-c.done:
			return
		default:
		}
	}
	switch m.Type {
	case proto.TypeSessions:
		s := m.Sessions
		if s == nil {
			s = []proto.Session{}
		}
		h.touch(c, s, true)
		if h.rec != nil && c.recording.Load() {
			live := make(map[string]bool, len(s))
			for _, sess := range s {
				live[sess.ID] = true
			}
			h.rec.retainSessions(c.owner, c.name, live)
		}
	case proto.TypeResp:
		h.touch(c, nil, false)
		c.mu.Lock()
		ch := c.pending[m.ID]
		delete(c.pending, m.ID)
		c.mu.Unlock()
		if ch != nil {
			ch <- *m // buffered, never blocks
		}
	case proto.TypeTermOut:
		h.touch(c, nil, false)
		if s := c.stream(m.Stream); s != nil {
			s.output(m.Bytes)
		}
	case proto.TypeTermExit:
		h.touch(c, nil, false)
		c.mu.Lock()
		s := c.streams[m.Stream]
		delete(c.streams, m.Stream)
		c.mu.Unlock()
		if s != nil {
			s.agentEnded.Store(true)
			s.finish(m.Error)
		}
	case proto.TypeStreamData:
		// file.tail byte stream: same relay plumbing as term_out.
		h.touch(c, nil, false)
		if s := c.stream(m.Stream); s != nil {
			s.output(m.Bytes)
		}
	case proto.TypeStreamClose:
		// Agent ended a file.tail stream (EOF, error, or follow stopped).
		h.touch(c, nil, false)
		c.mu.Lock()
		s := c.streams[m.Stream]
		delete(c.streams, m.Stream)
		c.mu.Unlock()
		if s != nil {
			s.agentEnded.Store(true)
			s.finish(m.Error)
		}
	case proto.TypeRec:
		h.touch(c, nil, false)
		if h.rec != nil && c.recording.Load() {
			h.rec.record(c.owner, c.name, m.Rec)
		}
	case proto.TypeEvent:
		h.touch(c, nil, false)
		if m.Event != nil {
			h.ingestEvent(c.owner, c.name, m.Event)
			// At-least-once delivery: ack by id so the agent advances its spool.
			// Whether newly inserted or a dedup'd resend, the event is durably
			// stored, so the ack is always safe. Id-less (legacy) agents get no
			// ack and keep their old fire-and-forget behaviour.
			if m.Event.ID != "" {
				_ = c.send(&proto.Msg{Type: proto.TypeEventAck, ID: m.Event.ID})
			}
		}
	case proto.TypePing:
		h.touch(c, nil, false)
		_ = c.send(&proto.Msg{Type: proto.TypePong})
	case proto.TypePong, proto.TypeHello:
		h.touch(c, nil, false)
	default:
		h.log.Printf("hub: agent %s/%s sent unknown message type %q", c.owner, c.name, m.Type)
	}
}

func (c *agentConn) pinger() {
	t := time.NewTicker(c.hub.opts.PingInterval)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-t.C:
			if err := c.ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(agentWriteTimeout)); err != nil {
				c.shutdown("ping failed")
				return
			}
		}
	}
}

// send writes one frame; safe for concurrent use.
func (c *agentConn) send(m *proto.Msg) error {
	select {
	case <-c.done:
		return errAgentGone
	default:
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(agentWriteTimeout))
	if err := c.ws.WriteJSON(m); err != nil {
		go c.shutdown("write failed")
		return errAgentGone
	}
	return nil
}

// call sends an RPC request and waits for the matching resp.
func (c *agentConn) call(ctx context.Context, method string, params json.RawMessage) (proto.Msg, error) {
	id := strconv.FormatUint(c.nextID.Add(1), 10)
	ch := make(chan proto.Msg, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()
	if len(params) == 0 {
		params = json.RawMessage("{}")
	}
	if err := c.send(&proto.Msg{Type: proto.TypeReq, ID: id, Method: method, Params: params}); err != nil {
		return proto.Msg{}, err
	}
	t := time.NewTimer(c.hub.opts.CallTimeout)
	defer t.Stop()
	select {
	case m := <-ch:
		return m, nil
	case <-t.C:
		return proto.Msg{}, errCallTimeout
	case <-c.done:
		return proto.Msg{}, errAgentGone
	case <-ctx.Done():
		return proto.Msg{}, ctx.Err()
	}
}

// sendRecordConfig tells the agent whether to record its sessions.
func (c *agentConn) sendRecordConfig(enabled bool) {
	params, _ := json.Marshal(proto.RecordConfigParams{Enabled: enabled})
	id := strconv.FormatUint(c.nextID.Add(1), 10)
	_ = c.send(&proto.Msg{Type: proto.TypeReq, ID: id, Method: proto.MethodRecordConfig, Params: params})
}

func (c *agentConn) stream(id string) *termStream {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.streams[id]
}

func (c *agentConn) addStream(s *termStream) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	select {
	case <-c.done:
		return errAgentGone
	default:
	}
	if _, dup := c.streams[s.id]; dup {
		return errStreamExists
	}
	c.streams[s.id] = s
	return nil
}

// removeStream unregisters s; reports whether it was still registered.
func (c *agentConn) removeStream(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.streams[id]
	delete(c.streams, id)
	return ok
}

func (c *agentConn) closeWS(code int, text string) {
	// WriteControl may be used concurrently with other writers.
	_ = c.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, text), time.Now().Add(time.Second))
	_ = c.ws.Close()
}

// shutdown closes the connection once: pending calls fail, browser streams
// are ended, and the machine is marked offline.
func (c *agentConn) shutdown(reason string) {
	c.once.Do(func() {
		c.reason = reason
		close(c.done)
		c.closeWS(websocket.CloseGoingAway, reason)
		c.mu.Lock()
		streams := c.streams
		c.streams = map[string]*termStream{}
		c.mu.Unlock()
		for _, s := range streams {
			s.agentEnded.Store(true)
			s.finish("machine disconnected: " + reason)
		}
		if c.hub.detach(c) { // detaches only when c is the live connection
			// The machine is now offline: flush its recordings and end spectators.
			c.hub.rec.closeMachine(c.owner, c.name)
		}
		if c.attached.Load() {
			c.hub.log.Printf("hub: agent %s/%s disconnected (%s)", c.owner, c.name, reason)
			c.hub.audit.write(AuditEvent{Event: "agent_disconnect", User: c.owner, Owner: c.owner, IP: c.ip, Machine: c.name, Detail: reason})
		}
	})
}
