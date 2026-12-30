package hub

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"ccfleet/internal/proto"

	"golang.org/x/crypto/bcrypt"
)

// decodeJSON enforces Content-Type: application/json and decodes a small
// body into v; it writes the error response itself.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if !isJSON(r) {
		writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return false
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return false
	}
	return true
}

// handlePassword changes the logged-in user's password. All other logins of
// the user end; the current one is kept.
func (h *Hub) handlePassword(w http.ResponseWriter, r *http.Request) {
	ip := h.clientIP(r)
	login := authOf(r)
	var req proto.PasswordReq
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := ValidPassword(req.NewPassword); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Guessing the old password is rate limited like logins.
	if !h.limiter.begin(ip) {
		writeError(w, http.StatusTooManyRequests, "too many concurrent attempts")
		return
	}
	defer h.limiter.end(ip)
	if h.limiter.locked(ip) {
		writeError(w, http.StatusTooManyRequests, "too many failed attempts, try again later")
		return
	}
	u, ok := h.config().User(login.user)
	if !ok || u.PasswordHash == "" || bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(req.OldPassword)) != nil {
		h.limiter.fail(ip)
		h.audit.write(AuditEvent{Event: "password_change", User: login.user, IP: ip, OK: boolp(false), Error: "wrong old password"})
		sleepCtx(r.Context(), h.opts.LoginFailDelay)
		writeError(w, http.StatusForbidden, "wrong old password")
		return
	}
	newHash, err := HashPassword(req.NewPassword)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	h.writeMu.Lock()
	cfg, stamp, err := h.store.Update(func(c *Config) error { return c.setHash(login.user, newHash, u.PasswordHash) })
	if err == nil {
		h.applyConfig(cfg, stamp, &login.key, newHash)
	}
	h.writeMu.Unlock()
	switch {
	case err == nil:
	case errors.Is(err, errPasswordChanged), errors.Is(err, ErrNotFound):
		// Changed or deleted concurrently: this login is (about to be) invalid.
		writeError(w, http.StatusConflict, "password was changed concurrently")
		return
	default:
		h.log.Printf("hub: save config: %v", err)
		writeError(w, http.StatusInternalServerError, "could not save configuration")
		return
	}
	h.audit.write(AuditEvent{Event: "password_change", User: login.user, IP: ip, OK: boolp(true)})
	h.log.Printf("hub: user %q changed their password from %s", login.user, ip)
	w.WriteHeader(http.StatusNoContent)
}

// handleAgentAdd registers a machine for the logged-in user and returns its
// token (only this once).
func (h *Hub) handleAgentAdd(w http.ResponseWriter, r *http.Request) {
	ip := h.clientIP(r)
	user := authOf(r).user
	var req proto.AgentAddReq
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := ValidMachine(req.Name); err != nil {
		writeError(w, http.StatusBadRequest, "invalid machine name")
		return
	}
	h.writeMu.Lock()
	tok, cfg, stamp, err := h.store.addAgent(user, req.Name)
	if err == nil {
		h.applyConfig(cfg, stamp, nil, "")
	}
	h.writeMu.Unlock()
	ev := AuditEvent{Event: "agent_add", User: user, IP: ip, Machine: req.Name, OK: boolp(err == nil)}
	switch {
	case err == nil:
	case errors.Is(err, ErrExists):
		ev.Error = "exists"
		h.audit.write(ev)
		writeError(w, http.StatusConflict, "machine already exists")
		return
	case errors.Is(err, ErrNotFound): // user deleted meanwhile
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	default:
		h.log.Printf("hub: save config: %v", err)
		writeError(w, http.StatusInternalServerError, "could not save configuration")
		return
	}
	h.audit.write(ev)
	h.log.Printf("hub: user %q added machine %q from %s", user, req.Name, ip)
	writeJSON(w, http.StatusOK, proto.AgentAddResp{Name: req.Name, Token: tok})
}

// handleAgentRevoke removes one of the logged-in user's machines and
// disconnects it. Other users' machines are "not found".
func (h *Hub) handleAgentRevoke(w http.ResponseWriter, r *http.Request) {
	ip := h.clientIP(r)
	user := authOf(r).user
	name := r.PathValue("name")
	h.writeMu.Lock()
	cfg, stamp, err := h.store.revokeAgent(user, name)
	if err == nil {
		h.applyConfig(cfg, stamp, nil, "")
	}
	h.writeMu.Unlock()
	switch {
	case err == nil:
	case errors.Is(err, ErrNotFound):
		h.audit.write(AuditEvent{Event: "agent_revoke", User: user, IP: ip, Machine: name, OK: boolp(false), Error: "unknown machine"})
		writeError(w, http.StatusNotFound, "unknown machine")
		return
	default:
		h.log.Printf("hub: save config: %v", err)
		writeError(w, http.StatusInternalServerError, "could not save configuration")
		return
	}
	h.audit.write(AuditEvent{Event: "agent_revoke", User: user, IP: ip, Machine: name, OK: boolp(true)})
	h.log.Printf("hub: user %q revoked machine %q from %s", user, name, ip)
	w.WriteHeader(http.StatusNoContent)
}

// handleDist serves a regular file from Options.DistDir at /dl/<file>,
// without authentication. Only files directly in the directory are served;
// hidden names, path separators and symlinks leading outside are refused.
func (h *Hub) handleDist(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	root := h.opts.DistDir
	if root == "" || name == "" || name == "." || name == ".." || strings.HasPrefix(name, ".") ||
		strings.ContainsAny(name, "/\\\x00") || filepath.Base(name) != name {
		http.NotFound(w, r)
		return
	}
	absRoot, err := filepath.Abs(root)
	if err == nil {
		absRoot, err = filepath.EvalSymlinks(absRoot)
	}
	if err != nil {
		http.NotFound(w, r)
		return
	}
	real, err := filepath.EvalSymlinks(filepath.Join(absRoot, name))
	if err != nil || filepath.Dir(real) != absRoot || strings.HasPrefix(filepath.Base(real), ".") {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(real)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	ct := "application/octet-stream"
	switch strings.ToLower(filepath.Ext(name)) {
	case ".sh":
		// charset=utf-8 so PowerShell's Invoke-WebRequest (and curl|sh) decode
		// the script's UTF-8 (Chinese) bytes correctly instead of mangling them.
		ct = "text/x-shellscript; charset=utf-8"
	case ".ps1":
		// Without an explicit charset, Windows PowerShell 5.1's Invoke-WebRequest
		// decodes the body with a non-UTF-8 fallback and turns the script's
		// Chinese messages into "??????"; text/plain; charset=utf-8 fixes `iwr|iex`.
		ct = "text/plain; charset=utf-8"
	case ".txt", ".sha256":
		ct = "text/plain; charset=utf-8"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, name, fi.ModTime(), f)
}
