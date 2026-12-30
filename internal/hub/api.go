package hub

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"

	"ccfleet/internal/proto"
)

const maxCallBody = 1 << 20

func (h *Hub) handleMachines(w http.ResponseWriter, r *http.Request) {
	user := authOf(r).user
	// Admins may list every user's machines with ?all=1 (owner included).
	if r.URL.Query().Get("all") == "1" && h.isAdmin(user) {
		writeJSON(w, http.StatusOK, h.AllMachines())
		return
	}
	writeJSON(w, http.StatusOK, h.Machines(user))
}

// targetOwner resolves the owner whose machine a request targets. With no owner
// query param (or owner == caller) it is the caller. A different owner is
// allowed only for admins; otherwise ok is false and the caller must treat the
// machine as non-existent (identical to an unknown machine), so a normal user
// cannot probe whether another user's machine exists.
func (h *Hub) targetOwner(r *http.Request, user string) (owner string, ok bool) {
	o := r.URL.Query().Get("owner")
	if o == "" || o == user {
		return user, true
	}
	if h.isAdmin(user) {
		return o, true
	}
	return "", false
}

func (h *Hub) handleCall(w http.ResponseWriter, r *http.Request) {
	ip := h.clientIP(r)
	user := authOf(r).user
	name := r.PathValue("name")
	if !isJSON(r) {
		writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	var req proto.CallReq
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxCallBody))
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if !proto.UserMethods[req.Method] {
		h.audit.write(AuditEvent{Event: "call", User: user, IP: ip, Machine: name, Method: req.Method, OK: boolp(false), Error: "method not allowed"})
		writeError(w, http.StatusBadRequest, "method not allowed")
		return
	}
	params := bytes.TrimSpace(req.Params)
	if len(params) == 0 || bytes.Equal(params, []byte("null")) {
		params = []byte("{}")
	}
	if params[0] != '{' {
		writeError(w, http.StatusBadRequest, "params must be a JSON object")
		return
	}
	owner, allowed := h.targetOwner(r, user)
	ev := AuditEvent{Event: "call", User: user, IP: ip, Machine: name, Method: req.Method, Params: json.RawMessage(params)}
	if owner != user {
		ev.Owner = owner
	}
	if !allowed {
		// A non-admin naming another owner: audited, same response as unknown.
		ev.Owner = r.URL.Query().Get("owner")
		ev.OK, ev.Error = boolp(false), "unknown machine"
		h.audit.write(ev)
		writeError(w, http.StatusNotFound, "unknown machine")
		return
	}
	exists, conn := h.lookupMachine(owner, name)
	if !exists {
		// Also covers other users' machines: audited, same public response.
		ev.OK, ev.Error = boolp(false), "unknown machine"
		h.audit.write(ev)
		writeError(w, http.StatusNotFound, "unknown machine")
		return
	}
	if conn == nil {
		ev.OK, ev.Error = boolp(false), "machine offline"
		h.audit.write(ev)
		writeError(w, http.StatusConflict, "machine offline")
		return
	}
	resp, err := conn.call(r.Context(), req.Method, params)
	if err != nil {
		ev.OK, ev.Error = boolp(false), err.Error()
		h.audit.write(ev)
		switch {
		case errors.Is(err, errCallTimeout):
			writeError(w, http.StatusGatewayTimeout, err.Error())
		case errors.Is(err, errAgentGone):
			writeError(w, http.StatusConflict, "machine offline")
		default:
			writeError(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	ev.OK = boolp(resp.OK)
	ev.Error = resp.Error
	h.audit.write(ev)
	if resp.OK {
		h.recordCallInput(owner, name, req.Method, params, resp.Data)
	}
	out := proto.CallResp{OK: resp.OK, Error: resp.Error, Data: resp.Data}
	if !out.OK && out.Error == "" {
		out.Error = "agent reported failure"
	}
	writeJSON(w, http.StatusOK, out)
}

// handleRespond answers a pending Claude/Codex approval prompt with a single
// key, so a Web Push notification action (or a one-tap button) can approve or
// reject without the user attaching a terminal. approve -> Enter (accept the
// highlighted default option, fail-safe: a non-Yes default just cancels),
// reject -> Escape. Auth, owner resolution and the 404-for-unknown behaviour
// mirror handleCall; a non-admin naming another owner gets the unknown-machine
// response. The user always initiates the key, so nothing is auto-answered.
func (h *Hub) handleRespond(w http.ResponseWriter, r *http.Request) {
	ip := h.clientIP(r)
	user := authOf(r).user
	name := r.PathValue("name")
	if !isJSON(r) {
		writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	var req struct {
		Session string `json:"session"`
		Action  string `json:"action"`
		User    string `json:"user"` // account the notification was for, if any
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxCallBody))
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.Session == "" {
		writeError(w, http.StatusBadRequest, "session required")
		return
	}
	if req.User != "" && req.User != user {
		h.audit.write(AuditEvent{Event: "respond", User: user, IP: ip, Machine: name, Method: req.Action, OK: boolp(false), Error: accountChangedMsg})
		writeError(w, http.StatusConflict, accountChangedMsg)
		return
	}
	var keys []string
	switch req.Action {
	case "approve":
		keys = []string{"Enter"}
	case "reject":
		keys = []string{"Escape"}
	default:
		writeError(w, http.StatusBadRequest, "action must be approve or reject")
		return
	}
	owner, allowed := h.targetOwner(r, user)
	ev := AuditEvent{Event: "respond", User: user, IP: ip, Machine: name, Method: req.Action}
	if owner != user {
		ev.Owner = owner
	}
	if !allowed {
		ev.Owner = r.URL.Query().Get("owner")
		ev.OK, ev.Error = boolp(false), "unknown machine"
		h.audit.write(ev)
		writeError(w, http.StatusNotFound, "unknown machine")
		return
	}
	exists, conn := h.lookupMachine(owner, name)
	if !exists {
		ev.OK, ev.Error = boolp(false), "unknown machine"
		h.audit.write(ev)
		writeError(w, http.StatusNotFound, "unknown machine")
		return
	}
	if conn == nil {
		ev.OK, ev.Error = boolp(false), "machine offline"
		h.audit.write(ev)
		writeError(w, http.StatusConflict, "machine offline")
		return
	}
	// Only answer while a prompt is actually open, so a stale notification tap
	// can't inject a bare Enter/Escape into a shell or a different prompt.
	if !h.pendingApproval(owner, name, req.Session) {
		ev.OK, ev.Error = boolp(false), "no pending approval"
		h.audit.write(ev)
		writeError(w, http.StatusConflict, "no pending approval")
		return
	}
	params, _ := json.Marshal(proto.SendParams{Session: req.Session, Keys: keys})
	resp, err := conn.call(r.Context(), proto.MethodSessionSend, params)
	if err != nil {
		ev.OK, ev.Error = boolp(false), err.Error()
		h.audit.write(ev)
		switch {
		case errors.Is(err, errCallTimeout):
			writeError(w, http.StatusGatewayTimeout, err.Error())
		case errors.Is(err, errAgentGone):
			writeError(w, http.StatusConflict, "machine offline")
		default:
			writeError(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	ev.OK, ev.Error = boolp(resp.OK), resp.Error
	h.audit.write(ev)
	// Record the answer keystroke in the session cast so the replay shows the
	// approval being answered (session.send via /respond carries no Text, so
	// recordCallInput would see nothing).
	if resp.OK {
		key := "\r"
		if req.Action == "reject" {
			key = "\x1b"
		}
		h.rec.recordInput(owner, name, req.Session, []byte(key))
	}
	out := proto.CallResp{OK: resp.OK, Error: resp.Error, Data: resp.Data}
	if !out.OK && out.Error == "" {
		out.Error = "agent reported failure"
	}
	writeJSON(w, http.StatusOK, out)
}

// recordCallInput supplements a successful session.send / session.create as a
// dir:"i" recording event, so web-initiated input appears in the cast.
func (h *Hub) recordCallInput(owner, machine, method string, params, data json.RawMessage) {
	switch method {
	case proto.MethodSessionSend:
		var p proto.SendParams
		if json.Unmarshal(params, &p) == nil && p.Session != "" {
			text := p.Text
			if p.Enter {
				text += "\r"
			}
			if text != "" {
				h.rec.recordInput(owner, machine, p.Session, []byte(text))
			}
		}
	case proto.MethodSessionCreate:
		var p proto.CreateParams
		var s proto.Session
		if json.Unmarshal(params, &p) == nil && p.Command != "" &&
			json.Unmarshal(data, &s) == nil && s.ID != "" {
			h.rec.recordInput(owner, machine, s.ID, []byte(p.Command+"\r"))
		}
	}
}
