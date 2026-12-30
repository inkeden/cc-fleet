package hub

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"sync"
	"time"

	"ccfleet/internal/proto"

	"github.com/gorilla/websocket"
)

const maxActivityBatch = 500

// mutate serialises a config change with reloads, then re-reads and applies the
// saved config so this running hub immediately enforces it (disconnecting
// revoked agents, ending disabled/deleted users' logins, etc.).
func (h *Hub) mutate(fn func() error) error {
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	if err := fn(); err != nil {
		return err
	}
	cfg, err := h.store.Load()
	if err != nil {
		return err
	}
	h.applyConfig(cfg, stampOf(h.store.ConfigPath()), nil, "")
	return nil
}

// ---- query parsing ----

func atoiDefault(s string, def int) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	return def
}

func atoi64(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

func parseLogFilter(r *http.Request) logFilter {
	q := r.URL.Query()
	return logFilter{
		user:    q.Get("user"),
		owner:   q.Get("owner"),
		event:   q.Get("event"),
		machine: q.Get("machine"),
		method:  q.Get("method"),
		q:       q.Get("q"),
		since:   atoi64(q.Get("since")),
		until:   atoi64(q.Get("until")),
		limit:   atoiDefault(q.Get("limit"), 0),
		before:  atoi64(q.Get("before")),
	}
}

// ---- user activity (user-facing) ----

func (h *Hub) handleActivity(w http.ResponseWriter, r *http.Request) {
	user := authOf(r).user
	ip := h.clientIP(r)
	var req proto.ActivityReq
	if !isJSON(r) {
		writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	for i, e := range req.Events {
		if i >= maxActivityBatch {
			break
		}
		if e.Route == "" {
			continue
		}
		if err := h.db.insertActivity(user, ip, e); err != nil {
			h.log.Printf("hub: activity insert: %v", err)
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- admin: users ----

func (h *Hub) handleAdminUsers(w http.ResponseWriter, r *http.Request) {
	cfg := h.config()
	stats := h.userStats()
	last, err := h.db.lastLogins()
	if err != nil {
		h.log.Printf("hub: last logins: %v", err)
		last = map[string]int64{}
	}
	out := make([]proto.AdminUserView, 0, len(cfg.Users))
	for _, u := range cfg.Users {
		s := stats[u.Name]
		role := u.Role
		if role == "" {
			role = proto.RoleUser
		}
		out = append(out, proto.AdminUserView{
			Name: u.Name, Role: role, Disabled: u.Disabled, Created: u.Created,
			LastLogin: last[u.Name], Machines: s.machines, OnlineAgents: s.online, LiveSessions: s.sessions,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	writeJSON(w, http.StatusOK, out)
}

func (h *Hub) handleAdminUserCreate(w http.ResponseWriter, r *http.Request) {
	admin := authOf(r).user
	ip := h.clientIP(r)
	var req proto.AdminUserReq
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := ValidUser(req.Name); err != nil {
		writeError(w, http.StatusBadRequest, "invalid user name")
		return
	}
	role := req.Role
	if role == "" {
		role = proto.RoleUser
	}
	if role != proto.RoleAdmin && role != proto.RoleUser {
		writeError(w, http.StatusBadRequest, "invalid role")
		return
	}
	password := req.NewPassword
	if req.Random {
		pw, err := RandomPassword()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
		password = pw
	}
	if err := ValidPassword(password); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	err := h.mutate(func() error { return h.store.AddUserRole(req.Name, password, role) })
	switch {
	case err == nil:
	case errors.Is(err, ErrExists):
		h.audit.write(AuditEvent{Event: "admin_user_create", User: admin, IP: ip, Detail: "user=" + req.Name, OK: boolp(false), Error: "exists"})
		writeError(w, http.StatusConflict, "user already exists")
		return
	case errors.Is(err, ErrInvalid):
		writeError(w, http.StatusBadRequest, err.Error())
		return
	default:
		h.log.Printf("hub: admin create user: %v", err)
		writeError(w, http.StatusInternalServerError, "could not save configuration")
		return
	}
	h.audit.write(AuditEvent{Event: "admin_user_create", User: admin, IP: ip, Detail: "user=" + req.Name + " role=" + role, OK: boolp(true)})
	out := proto.AdminUserCreated{Name: req.Name}
	if req.Random {
		out.Password = password
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Hub) handleAdminUserUpdate(w http.ResponseWriter, r *http.Request) {
	admin := authOf(r).user
	ip := h.clientIP(r)
	name := r.PathValue("name")
	var req proto.AdminUserReq
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Role != "" && req.Role != proto.RoleAdmin && req.Role != proto.RoleUser {
		writeError(w, http.StatusBadRequest, "invalid role")
		return
	}
	newHash := ""
	password := ""
	if req.Random {
		pw, err := RandomPassword()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
		password = pw
	} else if req.NewPassword != "" {
		password = req.NewPassword
	}
	if password != "" {
		if err := ValidPassword(password); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		hash, err := HashPassword(password)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
		newHash = hash
	}
	err := h.mutate(func() error {
		_, e := h.store.AdminUpdateUser(name, req.Role, req.Disabled, newHash)
		return e
	})
	switch {
	case err == nil:
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, "unknown user")
		return
	case errors.Is(err, ErrLastAdmin):
		h.audit.write(AuditEvent{Event: "admin_user_update", User: admin, IP: ip, Detail: "user=" + name, OK: boolp(false), Error: "last admin"})
		writeError(w, http.StatusConflict, ErrLastAdmin.Error())
		return
	case errors.Is(err, ErrInvalid):
		writeError(w, http.StatusBadRequest, err.Error())
		return
	default:
		h.log.Printf("hub: admin update user: %v", err)
		writeError(w, http.StatusInternalServerError, "could not save configuration")
		return
	}
	h.audit.write(AuditEvent{Event: "admin_user_update", User: admin, IP: ip, Detail: "user=" + name, OK: boolp(true)})
	out := proto.AdminUserCreated{Name: name}
	if req.Random {
		out.Password = password
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Hub) handleAdminUserDelete(w http.ResponseWriter, r *http.Request) {
	admin := authOf(r).user
	ip := h.clientIP(r)
	name := r.PathValue("name")
	var n int
	err := h.mutate(func() error {
		var e error
		n, e = h.store.DelUser(name)
		return e
	})
	switch {
	case err == nil:
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, "unknown user")
		return
	case errors.Is(err, ErrLastAdmin):
		h.audit.write(AuditEvent{Event: "admin_user_delete", User: admin, IP: ip, Detail: "user=" + name, OK: boolp(false), Error: "last admin"})
		writeError(w, http.StatusConflict, ErrLastAdmin.Error())
		return
	default:
		h.log.Printf("hub: admin delete user: %v", err)
		writeError(w, http.StatusInternalServerError, "could not save configuration")
		return
	}
	h.audit.write(AuditEvent{Event: "admin_user_delete", User: admin, IP: ip, Detail: "user=" + name + " machines=" + strconv.Itoa(n), OK: boolp(true)})
	w.WriteHeader(http.StatusNoContent)
}

// ---- admin: machines ----

func (h *Hub) handleAdminMachines(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, h.AllMachines())
}

func (h *Hub) handleAdminMachineAdd(w http.ResponseWriter, r *http.Request) {
	admin := authOf(r).user
	ip := h.clientIP(r)
	var req struct {
		Owner string `json:"owner"`
		Name  string `json:"name"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := ValidMachine(req.Name); err != nil {
		writeError(w, http.StatusBadRequest, "invalid machine name")
		return
	}
	var tok string
	err := h.mutate(func() error {
		var e error
		tok, e = h.store.AddAgent(req.Owner, req.Name)
		return e
	})
	switch {
	case err == nil:
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, "unknown user")
		return
	case errors.Is(err, ErrExists):
		writeError(w, http.StatusConflict, "machine already exists")
		return
	case errors.Is(err, ErrInvalid):
		writeError(w, http.StatusBadRequest, err.Error())
		return
	default:
		h.log.Printf("hub: admin add machine: %v", err)
		writeError(w, http.StatusInternalServerError, "could not save configuration")
		return
	}
	h.audit.write(AuditEvent{Event: "admin_machine_add", User: admin, Owner: req.Owner, IP: ip, Machine: req.Name, OK: boolp(true)})
	writeJSON(w, http.StatusOK, proto.AgentAddResp{Name: req.Name, Token: tok})
}

func (h *Hub) handleAdminMachineRevoke(w http.ResponseWriter, r *http.Request) {
	admin := authOf(r).user
	ip := h.clientIP(r)
	owner := r.PathValue("owner")
	name := r.PathValue("name")
	err := h.mutate(func() error { return h.store.RevokeAgent(owner, name) })
	switch {
	case err == nil:
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, "unknown machine")
		return
	default:
		h.log.Printf("hub: admin revoke machine: %v", err)
		writeError(w, http.StatusInternalServerError, "could not save configuration")
		return
	}
	h.audit.write(AuditEvent{Event: "admin_machine_revoke", User: admin, Owner: owner, IP: ip, Machine: name, OK: boolp(true)})
	w.WriteHeader(http.StatusNoContent)
}

// handleAdminMachineRecord enables or disables recording for one machine and
// pushes the change to the live agent at once.
func (h *Hub) handleAdminMachineRecord(w http.ResponseWriter, r *http.Request) {
	admin := authOf(r).user
	ip := h.clientIP(r)
	owner := r.PathValue("owner")
	name := r.PathValue("name")
	var req proto.RecordReq
	if !decodeJSON(w, r, &req) {
		return
	}
	err := h.mutate(func() error { return h.store.SetAgentRecord(owner, name, req.Enabled) })
	switch {
	case err == nil:
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, "unknown machine")
		return
	default:
		h.log.Printf("hub: admin set machine record: %v", err)
		writeError(w, http.StatusInternalServerError, "could not save configuration")
		return
	}
	h.applyMachineRecording(owner, name)
	ev := "admin_machine_record_off"
	if req.Enabled {
		ev = "admin_machine_record_on"
	}
	h.audit.write(AuditEvent{Event: ev, User: admin, Owner: owner, IP: ip, Machine: name, OK: boolp(true)})
	w.WriteHeader(http.StatusNoContent)
}

// ---- admin: audit / activity ----

func (h *Hub) handleAdminAudit(w http.ResponseWriter, r *http.Request) {
	rows, err := h.db.queryAudit(parseLogFilter(r))
	if err != nil {
		h.log.Printf("hub: query audit: %v", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, rows)
}

func (h *Hub) handleAdminActivity(w http.ResponseWriter, r *http.Request) {
	rows, err := h.db.queryActivity(parseLogFilter(r))
	if err != nil {
		h.log.Printf("hub: query activity: %v", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, rows)
}

// ---- admin: recordings ----

func (h *Hub) handleAdminRecordings(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rows, err := h.db.queryRecordings(recFilter{
		owner:   q.Get("owner"),
		machine: q.Get("machine"),
		session: q.Get("session"),
		since:   atoi64(q.Get("since")),
		until:   atoi64(q.Get("until")),
		limit:   atoiDefault(q.Get("limit"), 0),
	})
	if err != nil {
		h.log.Printf("hub: query recordings: %v", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, rows)
}

// recHit is one full-text search hit inside a recording segment.
type recHit struct {
	T      int64   `json:"t"`      // unix milliseconds
	Offset float64 `json:"offset"` // seconds from the segment start
}

func (h *Hub) handleAdminRecordingCast(w http.ResponseWriter, r *http.Request) {
	id := atoi64(r.PathValue("id"))
	rv, path, ok, err := h.db.getRecording(id)
	if err != nil {
		h.log.Printf("hub: get recording: %v", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "unknown recording")
		return
	}
	// ?q= returns the matching time points instead of the cast.
	if query := r.URL.Query().Get("q"); query != "" {
		ts, err := h.db.searchRecording(id, query)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid search query")
			return
		}
		hits := make([]recHit, 0, len(ts))
		for _, t := range ts {
			hits = append(hits, recHit{T: t, Offset: float64(t)/1000 - float64(rv.Start)})
		}
		writeJSON(w, http.StatusOK, hits)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		writeError(w, http.StatusNotFound, "recording unavailable")
		return
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "corrupt recording")
		return
	}
	defer gz.Close()
	w.Header().Set("Content-Type", "application/x-asciicast; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.Copy(w, gz)
}

func (h *Hub) handleAdminStorage(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, h.storageInfo())
}

// ---- admin: live spectate ----

func (h *Hub) handleWatchWS(w http.ResponseWriter, r *http.Request) {
	ip := h.clientIP(r)
	login := authOf(r)
	admin := login.user
	if !sameOrigin(r, true) {
		writeError(w, http.StatusForbidden, "cross-origin request rejected")
		return
	}
	q := r.URL.Query()
	owner, machine, session := q.Get("owner"), q.Get("machine"), q.Get("session")
	if owner == "" {
		owner = admin
	}
	if machine == "" || session == "" {
		writeError(w, http.StatusBadRequest, "owner, machine and session are required")
		return
	}
	_, known := h.config().agent(owner, machine)

	ws, err := termUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	if !known {
		exitFrame(ws, "unknown machine")
		return
	}
	// Spectating ends with the login, like a terminal.
	ls := &watchLogin{done: make(chan struct{})}
	untrack, ok := h.sessions.track(login.key, ls)
	if !ok {
		exitFrame(ws, loggedOutMsg)
		return
	}
	defer untrack()
	h.audit.write(AuditEvent{Event: "watch_open", User: admin, Owner: owner, IP: ip, Machine: machine, Session: session, OK: boolp(true)})
	h.log.Printf("hub: admin %s watching %s/%s/%s from %s", admin, owner, machine, session, ip)

	sub, unsub := h.rec.subscribe(recKey{owner, machine, session})
	defer unsub()

	// Reader: drop anything the browser sends (watch is read-only) and detect
	// disconnect so we can stop.
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		ws.SetReadLimit(1 << 10)
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
		}
	}()

	ping := time.NewTicker(h.opts.PingInterval)
	defer ping.Stop()
	for {
		select {
		case <-ls.done:
			exitFrame(ws, loggedOutMsg)
			goto done
		default:
		}
		select {
		case <-ls.done:
			exitFrame(ws, loggedOutMsg)
			goto done
		case b := <-sub.ch:
			_ = ws.SetWriteDeadline(time.Now().Add(browserWriteTimeout))
			if err := ws.WriteMessage(websocket.BinaryMessage, b); err != nil {
				goto done
			}
		case <-ping.C:
			if err := ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(browserWriteTimeout)); err != nil {
				goto done
			}
		case <-sub.done: // session ended (machine offline)
			exitFrame(ws, "")
			goto done
		case <-closed: // browser left
			goto done
		case <-h.ctx.Done():
			exitFrame(ws, "")
			goto done
		}
	}
done:
	h.audit.write(AuditEvent{Event: "watch_close", User: admin, Owner: owner, IP: ip, Machine: machine, Session: session})
}

// watchLogin ends a spectator when its login ends.
type watchLogin struct {
	done chan struct{}
	once sync.Once
}

func (w *watchLogin) finish(string) { w.once.Do(func() { close(w.done) }) }

// exitFrame sends the spectate/terminal exit control frame and a close.
func exitFrame(ws *websocket.Conn, reason string) {
	ctl, _ := json.Marshal(proto.BrowserCtl{Type: "exit", Error: reason})
	_ = ws.SetWriteDeadline(time.Now().Add(browserWriteTimeout))
	_ = ws.WriteMessage(websocket.TextMessage, ctl)
	_ = ws.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
}
