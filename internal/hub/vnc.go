package hub

// Browser remote desktop: /ws/vnc bridges a browser noVNC client to a loopback
// VNC server on an agent machine. It mirrors handleTermWS (same termStream byte
// pump, same login tracking and owner rules) but carries RFB bytes instead of a
// terminal: no input recording, no readonly, no resize. The agent side is
// vnc.open (internal/agent/vnc.go); the wire reuses term_in/term_out/term_exit.

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"ccfleet/internal/proto"

	"github.com/gorilla/websocket"
)

func (h *Hub) handleVncWS(w http.ResponseWriter, r *http.Request) {
	ip := h.clientIP(r)
	login := authOf(r)
	user := login.user
	if !sameOrigin(r, true) {
		writeError(w, http.StatusForbidden, "cross-origin request rejected")
		return
	}
	q := r.URL.Query()
	name := q.Get("machine")
	if name == "" {
		writeError(w, http.StatusBadRequest, "machine is required")
		return
	}
	port := parseVncPort(q.Get("port"))
	owner, allowed := h.targetOwner(r, user)
	auditOwner := ""
	if owner != user {
		auditOwner = owner
	}
	exists, conn := false, (*agentConn)(nil)
	if allowed {
		exists, conn = h.lookupMachine(owner, name)
	} else {
		auditOwner = q.Get("owner")
	}
	if !exists || conn == nil {
		reason := "unknown machine"
		if exists {
			reason = "machine offline"
		}
		h.audit.write(AuditEvent{Event: "vnc_open", User: user, Owner: auditOwner, IP: ip, Machine: name,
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
		// RFB framebuffer updates arrive in far burstier chunks than terminal
		// text, so a busy desktop on a slow link needs more headroom before the
		// slow-browser overflow drop (termStream.output) tears the stream down.
		out:        make(chan []byte, vncOutBuffer),
		writerDone: make(chan struct{}),
	}
	go s.writer(h.opts.PingInterval)

	untrack, ok := h.sessions.track(login.key, s)
	if !ok {
		h.audit.write(AuditEvent{Event: "vnc_open", User: user, Owner: auditOwner, IP: ip, Machine: name, Stream: s.id,
			OK: boolp(false), Error: loggedOutMsg})
		s.finish(loggedOutMsg)
		<-s.writerDone
		return
	}
	defer untrack()
	loginKey := login.key

	ev := AuditEvent{Event: "vnc_open", User: user, Owner: auditOwner, IP: ip, Machine: name, Stream: s.id,
		Detail: "port=" + strconv.Itoa(port)}
	if err := conn.addStream(s); err != nil {
		ev.OK, ev.Error = boolp(false), err.Error()
		h.audit.write(ev)
		s.finish(err.Error())
		<-s.writerDone
		return
	}
	params, _ := json.Marshal(proto.VncOpenParams{Stream: s.id, Port: port})
	resp, err := conn.call(context.Background(), proto.MethodVncOpen, params)
	if err == nil && !resp.OK {
		err = errString(resp.Error)
		if resp.Error == "" {
			err = errString("vnc.open failed")
		}
	}
	if err != nil {
		conn.removeStream(s.id)
		if err == errCallTimeout {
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
	h.log.Printf("hub: vnc %s opened by %s: %s port %d from %s", s.id, user, name, port, ip)

	// Browser -> agent (RFB client bytes). No recording, no readonly, no resize.
	readTimeout := h.opts.ReadTimeout + h.opts.PingInterval
	extend := func() { _ = ws.SetReadDeadline(time.Now().Add(readTimeout)) }
	extend()
	ws.SetPongHandler(func(string) error { extend(); return nil })
	for {
		typ, data, rerr := ws.ReadMessage()
		if rerr != nil {
			break
		}
		extend()
		if _, ok := h.sessions.validateKey(loginKey); !ok {
			s.finish(loggedOutMsg)
			break
		}
		if typ != websocket.BinaryMessage || len(data) == 0 {
			continue
		}
		var werr error
		for len(data) > 0 && werr == nil {
			n := min(len(data), termInChunk)
			werr = conn.send(&proto.Msg{Type: proto.TypeTermIn, Stream: s.id, Bytes: data[:n]})
			data = data[n:]
		}
		if werr != nil {
			break
		}
	}

	if conn.removeStream(s.id) && !s.agentEnded.Load() {
		_ = conn.send(&proto.Msg{Type: proto.TypeTermClose, Stream: s.id})
	}
	s.finish("")
	<-s.writerDone
	h.audit.write(AuditEvent{Event: "vnc_close", User: user, Owner: auditOwner, IP: ip, Machine: name, Stream: s.id})
	h.log.Printf("hub: vnc %s closed", s.id)
}

// parseVncPort bounds the optional port to a valid value, defaulting to 5900.
func parseVncPort(s string) int {
	if s == "" {
		return 5900
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 {
		return 5900
	}
	return n
}
