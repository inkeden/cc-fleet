package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"ccfleet/internal/proto"

	"github.com/gorilla/websocket"
)

// handleTailWS relays a file.tail byte stream from an agent to the browser.
// It mirrors handleTermWS but is one-directional: the hub sends file.tail to
// the agent, forwards each stream_data frame to the browser as a binary WS
// frame, and sends stream_close to the agent when the browser disconnects.
func (h *Hub) handleTailWS(w http.ResponseWriter, r *http.Request) {
	ip := h.clientIP(r)
	login := authOf(r)
	user := login.user
	if !sameOrigin(r, true) {
		writeError(w, http.StatusForbidden, "cross-origin request rejected")
		return
	}
	q := r.URL.Query()
	name, path := q.Get("machine"), q.Get("path")
	if name == "" || path == "" {
		writeError(w, http.StatusBadRequest, "machine and path are required")
		return
	}
	lines := atoiDefault(q.Get("lines"), 0) // 0 lets the agent use its default (200)
	if lines < 0 {
		lines = 0
	}
	follow := q.Get("follow") == "1" || q.Get("follow") == "true"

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
		// Browsers cannot read a failed WebSocket handshake status, so complete
		// the upgrade and report the reason as an exit frame. A non-admin naming
		// another owner looks exactly like an unknown machine.
		reason := "unknown machine"
		if exists {
			reason = "machine offline"
		}
		h.audit.write(AuditEvent{Event: "tail_open", User: user, Owner: auditOwner, IP: ip, Machine: name,
			Detail: "path=" + path, OK: boolp(false), Error: reason})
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
		out:        make(chan []byte, streamOutBuffer),
		writerDone: make(chan struct{}),
	}
	go s.writer(h.opts.PingInterval)

	// Tie the stream to the login so logout / password change / expiry closes it.
	untrack, ok := h.sessions.track(login.key, s)
	if !ok {
		h.audit.write(AuditEvent{Event: "tail_open", User: user, Owner: auditOwner, IP: ip, Machine: name, Stream: s.id,
			Detail: "path=" + path, OK: boolp(false), Error: loggedOutMsg})
		s.finish(loggedOutMsg)
		<-s.writerDone
		return
	}
	defer untrack()
	loginKey := login.key

	ev := AuditEvent{Event: "tail_open", User: user, Owner: auditOwner, IP: ip, Machine: name, Stream: s.id,
		Detail: "path=" + path}
	if err := conn.addStream(s); err != nil {
		ev.OK, ev.Error = boolp(false), err.Error()
		h.audit.write(ev)
		s.finish(err.Error())
		<-s.writerDone
		return
	}
	params, _ := json.Marshal(proto.FileTailParams{Path: path, Stream: s.id, Lines: lines, Follow: follow})
	resp, err := conn.call(context.Background(), proto.MethodFileTail, params)
	if err == nil && !resp.OK {
		err = errString(resp.Error)
		if resp.Error == "" {
			err = errString("file.tail failed")
		}
	}
	if err != nil {
		conn.removeStream(s.id)
		if err == errCallTimeout {
			// The agent may still start it later; make sure it is torn down.
			_ = conn.send(&proto.Msg{Type: proto.TypeStreamClose, Stream: s.id})
		}
		ev.OK, ev.Error = boolp(false), err.Error()
		h.audit.write(ev)
		s.finish(err.Error())
		<-s.writerDone
		return
	}
	ev.OK = boolp(true)
	h.audit.write(ev)
	h.log.Printf("hub: tail %s opened by %s: %s/%s %q from %s", s.id, user, owner, name, path, ip)

	// The browser sends nothing but pongs (and eventually a close); any read
	// error ends the stream. An expired login also ends it.
	readTimeout := h.opts.ReadTimeout + h.opts.PingInterval
	extend := func() { _ = ws.SetReadDeadline(time.Now().Add(readTimeout)) }
	extend()
	ws.SetPongHandler(func(string) error { extend(); return nil })
	for {
		if _, _, err := ws.ReadMessage(); err != nil {
			break
		}
		extend()
		if _, ok := h.sessions.validateKey(loginKey); !ok {
			s.finish(loggedOutMsg)
			break
		}
	}

	// Browser gone (or stream finished by agent / writer): tell the agent to
	// stop streaming unless it already ended the stream itself.
	if conn.removeStream(s.id) && !s.agentEnded.Load() {
		_ = conn.send(&proto.Msg{Type: proto.TypeStreamClose, Stream: s.id})
	}
	s.finish("")
	<-s.writerDone
	h.audit.write(AuditEvent{Event: "tail_close", User: user, Owner: auditOwner, IP: ip, Machine: name, Stream: s.id})
	h.log.Printf("hub: tail %s closed", s.id)
}
