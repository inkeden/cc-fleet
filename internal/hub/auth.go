package hub

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"ccfleet/internal/proto"

	"golang.org/x/crypto/bcrypt"
)

// CookieName is the login session cookie.
const CookieName = "ccf_session"

// loginFailMsg is the single error for every failed login, so that the
// response does not reveal whether the user exists.
const loginFailMsg = "invalid username or password"

// ---- login sessions ----

type loginSession struct {
	user     string
	pwHash   string // the user's password hash when the login was made
	created  time.Time
	lastUsed time.Time
	streams  map[loginStream]struct{} // open terminals, desktops, tails and spectators
}

// loggedOutMsg is the exit reason sent to terminals whose login ended
// (logout, password change, user deleted, expiry).
const loggedOutMsg = "logged out"

// loginStream is a live connection that must end when its login ends.
type loginStream interface{ finish(reason string) }

type sessionStore struct {
	mu     sync.Mutex
	idle   time.Duration
	maxAge time.Duration
	m      map[[32]byte]*loginSession // keyed by SHA-256 of the cookie value
}

func newSessionStore(idle, maxAge time.Duration) *sessionStore {
	return &sessionStore{idle: idle, maxAge: maxAge, m: map[[32]byte]*loginSession{}}
}

func sessionKey(tok string) [32]byte { return sha256.Sum256([]byte(tok)) }

func (s *sessionStore) create(user, pwHash string) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	tok := base64.RawURLEncoding.EncodeToString(b)
	now := time.Now()
	s.mu.Lock()
	s.m[sessionKey(tok)] = &loginSession{user: user, pwHash: pwHash, created: now, lastUsed: now}
	s.mu.Unlock()
	return tok, nil
}

func (s *sessionStore) expired(ls *loginSession, now time.Time) bool {
	return now.Sub(ls.lastUsed) > s.idle || now.Sub(ls.created) > s.maxAge
}

// dropLocked deletes session k and returns its open terminals.
func (s *sessionStore) dropLocked(k [32]byte, out []loginStream) []loginStream {
	if ls := s.m[k]; ls != nil {
		for st := range ls.streams {
			out = append(out, st)
		}
		delete(s.m, k)
	}
	return out
}

// endStreams terminates terminals of ended logins. Must be called without
// s.mu held.
func endStreams(list []loginStream) {
	for _, st := range list {
		st.finish(loggedOutMsg)
	}
}

// validateKey checks login k, refreshes its idle timer and returns its user.
func (s *sessionStore) validateKey(k [32]byte) (string, bool) {
	now := time.Now()
	s.mu.Lock()
	ls := s.m[k]
	if ls == nil {
		s.mu.Unlock()
		return "", false
	}
	if s.expired(ls, now) {
		ended := s.dropLocked(k, nil)
		s.mu.Unlock()
		endStreams(ended)
		return "", false
	}
	ls.lastUsed = now
	user := ls.user
	s.mu.Unlock()
	return user, true
}

// track ties terminal st to login k so that it is closed when the login
// ends. It fails if the login is no longer valid. The returned func
// unregisters st.
func (s *sessionStore) track(k [32]byte, st loginStream) (untrack func(), ok bool) {
	if _, ok := s.validateKey(k); !ok {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ls := s.m[k]
	if ls == nil { // removed between validateKey and now
		return nil, false
	}
	if ls.streams == nil {
		ls.streams = map[loginStream]struct{}{}
	}
	ls.streams[st] = struct{}{}
	return func() {
		s.mu.Lock()
		delete(ls.streams, st)
		s.mu.Unlock()
	}, true
}

func (s *sessionStore) removeKey(k [32]byte) {
	s.mu.Lock()
	ended := s.dropLocked(k, nil)
	s.mu.Unlock()
	endStreams(ended)
}

// prune drops every login whose user no longer exists in cfg, whose password
// hash changed or who is in demoted (no longer an administrator, but may still
// have other users' sessions open), closing their terminals. If keep is non-nil, that
// login first adopts keepHash (a password change made by that login itself).
// It returns the users that lost at least one login.
func (s *sessionStore) prune(cfg *Config, demoted map[string]bool, keep *[32]byte, keepHash string) []string {
	s.mu.Lock()
	if keep != nil {
		if ls := s.m[*keep]; ls != nil {
			ls.pwHash = keepHash
		}
	}
	var ended []loginStream
	hit := map[string]bool{}
	for k, ls := range s.m {
		u, ok := cfg.User(ls.user)
		if ok && !demoted[ls.user] && !u.Disabled && u.PasswordHash != "" && u.PasswordHash == ls.pwHash {
			continue
		}
		hit[ls.user] = true
		ended = s.dropLocked(k, ended)
	}
	s.mu.Unlock()
	endStreams(ended)
	users := make([]string, 0, len(hit))
	for u := range hit {
		users = append(users, u)
	}
	sort.Strings(users)
	return users
}

func (s *sessionStore) gc() {
	now := time.Now()
	s.mu.Lock()
	var ended []loginStream
	for k, ls := range s.m {
		if s.expired(ls, now) {
			ended = s.dropLocked(k, ended)
		}
	}
	s.mu.Unlock()
	endStreams(ended)
}

// ---- login rate limiting ----

type ipFails struct {
	windowStart time.Time
	fails       int
	lockedUntil time.Time
}

type loginLimiter struct {
	mu      sync.Mutex
	max     int
	window  time.Duration
	lockout time.Duration
	m       map[string]*ipFails
	busy    map[string]int // in-flight login attempts per IP
}

// maxInflightPerIP bounds concurrent login attempts per IP so that parallel
// guesses cannot outrun the failure counter.
const maxInflightPerIP = 2

// begin reserves an in-flight slot; false means too many concurrent attempts.
func (l *loginLimiter) begin(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.busy[ip] >= maxInflightPerIP {
		return false
	}
	l.busy[ip]++
	return true
}

func (l *loginLimiter) end(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.busy[ip] <= 1 {
		delete(l.busy, ip)
	} else {
		l.busy[ip]--
	}
}

func newLoginLimiter(max int, window, lockout time.Duration) *loginLimiter {
	return &loginLimiter{max: max, window: window, lockout: lockout, m: map[string]*ipFails{}, busy: map[string]int{}}
}

func (l *loginLimiter) locked(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.m[ip]
	return f != nil && time.Now().Before(f.lockedUntil)
}

// fail records a failure; returns true if the IP is now locked.
func (l *loginLimiter) fail(ip string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.m[ip]
	if f == nil || now.Sub(f.windowStart) > l.window {
		f = &ipFails{windowStart: now}
		l.m[ip] = f
	}
	f.fails++
	if f.fails >= l.max {
		f.lockedUntil = now.Add(l.lockout)
		f.fails = 0
		f.windowStart = now
		return true
	}
	return false
}

func (l *loginLimiter) success(ip string) {
	l.mu.Lock()
	delete(l.m, ip)
	l.mu.Unlock()
}

func (l *loginLimiter) gc() {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	for ip, f := range l.m {
		if now.After(f.lockedUntil) && now.Sub(f.windowStart) > l.window {
			delete(l.m, ip)
		}
	}
}

// ---- helpers ----

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// ParseTrustedProxies parses --trusted-proxy values: CIDRs or bare IPs,
// each value possibly a comma-separated list.
func ParseTrustedProxies(vals []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, v := range vals {
		for _, f := range strings.Split(v, ",") {
			f = strings.TrimSpace(f)
			if f == "" {
				continue
			}
			if strings.Contains(f, "/") {
				p, err := netip.ParsePrefix(f)
				if err != nil {
					return nil, fmt.Errorf("invalid trusted proxy %q: %w", f, err)
				}
				if p.Addr().Is4In6() {
					p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
					if p.Bits() < 0 {
						return nil, fmt.Errorf("invalid trusted proxy %q", f)
					}
				}
				out = append(out, p.Masked())
				continue
			}
			a, err := netip.ParseAddr(f)
			if err != nil {
				return nil, fmt.Errorf("invalid trusted proxy %q: %w", f, err)
			}
			a = a.Unmap()
			out = append(out, netip.PrefixFrom(a, a.BitLen()))
		}
	}
	return out, nil
}

func (h *Hub) trustedProxy(a netip.Addr) bool {
	a = a.Unmap()
	for _, p := range h.opts.TrustedProxies {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// peerHost is the TCP peer address without port.
func peerHost(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// viaTrustedProxy reports whether the TCP peer is a configured trusted proxy.
func (h *Hub) viaTrustedProxy(r *http.Request) bool {
	if len(h.opts.TrustedProxies) == 0 {
		return false
	}
	a, err := netip.ParseAddr(peerHost(r))
	return err == nil && h.trustedProxy(a)
}

// parseForwardedAddr parses one X-Forwarded-For element ("ip", "ip:port",
// "[ipv6]:port").
func parseForwardedAddr(s string) (netip.Addr, bool) {
	s = strings.TrimSpace(s)
	if a, err := netip.ParseAddr(strings.Trim(s, "[]")); err == nil {
		return a.Unmap(), true
	}
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return ap.Addr().Unmap(), true
	}
	return netip.Addr{}, false
}

// clientIP is the address used for rate limiting and the audit log: the TCP
// peer, unless the peer is a trusted proxy (Options.TrustedProxies); then it
// is the rightmost X-Forwarded-For entry that is not itself a trusted proxy.
// Forwarding headers from other peers are client-controlled and ignored.
func (h *Hub) clientIP(r *http.Request) string {
	host := peerHost(r)
	if !h.viaTrustedProxy(r) {
		return host
	}
	var parts []string
	for _, v := range r.Header.Values("X-Forwarded-For") {
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				parts = append(parts, p)
			}
		}
	}
	var last netip.Addr
	for i := len(parts) - 1; i >= 0; i-- {
		a, ok := parseForwardedAddr(parts[i])
		if !ok {
			break // malformed chain: fall back to what we know
		}
		if !h.trustedProxy(a) {
			return a.String()
		}
		last = a
	}
	if last.IsValid() {
		return last.String() // every hop is a trusted proxy
	}
	return host
}

// isHTTPS reports whether the browser reached us over HTTPS. X-Forwarded-Proto
// is only honoured from a trusted proxy (the value appended last wins).
func (h *Hub) isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if !h.viaTrustedProxy(r) {
		return false
	}
	vals := r.Header.Values("X-Forwarded-Proto")
	if len(vals) == 0 {
		return false
	}
	parts := strings.Split(vals[len(vals)-1], ",")
	return strings.EqualFold(strings.TrimSpace(parts[len(parts)-1]), "https")
}

func isJSON(r *http.Request) bool {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && mt == "application/json"
}

// sameOrigin reports whether the Origin header's host equals the request Host.
// If required is false, a missing Origin is accepted.
func sameOrigin(r *http.Request, required bool) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return !required
	}
	u, err := url.Parse(o)
	if err != nil || u.Host == "" {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

// authInfo identifies the login of an authenticated request.
type authInfo struct {
	user string
	key  [32]byte // session key (SHA-256 of the cookie)
}

type authCtxKey struct{}

// authOf returns the login of a request that passed requireAuth.
func authOf(r *http.Request) authInfo {
	a, _ := r.Context().Value(authCtxKey{}).(authInfo)
	return a
}

// authenticate validates the session cookie.
func (h *Hub) authenticate(r *http.Request) (authInfo, bool) {
	c, err := r.Cookie(CookieName)
	if err != nil || c.Value == "" {
		return authInfo{}, false
	}
	k := sessionKey(c.Value)
	user, ok := h.sessions.validateKey(k)
	if !ok {
		return authInfo{}, false
	}
	return authInfo{user: user, key: k}, true
}

// requireAuth rejects requests without a valid session cookie (401), and
// cross-origin state-changing requests (403). The login is available to
// handlers through authOf.
func (h *Hub) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a, ok := h.authenticate(r)
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !sameOrigin(r, false) {
			writeError(w, http.StatusForbidden, "cross-origin request rejected")
			return
		}
		// The page names the account it was loaded for. If another account has
		// logged in since (another tab of the same browser), what the user sees
		// and types belongs to the previous one: refuse, and the page reloads.
		if as := pageUser(r); as != "" && as != a.user {
			writeError(w, http.StatusConflict, accountChangedMsg)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), authCtxKey{}, a)))
	})
}

// accountChangedMsg tells a page that its browser is now logged in as somebody
// else (web/static/js/api.js matches it).
const accountChangedMsg = "account changed"

// pageUser is the account the calling page was loaded for: a header on API
// calls, a query parameter on WebSockets (which cannot set headers).
func pageUser(r *http.Request) string {
	if v := r.Header.Get("X-Ccf-User"); v != "" {
		return v
	}
	if strings.HasPrefix(r.URL.Path, "/ws/") {
		return r.URL.Query().Get("as")
	}
	return ""
}

// securityHeaders adds baseline security response headers.
func (h *Hub) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "no-referrer")
		hd.Set("X-Frame-Options", "DENY")
		hd.Set("Cross-Origin-Opener-Policy", "same-origin")
		hd.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		// connect-src lists the explicit ws/wss origin for older Safari, which
		// does not treat 'self' as covering WebSocket URLs.
		connect := "'self'"
		if host := r.Host; host != "" && !strings.ContainsAny(host, " ;,'\"") {
			if h.isHTTPS(r) {
				connect += " wss://" + host
			} else {
				connect += " ws://" + host + " wss://" + host
			}
		}
		hd.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; "+
			"img-src 'self' data: blob:; font-src 'self' data:; connect-src "+connect+"; "+
			"worker-src 'self'; manifest-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		if h.isHTTPS(r) {
			hd.Set("Strict-Transport-Security", "max-age=31536000")
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			hd.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

// ---- handlers ----

func (h *Hub) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := h.clientIP(r)
	if !sameOrigin(r, false) {
		writeError(w, http.StatusForbidden, "cross-origin request rejected")
		return
	}
	if !isJSON(r) {
		writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	if !h.limiter.begin(ip) {
		writeError(w, http.StatusTooManyRequests, "too many concurrent login attempts")
		return
	}
	defer h.limiter.end(ip)
	if h.limiter.locked(ip) {
		h.audit.write(AuditEvent{Event: "login_locked", IP: ip})
		writeError(w, http.StatusTooManyRequests, "too many failed logins, try again later")
		return
	}
	var req proto.LoginReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad request")
		return
	}
	cfg := h.config()
	u, exists := cfg.User(req.Username)
	// Always run one bcrypt comparison so that unknown users, users without a
	// password and wrong passwords take the same time.
	hash := h.dummyHash
	if exists && u.PasswordHash != "" {
		hash = u.PasswordHash
	}
	// A disabled user fails exactly like a wrong password (same status, delay
	// and rate limiting), without revealing the account is disabled.
	ok := bcrypt.CompareHashAndPassword([]byte(hash), []byte(req.Password)) == nil && exists && u.PasswordHash != "" && !u.Disabled
	if len(cfg.Users) == 0 {
		h.log.Printf("hub: login refused: no users; run `cc-fleet-hub user add <name>` first")
	}
	if !ok {
		nowLocked := h.limiter.fail(ip)
		h.audit.write(AuditEvent{Event: "login_fail", User: truncate(req.Username, 64), IP: ip, OK: boolp(false)})
		if nowLocked {
			h.log.Printf("hub: too many failed logins from %s; locked for %s", ip, h.opts.LoginLockout)
		}
		sleepCtx(r.Context(), h.opts.LoginFailDelay)
		writeError(w, http.StatusUnauthorized, loginFailMsg)
		return
	}
	h.limiter.success(ip)
	tok, err := h.sessions.create(u.Name, u.PasswordHash)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	// A concurrent password change or user deletion may have been applied
	// (and its prune run) after the check above; re-check against the live
	// config so this login cannot outlive it.
	if cur, ok := h.config().User(u.Name); !ok || cur.PasswordHash != u.PasswordHash || cur.Disabled {
		h.sessions.removeKey(sessionKey(tok))
		writeError(w, http.StatusUnauthorized, loginFailMsg)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    tok,
		Path:     "/",
		MaxAge:   int(h.opts.SessionMaxAge / time.Second),
		HttpOnly: true,
		Secure:   h.isHTTPS(r),
		SameSite: http.SameSiteStrictMode,
	})
	h.audit.write(AuditEvent{Event: "login_ok", User: u.Name, IP: ip, OK: boolp(true)})
	w.WriteHeader(http.StatusNoContent)
}

func (h *Hub) handleLogout(w http.ResponseWriter, r *http.Request) {
	a := authOf(r)
	h.sessions.removeKey(a.key)
	// The next person at this browser must not get this user's notifications.
	if err := h.db.deletePushSubsOfLogin(a.user, loginID(a.key)); err != nil {
		h.log.Printf("hub: logout: drop push subscriptions: %v", err)
	}
	http.SetCookie(w, &http.Cookie{
		Name: CookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: h.isHTTPS(r), SameSite: http.SameSiteStrictMode,
	})
	h.audit.write(AuditEvent{Event: "logout", User: a.user, IP: h.clientIP(r)})
	w.WriteHeader(http.StatusNoContent)
}

func (h *Hub) handleMe(w http.ResponseWriter, r *http.Request) {
	user := authOf(r).user
	writeJSON(w, http.StatusOK, proto.MeResp{Username: user, Role: h.roleOf(user), HubURL: h.opts.PublicURL})
}

// requireAdmin wraps requireAuth and additionally requires that the login
// belongs to an enabled administrator. Non-admins (and disabled admins) get a
// 404 identical to an unknown route, so the admin surface is not discoverable.
func (h *Hub) requireAdmin(next http.Handler) http.Handler {
	return h.requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !h.isAdmin(authOf(r).user) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		next.ServeHTTP(w, r)
	}))
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}
