package hub

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"ccfleet/internal/proto"

	"github.com/gorilla/websocket"
)

const (
	browserWriteTimeout = 10 * time.Second
	browserReadLimit    = 4 << 20  // xterm sends a whole paste as one frame
	termInChunk         = 32 << 10 // max bytes per term_in frame to the agent
	streamOutBuffer     = 1024     // queued output frames before a slow browser is dropped
	vncOutBuffer        = 4096     // larger queue for /ws/vnc: RFB framebuffer bursts are far burstier than terminal text
	maxTermDim          = 1000
)

var termUpgrader = websocket.Upgrader{
	ReadBufferSize:  4 << 10,
	WriteBufferSize: 32 << 10,
	// Origin must be present and same-origin (CSWSH protection).
	CheckOrigin: func(r *http.Request) bool { return sameOrigin(r, true) },
}

// termStream relays one browser terminal WebSocket to an agent stream.
type termStream struct {
	id       string
	ws       *websocket.Conn
	readonly bool

	mu      sync.Mutex
	closed  bool
	exitErr string
	out     chan []byte

	agentEnded atomic.Bool // agent already finished the stream; no term_close needed
	writerDone chan struct{}
}

// output queues terminal output for the browser. Called only from the agent
// read loop. A browser too slow to keep up is disconnected.
func (s *termStream) output(b []byte) {
	if len(b) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	select {
	case s.out <- b:
	default:
		s.closed = true
		s.exitErr = "browser too slow; output overflow"
		close(s.out)
	}
}

// finish ends the stream: the writer flushes queued output, sends the exit
// frame and closes the browser connection.
func (s *termStream) finish(errMsg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	s.exitErr = errMsg
	close(s.out)
}

func (s *termStream) writer(pingEvery time.Duration) {
	defer close(s.writerDone)
	t := time.NewTicker(pingEvery)
	defer t.Stop()
	for {
		select {
		case b, ok := <-s.out:
			if !ok {
				s.mu.Lock()
				msg := s.exitErr
				s.mu.Unlock()
				ctl, _ := json.Marshal(proto.BrowserCtl{Type: "exit", Error: msg})
				_ = s.ws.SetWriteDeadline(time.Now().Add(browserWriteTimeout))
				_ = s.ws.WriteMessage(websocket.TextMessage, ctl)
				_ = s.ws.WriteControl(websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
				_ = s.ws.Close()
				return
			}
			_ = s.ws.SetWriteDeadline(time.Now().Add(browserWriteTimeout))
			if err := s.ws.WriteMessage(websocket.BinaryMessage, b); err != nil {
				_ = s.ws.Close()
				s.finish("")
				drain(s.out)
				return
			}
		case <-t.C:
			if err := s.ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(browserWriteTimeout)); err != nil {
				_ = s.ws.Close()
				s.finish("")
				drain(s.out)
				return
			}
		}
	}
}

func drain(ch chan []byte) {
	for range ch {
	}
}

func newStreamID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func parseDim(s string, def int) int {
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return def
	}
	if n > maxTermDim {
		return maxTermDim
	}
	return n
}

func (h *Hub) handleTermWS(w http.ResponseWriter, r *http.Request) {
	ip := h.clientIP(r)
	login := authOf(r)
	user := login.user
	if !sameOrigin(r, true) {
		writeError(w, http.StatusForbidden, "cross-origin request rejected")
		return
	}
	q := r.URL.Query()
	name, session := q.Get("machine"), q.Get("session")
	if name == "" || session == "" {
		writeError(w, http.StatusBadRequest, "machine and session are required")
		return
	}
	cols, rows := parseDim(q.Get("cols"), 80), parseDim(q.Get("rows"), 24)
	readonly := q.Get("readonly") == "1" || q.Get("readonly") == "true"
	owner, allowed := h.targetOwner(r, user)
	auditOwner := ""
	if owner != user {
		auditOwner = owner
	}
	exists, conn := false, (*agentConn)(nil)
	if allowed {
		exists, conn = h.lookupMachine(owner, name)
	} else {
		auditOwner = q.Get("owner") // non-admin probing another owner
	}
	if !exists || conn == nil {
		// Browsers cannot read the HTTP status of a failed WebSocket
		// handshake, so complete it and report the reason as an exit frame.
		// A non-admin naming another owner looks exactly like an unknown machine.
		reason := "unknown machine"
		if exists {
			reason = "machine offline"
		}
		h.audit.write(AuditEvent{Event: "term_open", User: user, Owner: auditOwner, IP: ip, Machine: name, Session: session,
			OK: boolp(false), Error: reason})
		if ws, err := termUpgrader.Upgrade(w, r, nil); err == nil {
			ctl, _ := json.Marshal(proto.BrowserCtl{Type: "exit", Error: reason})
			_ = ws.WriteMessage(websocket.TextMessage, ctl)
			_ = ws.WriteMessage(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
			_ = ws.Close()
		}
		return
	}
	ws, err := termUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(browserReadLimit)
	s := &termStream{
		id:         newStreamID(),
		ws:         ws,
		readonly:   readonly,
		out:        make(chan []byte, streamOutBuffer),
		writerDone: make(chan struct{}),
	}
	go s.writer(h.opts.PingInterval)

	// Tie the terminal to the login so logout / password change / user
	// deletion / expiry closes it.
	untrack, ok := h.sessions.track(login.key, s)
	if !ok {
		h.audit.write(AuditEvent{Event: "term_open", User: user, Owner: auditOwner, IP: ip, Machine: name, Session: session, Stream: s.id,
			OK: boolp(false), Error: loggedOutMsg})
		s.finish(loggedOutMsg)
		<-s.writerDone
		return
	}
	defer untrack()
	loginKey := login.key

	ev := AuditEvent{Event: "term_open", User: user, Owner: auditOwner, IP: ip, Machine: name, Session: session, Stream: s.id,
		Detail: "readonly=" + strconv.FormatBool(readonly)}
	if err := conn.addStream(s); err != nil {
		ev.OK, ev.Error = boolp(false), err.Error()
		h.audit.write(ev)
		s.finish(err.Error())
		<-s.writerDone
		return
	}
	params, _ := json.Marshal(proto.TermOpenParams{Stream: s.id, Session: session, Cols: cols, Rows: rows, ReadOnly: readonly})
	resp, err := conn.call(context.Background(), proto.MethodTermOpen, params)
	if err == nil && !resp.OK {
		err = errString(resp.Error)
		if resp.Error == "" {
			err = errString("term.open failed")
		}
	}
	if err != nil {
		conn.removeStream(s.id)
		if err == errCallTimeout {
			// The agent may still open it later; make sure it is torn down.
			_ = conn.send(&proto.Msg{Type: proto.TypeTermClose, Stream: s.id})
		}
		ev.OK, ev.Error = boolp(false), err.Error()
		h.audit.write(ev)
		s.finish(err.Error())
		<-s.writerDone
		return
	}
	ev.OK = boolp(true)
	h.audit.write(ev)
	h.log.Printf("hub: terminal %s opened by %s: %s/%s from %s", s.id, user, name, session, ip)

	// Browser -> agent.
	readTimeout := h.opts.ReadTimeout + h.opts.PingInterval
	extend := func() { _ = ws.SetReadDeadline(time.Now().Add(readTimeout)) }
	extend()
	ws.SetPongHandler(func(string) error { extend(); return nil })
	for {
		typ, data, err := ws.ReadMessage()
		if err != nil {
			break
		}
		extend()
		// Terminal use counts as login activity; an expired login ends the
		// stream (validateKey finishes it).
		if _, ok := h.sessions.validateKey(loginKey); !ok {
			s.finish(loggedOutMsg)
			break
		}
		switch typ {
		case websocket.BinaryMessage:
			if s.readonly || len(data) == 0 {
				continue
			}
			h.rec.recordInput(owner, name, session, data)
			for len(data) > 0 && err == nil {
				n := min(len(data), termInChunk)
				err = conn.send(&proto.Msg{Type: proto.TypeTermIn, Stream: s.id, Bytes: data[:n]})
				data = data[n:]
			}
		case websocket.TextMessage:
			var ctl proto.BrowserCtl
			if s.readonly || json.Unmarshal(data, &ctl) != nil || ctl.Type != "resize" {
				continue // read-only viewers must not change the window size
			}
			if ctl.Cols <= 0 || ctl.Rows <= 0 || ctl.Cols > maxTermDim || ctl.Rows > maxTermDim {
				continue
			}
			err = conn.send(&proto.Msg{Type: proto.TypeTermResize, Stream: s.id, Cols: ctl.Cols, Rows: ctl.Rows})
		}
		if err != nil {
			break
		}
	}

	// Browser gone (or stream finished by agent / writer).
	if conn.removeStream(s.id) && !s.agentEnded.Load() {
		_ = conn.send(&proto.Msg{Type: proto.TypeTermClose, Stream: s.id})
	}
	s.finish("")
	<-s.writerDone
	h.audit.write(AuditEvent{Event: "term_close", User: user, Owner: auditOwner, IP: ip, Machine: name, Session: session, Stream: s.id})
	h.log.Printf("hub: terminal %s closed", s.id)
}

type errString string

func (e errString) Error() string { return string(e) }
