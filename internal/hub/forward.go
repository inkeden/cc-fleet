package hub

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"ccfleet/internal/proto"
)

const (
	fwdDefaultTTL = time.Hour
	fwdMaxTTL     = 24 * time.Hour
	maxFwdBody    = 10 << 20 // 10 MiB request-body cap (matches the agent-side response cap)
)

// forward is one in-memory port-forward preview. The table lives only in hub
// memory, so a restart drops every forward (the "temporary" contract).
type forward struct {
	Token   string
	Owner   string
	Machine string
	Port    int
	Created time.Time
	Expires time.Time

	tokenHash string // the machine registration it was made for
	creator   string // who made it (an administrator may do so for Owner)
}

// pruneForwards drops forwards whose machine was revoked or registered anew,
// whose owner is gone or disabled, or whose creator may no longer use that
// machine.
func (h *Hub) pruneForwards(cfg *Config) {
	h.fwdMu.Lock()
	defer h.fwdMu.Unlock()
	for tok, f := range h.forwards {
		if !f.valid(cfg) {
			delete(h.forwards, tok)
		}
	}
}

func (f *forward) valid(cfg *Config) bool {
	a, ok := cfg.agent(f.Owner, f.Machine)
	if !ok || a.TokenHash != f.tokenHash {
		return false
	}
	if o, ok := cfg.User(f.Owner); !ok || o.Disabled {
		return false
	}
	c, ok := cfg.User(f.creator)
	return ok && !c.Disabled && (f.creator == f.Owner || c.IsAdmin())
}

// newForwardToken returns a 256-bit URL-safe random token (unguessable).
func newForwardToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func (h *Hub) addForward(f *forward) {
	h.fwdMu.Lock()
	defer h.fwdMu.Unlock()
	if h.forwards == nil {
		h.forwards = map[string]*forward{}
	}
	h.forwards[f.Token] = f
}

// lookupForward returns a live (unexpired) forward, deleting it if it expired.
func (h *Hub) lookupForward(token string) (*forward, bool) {
	cfg := h.config()
	h.fwdMu.Lock()
	defer h.fwdMu.Unlock()
	f, ok := h.forwards[token]
	if !ok {
		return nil, false
	}
	if time.Now().After(f.Expires) || !f.valid(cfg) {
		delete(h.forwards, token)
		return nil, false
	}
	return f, true
}

// listForwards returns live forwards: the caller's own, or (all) every one.
// Expired entries are swept while iterating.
func (h *Hub) listForwards(owner string, all bool) []*forward {
	h.fwdMu.Lock()
	defer h.fwdMu.Unlock()
	now := time.Now()
	out := []*forward{}
	for tok, f := range h.forwards {
		if now.After(f.Expires) {
			delete(h.forwards, tok)
			continue
		}
		if all || f.Owner == owner {
			out = append(out, f)
		}
	}
	return out
}

// gcForwards drops expired entries; called from the hub's gc loop.
func (h *Hub) gcForwards() {
	h.fwdMu.Lock()
	defer h.fwdMu.Unlock()
	now := time.Now()
	for tok, f := range h.forwards {
		if now.After(f.Expires) {
			delete(h.forwards, tok)
		}
	}
}

func forwardView(f *forward, withOwner bool) proto.ForwardView {
	v := proto.ForwardView{
		Token:   f.Token,
		Machine: f.Machine,
		Port:    f.Port,
		URL:     "/fwd/" + f.Token + "/",
		Created: f.Created.UTC().Format(time.RFC3339),
		Expires: f.Expires.UTC().Format(time.RFC3339),
	}
	if withOwner {
		v.Owner = f.Owner
	}
	return v
}

// handleForwardCreate: POST /api/machines/{name}/forward {port, ttl_seconds?}.
func (h *Hub) handleForwardCreate(w http.ResponseWriter, r *http.Request) {
	ip := h.clientIP(r)
	user := authOf(r).user
	name := r.PathValue("name")
	if !isJSON(r) {
		writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	var req struct {
		Port       int `json:"port"`
		TTLSeconds int `json:"ttl_seconds"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.Port < 1 || req.Port > 65535 {
		writeError(w, http.StatusBadRequest, "port must be 1..65535")
		return
	}
	ttl := fwdDefaultTTL
	if req.TTLSeconds > 0 {
		ttl = time.Duration(req.TTLSeconds) * time.Second
		if ttl > fwdMaxTTL {
			ttl = fwdMaxTTL
		}
	}
	owner, allowed := h.targetOwner(r, user)
	ev := AuditEvent{Event: "forward_open", User: user, IP: ip, Machine: name, Detail: "port=" + strconv.Itoa(req.Port)}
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
	token, err := newForwardToken()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not create token")
		return
	}
	now := time.Now()
	f := &forward{Token: token, Owner: owner, Machine: name, Port: req.Port, Created: now, Expires: now.Add(ttl),
		tokenHash: conn.tokenHash, creator: user}
	h.addForward(f)
	ev.OK = boolp(true)
	h.audit.write(ev)
	writeJSON(w, http.StatusOK, forwardView(f, owner != user))
}

// handleForwards: GET /api/forwards (admin all=1 lists everyone's).
func (h *Hub) handleForwards(w http.ResponseWriter, r *http.Request) {
	user := authOf(r).user
	all := r.URL.Query().Get("all") == "1" && h.isAdmin(user)
	list := h.listForwards(user, all)
	sort.Slice(list, func(i, j int) bool {
		if list[i].Created.Equal(list[j].Created) {
			return list[i].Token < list[j].Token
		}
		return list[i].Created.Before(list[j].Created)
	})
	out := make([]proto.ForwardView, 0, len(list))
	for _, f := range list {
		out = append(out, forwardView(f, all))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleForwardDelete: DELETE /api/forwards/{token} (owner or admin only).
func (h *Hub) handleForwardDelete(w http.ResponseWriter, r *http.Request) {
	ip := h.clientIP(r)
	user := authOf(r).user
	token := r.PathValue("token")

	h.fwdMu.Lock()
	f, ok := h.forwards[token]
	allowed := ok && (f.Owner == user || h.isAdmin(user))
	if allowed {
		delete(h.forwards, token)
	}
	h.fwdMu.Unlock()

	if !allowed {
		// Unknown token, or another owner's token (hidden from non-admins).
		writeError(w, http.StatusNotFound, "unknown forward")
		return
	}
	ev := AuditEvent{Event: "forward_close", User: user, IP: ip, Machine: f.Machine, Detail: "port=" + strconv.Itoa(f.Port)}
	if f.Owner != user {
		ev.Owner = f.Owner
	}
	h.audit.write(ev)
	w.WriteHeader(http.StatusNoContent)
}

// fwdSandbox isolates previewed pages from the hub. They are served from the
// hub's own address, so without it a page of one user's machine could use the
// hub with the login of whoever opens it. Omitting allow-same-origin gives the
// page an origin of its own: no hub cookies, storage or API.
const fwdSandbox = "sandbox allow-scripts allow-forms allow-popups allow-modals allow-downloads"

// fwdDropHeaders are backend response headers that would act on the hub's
// whole origin rather than on the previewed page.
var fwdDropHeaders = map[string]bool{
	"Service-Worker-Allowed":               true,
	"Clear-Site-Data":                      true,
	"Strict-Transport-Security":            true,
	"Alt-Svc":                              true,
	"Nel":                                  true,
	"Report-To":                            true,
	"Reporting-Endpoints":                  true,
	"Set-Cookie":                           true, // re-added by fwdCookies
	"Cache-Control":                        true, // always no-store
	"Access-Control-Allow-Origin":          true, // set by fwdHeaders
	"Access-Control-Allow-Credentials":     true,
	"Access-Control-Allow-Private-Network": true,
}

// fwdHeaders sets the headers every /fwd/ response carries.
func fwdHeaders(hd http.Header) {
	hd.Add("Content-Security-Policy", fwdSandbox)
	hd.Set("Cache-Control", "no-store")
	// The sandboxed page's own requests count as cross-origin. The token in
	// the URL is the credential, and cookies are never allowed along.
	hd.Set("Access-Control-Allow-Origin", "*")
}

// fwdCookies confines a backend's cookies to its forward, so they neither
// reach another preview nor replace the hub's login cookie.
func fwdCookies(backend http.Header, prefix string) []*http.Cookie {
	var out []*http.Cookie
	for _, c := range (&http.Response{Header: backend}).Cookies() {
		if c.Name == CookieName {
			continue
		}
		c.Domain = ""
		c.Path = prefix
		out = append(out, c)
	}
	return out
}

// hopByHopHeaders are stripped from a forwarded response: they describe the
// agent->hub hop, not the hub->browser one.
var hopByHopHeaders = map[string]bool{
	"Connection":        true,
	"Proxy-Connection":  true,
	"Keep-Alive":        true,
	"Transfer-Encoding": true,
	"Te":                true,
	"Trailer":           true,
	"Upgrade":           true,
	"Content-Length":    true, // Go recomputes it from the body we write
	"Content-Encoding":  true, // body is already decoded by the agent's client
}

// handleFwd: ANY /fwd/{token}/{path...}. PUBLIC (no login): the token is the
// only credential. It proxies one buffered HTTP request through the agent.
func (h *Hub) handleFwd(w http.ResponseWriter, r *http.Request) {
	ip := h.clientIP(r)
	token := r.PathValue("token")
	fwdHeaders(w.Header())
	if r.Header.Get("Service-Worker") != "" {
		// A worker from here would control the hub's pages too.
		writeError(w, http.StatusForbidden, "service workers are not available in previews")
		return
	}
	f, ok := h.lookupForward(token)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
		// CORS preflight of the sandboxed page's own request; the backend was
		// written to be same-origin and would not answer it.
		hd := w.Header()
		hd.Set("Access-Control-Allow-Methods", "GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS")
		hd.Set("Access-Control-Allow-Headers", r.Header.Get("Access-Control-Request-Headers"))
		w.WriteHeader(http.StatusNoContent)
		return
	}
	ev := AuditEvent{Event: "forward_request", Owner: f.Owner, IP: ip, Machine: f.Machine, Method: r.Method}

	exists, conn := h.lookupMachine(f.Owner, f.Machine)
	// Build the proxied path from the {path...} remainder plus the raw query.
	reqPath := "/" + r.PathValue("path")
	if r.URL.RawQuery != "" {
		reqPath += "?" + r.URL.RawQuery
	}
	// Log only a short token prefix: the full 256-bit token is the sole
	// credential for this public endpoint, so it must not land in the audit log.
	tokenHint := token
	if len(tokenHint) > 8 {
		tokenHint = tokenHint[:8] + "…"
	}
	ev.Detail = "token=" + tokenHint + " path=" + reqPath

	if !exists || conn == nil {
		ev.OK, ev.Error = boolp(false), "machine offline"
		h.audit.write(ev)
		writeError(w, http.StatusBadGateway, "machine offline")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxFwdBody))
	if err != nil {
		ev.OK, ev.Error = boolp(false), "request body too large"
		h.audit.write(ev)
		writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	// Strip the hub's own session cookie so the forwarded (arbitrary, local)
	// backend and its logs never see a replayable hub credential.
	stripHubCookie(r.Header)
	params, _ := json.Marshal(proto.FwdHTTPParams{
		Port:   f.Port,
		Method: r.Method,
		Path:   reqPath,
		Header: r.Header,
		Body:   body,
	})
	resp, err := conn.call(r.Context(), proto.MethodFwdHTTP, params)
	if err != nil {
		ev.OK, ev.Error = boolp(false), err.Error()
		h.audit.write(ev)
		switch {
		case errors.Is(err, errCallTimeout):
			writeError(w, http.StatusGatewayTimeout, "forward timed out")
		case errors.Is(err, errAgentGone):
			writeError(w, http.StatusBadGateway, "machine offline")
		default:
			writeError(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	if !resp.OK {
		ev.OK, ev.Error = boolp(false), resp.Error
		h.audit.write(ev)
		writeError(w, http.StatusBadGateway, "forward failed")
		return
	}
	var res proto.FwdHTTPResult
	if err := json.Unmarshal(resp.Data, &res); err != nil {
		ev.OK, ev.Error = boolp(false), "invalid forward response"
		h.audit.write(ev)
		writeError(w, http.StatusBadGateway, "invalid forward response")
		return
	}
	ev.OK = boolp(true)
	h.audit.write(ev)

	hdr := w.Header()
	for k, vs := range res.Header {
		if ck := http.CanonicalHeaderKey(k); hopByHopHeaders[ck] || fwdDropHeaders[ck] {
			continue
		}
		for _, v := range vs {
			hdr.Add(k, v)
		}
	}
	backend := http.Header{}
	for k, vs := range res.Header {
		if http.CanonicalHeaderKey(k) == "Set-Cookie" {
			backend["Set-Cookie"] = append(backend["Set-Cookie"], vs...)
		}
	}
	for _, c := range fwdCookies(backend, "/fwd/"+token+"/") {
		http.SetCookie(w, c)
	}
	status := res.Status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	_, _ = w.Write(res.Body)
}

// stripHubCookie removes the hub's own session cookie from a request header,
// keeping any other cookies. Used before forwarding a public /fwd request so
// the proxied backend cannot capture and replay the user's hub session.
func stripHubCookie(h http.Header) {
	if h.Get("Cookie") == "" {
		return
	}
	cookies := (&http.Request{Header: h}).Cookies()
	h.Del("Cookie")
	var kept []string
	for _, c := range cookies {
		if c.Name == CookieName {
			continue
		}
		kept = append(kept, c.Name+"="+c.Value)
	}
	if len(kept) > 0 {
		h.Set("Cookie", strings.Join(kept, "; "))
	}
}
