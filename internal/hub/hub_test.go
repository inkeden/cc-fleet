package hub

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"ccfleet/internal/proto"

	"github.com/gorilla/websocket"
	"golang.org/x/crypto/bcrypt"
)

const (
	testUser      = "alice"
	testPassword  = "correct-horse-battery"
	testUserB     = "bob"
	testPasswordB = "bobs-password-123"
	adminUser     = "root"
	adminPassword = "root-admin-password-1"
)

func TestMain(m *testing.M) {
	bcryptCost = bcrypt.MinCost
	os.Exit(m.Run())
}

type env struct {
	t      *testing.T
	h      *Hub
	srv    *httptest.Server
	store  *Store
	token  string // token of alice's machine "m1"
	tokenB string // token of bob's machine "m1"
}

func newEnv(t *testing.T, mod func(*Options)) *env {
	t.Helper()
	dir := t.TempDir()
	st, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddUser(testUser, testPassword); err != nil {
		t.Fatal(err)
	}
	if err := st.AddUser(testUserB, testPasswordB); err != nil {
		t.Fatal(err)
	}
	// A dedicated administrator so alice and bob stay ordinary (deletable)
	// users and the "at least one enabled admin" invariant is already met.
	if err := st.AddUserRole(adminUser, adminPassword, proto.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	tok, err := st.AddAgent(testUser, "m1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddAgent(testUser, "m2"); err != nil {
		t.Fatal(err)
	}
	tokB, err := st.AddAgent(testUserB, "m1")
	if err != nil {
		t.Fatal(err)
	}
	opts := Options{
		DataDir:        dir,
		CallTimeout:    300 * time.Millisecond,
		ReadTimeout:    2 * time.Second,
		PingInterval:   300 * time.Millisecond,
		ReloadInterval: 50 * time.Millisecond,
		HelloTimeout:   2 * time.Second,
		LoginFailDelay: 10 * time.Millisecond,
		Static:         fstest.MapFS{"index.html": {Data: []byte("<!doctype html><title>t</title>")}},
		Logger:         log.New(io.Discard, "", 0),

		// Tests subscribe a loopback httptest push service; skip the SSRF guard.
		PushAllowPrivateEndpoints: true,
	}
	if mod != nil {
		mod(&opts)
	}
	h, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h.Handler())
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
		h.Close()
	})
	return &env{t: t, h: h, srv: srv, store: st, token: tok, tokenB: tokB}
}

func (e *env) wsURL(path string) string {
	return "ws" + strings.TrimPrefix(e.srv.URL, "http") + path
}

func (e *env) client() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar}
}

func (e *env) post(c *http.Client, path, body string) *http.Response {
	e.t.Helper()
	req, _ := http.NewRequest("POST", e.srv.URL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp
}

func (e *env) get(c *http.Client, path string) *http.Response {
	e.t.Helper()
	resp, err := c.Get(e.srv.URL + path)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp
}

func loginBody(user, password string) string {
	b, _ := json.Marshal(proto.LoginReq{Username: user, Password: password})
	return string(b)
}

// login logs in as alice.
func (e *env) login() *http.Client {
	e.t.Helper()
	return e.loginAs(testUser, testPassword)
}

func (e *env) loginAs(user, password string) *http.Client {
	e.t.Helper()
	c := e.client()
	resp := e.post(c, "/api/login", loginBody(user, password))
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		e.t.Fatalf("login %s: status %d", user, resp.StatusCode)
	}
	return c
}

func (e *env) do(c *http.Client, method, path, body string, hdr map[string]string) *http.Response {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp
}

// waitStatus polls GET path until it returns want.
func (e *env) waitStatus(c *http.Client, path string, want int) {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if status(e.t, e.get(c, path)) == want {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("%s never returned %d", path, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (e *env) machines(c *http.Client) []proto.MachineView {
	e.t.Helper()
	resp := e.get(c, "/api/machines")
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		e.t.Fatalf("machines: status %d", resp.StatusCode)
	}
	var out []proto.MachineView
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		e.t.Fatal(err)
	}
	return out
}

func (e *env) waitOnline(c *http.Client, name string, want bool) proto.MachineView {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, m := range e.machines(c) {
			if m.Name == name && m.Online == want {
				return m
			}
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("machine %s never became online=%v", name, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func status(t *testing.T, resp *http.Response) int {
	t.Helper()
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

// ---- fake agent ----

type fakeAgent struct {
	t       *testing.T
	ws      *websocket.Conn
	wmu     sync.Mutex
	handler func(m proto.Msg) *proto.Msg // reply to req; nil = no reply
	frames  chan proto.Msg               // every non-req frame and term.open reqs
	closed  chan struct{}
}

func dialAgent(e *env, token string) (*websocket.Conn, *http.Response, error) {
	hdr := http.Header{}
	if token != "" {
		hdr.Set("Authorization", "Bearer "+token)
	}
	return websocket.DefaultDialer.Dial(e.wsURL("/ws/agent"), hdr)
}

func startAgent(e *env, token string, sessions []proto.Session, handler func(proto.Msg) *proto.Msg) *fakeAgent {
	e.t.Helper()
	return startAgentHost(e, token, "host-m1", sessions, handler)
}

func startAgentHost(e *env, token, hostname string, sessions []proto.Session, handler func(proto.Msg) *proto.Msg) *fakeAgent {
	e.t.Helper()
	ws, resp, err := dialAgent(e, token)
	if err != nil {
		code := 0
		if resp != nil {
			code = resp.StatusCode
		}
		e.t.Fatalf("agent dial: %v (status %d)", err, code)
	}
	a := &fakeAgent{t: e.t, ws: ws, handler: handler, frames: make(chan proto.Msg, 100),
		closed: make(chan struct{})}
	a.send(proto.Msg{Type: proto.TypeHello, Machine: &proto.Machine{Hostname: hostname, OS: "linux", Proto: proto.Version, Kinds: []string{"tmux"}}})
	a.send(proto.Msg{Type: proto.TypeSessions, Sessions: sessions})
	go a.readLoop()
	e.t.Cleanup(func() { ws.Close() })
	return a
}

func (a *fakeAgent) send(m proto.Msg) {
	a.wmu.Lock()
	defer a.wmu.Unlock()
	_ = a.ws.WriteJSON(m)
}

func (a *fakeAgent) readLoop() {
	defer close(a.closed)
	for {
		var m proto.Msg
		if err := a.ws.ReadJSON(&m); err != nil {
			return
		}
		if m.Type == proto.TypeReq && m.Method != proto.MethodTermOpen {
			if a.handler != nil {
				if r := a.handler(m); r != nil {
					r.Type, r.ID = proto.TypeResp, m.ID
					a.send(*r)
				}
			}
			continue
		}
		if m.Type == proto.TypeReq { // term.open
			a.send(proto.Msg{Type: proto.TypeResp, ID: m.ID, OK: true, Data: json.RawMessage(`{}`)})
		}
		a.frames <- m
	}
}

func (a *fakeAgent) next(typ string) proto.Msg {
	a.t.Helper()
	timeout := time.After(3 * time.Second)
	for {
		select {
		case m := <-a.frames:
			if m.Type == typ {
				return m
			}
		case <-timeout:
			a.t.Fatalf("agent: no %s frame", typ)
		}
	}
}

func (a *fakeAgent) waitClosed(d time.Duration) bool {
	select {
	case <-a.closed:
		return true
	case <-time.After(d):
		return false
	}
}

// ---- tests ----

func TestUnauthorized(t *testing.T) {
	e := newEnv(t, nil)
	c := e.client()
	for _, p := range []string{"/api/me", "/api/machines", "/ws/term?machine=m1&session=tmux:a"} {
		resp := e.get(c, p)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 401 || !strings.Contains(string(body), `"unauthorized"`) {
			t.Errorf("%s: status %d body %s", p, resp.StatusCode, body)
		}
	}
	if s := status(t, e.post(c, "/api/machines/m1/call", `{"method":"session.kill","params":{}}`)); s != 401 {
		t.Errorf("call: status %d", s)
	}
	// A forged cookie is rejected too.
	u, _ := url.Parse(e.srv.URL)
	c.Jar.SetCookies(u, []*http.Cookie{{Name: CookieName, Value: "forged"}})
	if s := status(t, e.get(c, "/api/me")); s != 401 {
		t.Errorf("forged cookie: status %d", s)
	}
}

func TestLogin(t *testing.T) {
	// The test client connects from 127.0.0.1, configured as a trusted proxy
	// so that its X-Forwarded-Proto is honoured (see TestForwardedHeadersIgnoredByDefault).
	trusted, _ := ParseTrustedProxies([]string{"127.0.0.1/32,::1/128"})
	e := newEnv(t, func(o *Options) { o.TrustedProxies = trusted })
	c := e.client()
	// Wrong password, unknown user, invalid name, empty body fields and the
	// other user's password all fail identically.
	var first string
	for i, body := range []string{
		loginBody(testUser, "wrong-password"),
		loginBody("nosuchuser", testPassword),
		loginBody("NOT A NAME", testPassword),
		loginBody(testUser, testPasswordB),
		loginBody("", ""),
	} {
		resp := e.post(c, "/api/login", body)
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		got := fmt.Sprint(resp.StatusCode, " ", string(raw), " ", resp.Header.Get("Set-Cookie"))
		if resp.StatusCode != 401 {
			t.Fatalf("bad login %s: %s", body, got)
		}
		if i == 0 {
			first = got
		} else if got != first {
			t.Fatalf("login failure responses differ:\n%s\n%s", first, got)
		}
	}
	req, _ := http.NewRequest("POST", e.srv.URL+"/api/login", strings.NewReader(loginBody(testUser, testPassword)))
	req.Header.Set("Content-Type", "text/plain")
	resp, _ := c.Do(req)
	if s := status(t, resp); s != 415 {
		t.Fatalf("text/plain login: %d", s)
	}
	// Cross-origin login rejected.
	req, _ = http.NewRequest("POST", e.srv.URL+"/api/login", strings.NewReader(loginBody(testUser, testPassword)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://evil.example")
	resp, _ = c.Do(req)
	if s := status(t, resp); s != 403 {
		t.Fatalf("cross-origin login: %d", s)
	}

	req, _ = http.NewRequest("POST", e.srv.URL+"/api/login", strings.NewReader(loginBody(testUser, testPassword)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-Proto", "https")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	status(t, resp)
	if resp.StatusCode != 204 {
		t.Fatalf("login: %d", resp.StatusCode)
	}
	var ck *http.Cookie
	for _, x := range resp.Cookies() {
		if x.Name == CookieName {
			ck = x
		}
	}
	if ck == nil || !ck.HttpOnly || !ck.Secure || ck.SameSite != http.SameSiteStrictMode || len(ck.Value) < 40 {
		t.Fatalf("bad cookie: %+v", ck)
	}

	c = e.login()
	resp = e.get(c, "/api/me")
	var me proto.MeResp
	_ = json.NewDecoder(resp.Body).Decode(&me)
	resp.Body.Close()
	if resp.StatusCode != 200 || me.Username != testUser {
		t.Fatalf("me after login: %d %+v", resp.StatusCode, me)
	}
	resp = e.get(e.loginAs(testUserB, testPasswordB), "/api/me")
	_ = json.NewDecoder(resp.Body).Decode(&me)
	resp.Body.Close()
	if me.Username != testUserB {
		t.Fatalf("me for bob: %+v", me)
	}
	if s := status(t, e.post(c, "/api/logout", ``)); s != 204 {
		t.Fatalf("logout: %d", s)
	}
	if s := status(t, e.get(c, "/api/me")); s != 401 {
		t.Fatalf("me after logout: %d", s)
	}

	data, _ := os.ReadFile(e.store.AuditPath())
	if !strings.Contains(string(data), `"login_fail"`) || !strings.Contains(string(data), `"event":"login_ok","user":"alice"`) {
		t.Fatalf("audit missing login events:\n%s", data)
	}
	if strings.Contains(string(data), testPassword) {
		t.Fatal("password leaked into audit log")
	}
}

func TestLoginNoUsers(t *testing.T) {
	e := newEnv(t, nil)
	if err := e.store.Save(&Config{}); err != nil {
		t.Fatal(err)
	}
	e.h.maybeReload()
	for _, body := range []string{loginBody(testUser, testPassword), `{"password":""}`} {
		if s := status(t, e.post(e.client(), "/api/login", body)); s != 401 {
			t.Fatalf("login without users: %d", s)
		}
	}
}

func TestLoginRateLimit(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.LoginMaxFails = 3 })
	c := e.client()
	for i := 0; i < 3; i++ {
		if s := status(t, e.post(c, "/api/login", loginBody(testUser, "nope"))); s != 401 {
			t.Fatalf("attempt %d: %d", i, s)
		}
	}
	if s := status(t, e.post(c, "/api/login", loginBody(testUser, testPassword))); s != 429 {
		t.Fatalf("locked login: %d", s)
	}
}

func TestAgentBadToken(t *testing.T) {
	e := newEnv(t, nil)
	for _, tok := range []string{"", "ccf_bogus", e.token + "x", strings.TrimPrefix(e.token, "ccf_")} {
		_, resp, err := dialAgent(e, tok)
		if err == nil {
			t.Fatalf("token %q accepted", tok)
		}
		if resp == nil || resp.StatusCode != 401 {
			t.Fatalf("token %q: want 401, got %v", tok, resp)
		}
	}
}

func TestMachinesAndCall(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()

	ms := e.machines(c)
	if len(ms) != 2 || ms[0].Name != "m1" || ms[1].Name != "m2" || ms[0].Online || ms[0].Sessions == nil {
		t.Fatalf("initial machines: %+v", ms)
	}
	resp := e.get(c, "/api/machines")
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(raw), `"sessions":[]`) {
		t.Fatalf("offline sessions not []: %s", raw)
	}

	sess := []proto.Session{{ID: "tmux:a", Kind: "tmux", Name: "a"}}
	startAgent(e, e.token, sess, func(m proto.Msg) *proto.Msg {
		var p map[string]any
		_ = json.Unmarshal(m.Params, &p)
		switch m.Method {
		case proto.MethodSessionSnapshot:
			if p["session"] == "tmux:bad" {
				return &proto.Msg{OK: false, Error: "no such session"}
			}
			if p["session"] == "tmux:slow" {
				return nil // never answer -> 504
			}
			d, _ := json.Marshal(proto.Snapshot{Session: p["session"].(string), Text: "hello world"})
			return &proto.Msg{OK: true, Data: d}
		}
		return &proto.Msg{OK: false, Error: "unexpected"}
	})
	m := e.waitOnline(c, "m1", true)
	if m.Machine == nil || m.Machine.Hostname != "host-m1" || m.LastSeen == 0 {
		t.Fatalf("machine info: %+v", m)
	}
	// sessions frame may race with the first poll
	deadline := time.Now().Add(2 * time.Second)
	for len(m.Sessions) != 1 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		m = e.waitOnline(c, "m1", true)
	}
	if len(m.Sessions) != 1 || m.Sessions[0].ID != "tmux:a" {
		t.Fatalf("sessions: %+v", m.Sessions)
	}

	call := func(machine, body string) (int, proto.CallResp) {
		resp := e.post(c, "/api/machines/"+machine+"/call", body)
		defer resp.Body.Close()
		var cr proto.CallResp
		_ = json.NewDecoder(resp.Body).Decode(&cr)
		return resp.StatusCode, cr
	}

	code, cr := call("m1", `{"method":"session.snapshot","params":{"session":"tmux:a"}}`)
	if code != 200 || !cr.OK || !strings.Contains(string(cr.Data), "hello world") {
		t.Fatalf("snapshot: %d %+v", code, cr)
	}
	code, cr = call("m1", `{"method":"session.snapshot","params":{"session":"tmux:bad"}}`)
	if code != 200 || cr.OK || cr.Error != "no such session" {
		t.Fatalf("agent error: %d %+v", code, cr)
	}
	if code, _ = call("m1", `{"method":"session.snapshot","params":{"session":"tmux:slow"}}`); code != 504 {
		t.Fatalf("timeout: %d", code)
	}
	if code, _ = call("m1", `{"method":"term.open","params":{}}`); code != 400 {
		t.Fatalf("term.open via call: %d", code)
	}
	if code, _ = call("m1", `{"method":"shell.exec","params":{}}`); code != 400 {
		t.Fatalf("unknown method: %d", code)
	}
	if code, _ = call("nope", `{"method":"session.kill","params":{"session":"tmux:a"}}`); code != 404 {
		t.Fatalf("unknown machine: %d", code)
	}
	if code, _ = call("m2", `{"method":"session.kill","params":{"session":"tmux:a"}}`); code != 409 {
		t.Fatalf("offline machine: %d", code)
	}
	req, _ := http.NewRequest("POST", e.srv.URL+"/api/machines/m1/call", strings.NewReader(`{"method":"session.kill","params":{}}`))
	req.Header.Set("Content-Type", "text/plain")
	resp, _ = c.Do(req)
	if s := status(t, resp); s != 415 {
		t.Fatalf("text/plain call: %d", s)
	}

	data, _ := os.ReadFile(e.store.AuditPath())
	if !bytes.Contains(data, []byte(`"event":"call","user":"alice"`)) || !bytes.Contains(data, []byte(`"tmux:bad"`)) ||
		!bytes.Contains(data, []byte(`"event":"agent_connect","user":"alice","owner":"alice"`)) {
		t.Fatalf("audit missing calls:\n%s", data)
	}
}

func dialTerm(e *env, c *http.Client, query string, origin string) (*websocket.Conn, *http.Response, error) {
	d := websocket.Dialer{Jar: c.Jar, HandshakeTimeout: 3 * time.Second}
	hdr := http.Header{}
	if origin != "" {
		hdr.Set("Origin", origin)
	}
	return d.Dial(e.wsURL("/ws/term?"+query), hdr)
}

func readExit(t *testing.T, ws *websocket.Conn) proto.BrowserCtl {
	t.Helper()
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		typ, data, err := ws.ReadMessage()
		if err != nil {
			t.Fatalf("read before exit frame: %v", err)
		}
		if typ == websocket.TextMessage {
			var ctl proto.BrowserCtl
			_ = json.Unmarshal(data, &ctl)
			if ctl.Type == "exit" {
				if _, _, err := ws.ReadMessage(); err == nil {
					t.Fatal("connection not closed after exit")
				}
				return ctl
			}
		}
	}
}

func TestRespond(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	sess := []proto.Session{
		{ID: "tmux:a", Kind: "tmux", Name: "a", Status: proto.StatusWaitingApproval},
		{ID: "tmux:b", Kind: "tmux", Name: "b", Status: proto.StatusRunning},
	}
	got := make(chan proto.SendParams, 4)
	startAgent(e, e.token, sess, func(m proto.Msg) *proto.Msg {
		if m.Method == proto.MethodSessionSend {
			var p proto.SendParams
			_ = json.Unmarshal(m.Params, &p)
			got <- p
			return &proto.Msg{OK: true}
		}
		return &proto.Msg{OK: false, Error: "unexpected"}
	})
	e.waitOnline(c, "m1", true)
	// Wait for the sessions frame (with status) to reach the hub.
	deadline := time.Now().Add(2 * time.Second)
	for !e.h.pendingApproval(testUser, "m1", "tmux:a") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}

	respond := func(machine, body string) int {
		resp := e.post(c, "/api/machines/"+machine+"/respond", body)
		resp.Body.Close()
		return resp.StatusCode
	}

	// approve -> Enter, reject -> Escape (the keys the user's tap maps to).
	if code := respond("m1", `{"session":"tmux:a","action":"approve"}`); code != 200 {
		t.Fatalf("approve status %d", code)
	}
	if p := <-got; p.Session != "tmux:a" || len(p.Keys) != 1 || p.Keys[0] != "Enter" {
		t.Fatalf("approve sent %+v", p)
	}
	if code := respond("m1", `{"session":"tmux:a","action":"reject"}`); code != 200 {
		t.Fatalf("reject status %d", code)
	}
	if p := <-got; len(p.Keys) != 1 || p.Keys[0] != "Escape" {
		t.Fatalf("reject sent %+v", p)
	}
	// Bad / missing fields: 400. Unknown machine: 404.
	if code := respond("m1", `{"session":"tmux:a","action":"maybe"}`); code != 400 {
		t.Fatalf("bad action status %d", code)
	}
	if code := respond("m1", `{"action":"approve"}`); code != 400 {
		t.Fatalf("missing session status %d", code)
	}
	if code := respond("nope", `{"session":"tmux:a","action":"approve"}`); code != 404 {
		t.Fatalf("unknown machine status %d", code)
	}
	// No pending approval (session is running, or unknown session): 409.
	if code := respond("m1", `{"session":"tmux:b","action":"approve"}`); code != 409 {
		t.Fatalf("non-approval session status %d", code)
	}
	if code := respond("m1", `{"session":"tmux:zzz","action":"approve"}`); code != 409 {
		t.Fatalf("unknown session status %d", code)
	}
}

func TestTermRelay(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	a := startAgent(e, e.token, nil, nil)
	e.waitOnline(c, "m1", true)

	ws, _, err := dialTerm(e, c, "machine=m1&session=tmux:a&cols=100&rows=30", e.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	open := a.next(proto.TypeReq)
	var op proto.TermOpenParams
	_ = json.Unmarshal(open.Params, &op)
	if op.Session != "tmux:a" || op.Cols != 100 || op.Rows != 30 || op.ReadOnly || op.Stream == "" {
		t.Fatalf("term.open params: %+v", op)
	}

	// agent -> browser
	a.send(proto.Msg{Type: proto.TypeTermOut, Stream: op.Stream, Bytes: []byte("hello\x1b[0m")})
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	typ, data, err := ws.ReadMessage()
	if err != nil || typ != websocket.BinaryMessage || string(data) != "hello\x1b[0m" {
		t.Fatalf("browser got %d %q %v", typ, data, err)
	}
	// browser -> agent
	_ = ws.WriteMessage(websocket.BinaryMessage, []byte("ls\r"))
	in := a.next(proto.TypeTermIn)
	if in.Stream != op.Stream || string(in.Bytes) != "ls\r" {
		t.Fatalf("term_in: %+v", in)
	}
	_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"resize","cols":120,"rows":40}`))
	rs := a.next(proto.TypeTermResize)
	if rs.Stream != op.Stream || rs.Cols != 120 || rs.Rows != 40 {
		t.Fatalf("term_resize: %+v", rs)
	}
	// agent ends the stream
	a.send(proto.Msg{Type: proto.TypeTermExit, Stream: op.Stream, Error: "session ended"})
	if ctl := readExit(t, ws); ctl.Error != "session ended" {
		t.Fatalf("exit: %+v", ctl)
	}

	// Browser closes -> agent gets term_close.
	ws2, _, err := dialTerm(e, c, "machine=m1&session=tmux:b&readonly=1", e.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	open = a.next(proto.TypeReq)
	_ = json.Unmarshal(open.Params, &op)
	if !op.ReadOnly || op.Cols != 80 || op.Rows != 24 {
		t.Fatalf("readonly open params: %+v", op)
	}
	_ = ws2.WriteMessage(websocket.BinaryMessage, []byte("rm -rf /\r")) // dropped by hub (readonly)
	ws2.Close()
	cl := a.next(proto.TypeTermClose)
	if cl.Stream != op.Stream {
		t.Fatalf("term_close for %q, want %q", cl.Stream, op.Stream)
	}
	for len(a.frames) > 0 {
		if m := <-a.frames; m.Type == proto.TypeTermIn {
			t.Fatal("readonly stream forwarded input")
		}
	}

	// Agent disconnects -> browser stream ends.
	ws3, _, err := dialTerm(e, c, "machine=m1&session=tmux:c", e.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	a.next(proto.TypeReq)
	a.ws.Close()
	if ctl := readExit(t, ws3); !strings.Contains(ctl.Error, "disconnected") {
		t.Fatalf("exit after agent loss: %+v", ctl)
	}
	e.waitOnline(c, "m1", false)

	// Offline / unknown machine -> handshake completes, then an exit frame with the reason.
	for q, want := range map[string]string{
		"machine=m1&session=tmux:c":   "machine offline",
		"machine=nope&session=tmux:c": "unknown machine",
	} {
		ws4, _, err := dialTerm(e, c, q, e.srv.URL)
		if err != nil {
			t.Fatalf("term %s: dial: %v", q, err)
		}
		if ctl := readExit(t, ws4); ctl.Error != want {
			t.Fatalf("term %s: exit %+v, want %q", q, ctl, want)
		}
		ws4.Close()
	}

	data, _ = os.ReadFile(e.store.AuditPath())
	if !bytes.Contains(data, []byte(`"term_open"`)) || !bytes.Contains(data, []byte(`"term_close"`)) {
		t.Fatalf("audit missing term events:\n%s", data)
	}
	if bytes.Contains(data, []byte("rm -rf")) || bytes.Contains(data, []byte(`ls\r`)) {
		t.Fatal("keyboard input leaked into audit log")
	}
}

func TestTermOpenFailure(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	ws, resp, err := dialAgent(e, e.token)
	if err != nil {
		t.Fatal(err, resp)
	}
	defer ws.Close()
	_ = ws.WriteJSON(proto.Msg{Type: proto.TypeHello, Machine: &proto.Machine{}})
	go func() {
		for {
			var m proto.Msg
			if ws.ReadJSON(&m) != nil {
				return
			}
			if m.Type == proto.TypeReq {
				_ = ws.WriteJSON(proto.Msg{Type: proto.TypeResp, ID: m.ID, Error: "no such session"})
			}
		}
	}()
	e.waitOnline(c, "m1", true)
	bws, _, err := dialTerm(e, c, "machine=m1&session=tmux:zz", e.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if ctl := readExit(t, bws); ctl.Error != "no such session" {
		t.Fatalf("exit: %+v", ctl)
	}
}

func TestTermOriginRejected(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	startAgent(e, e.token, nil, nil)
	e.waitOnline(c, "m1", true)
	for _, origin := range []string{"", "http://evil.example", "null"} {
		_, resp, err := dialTerm(e, c, "machine=m1&session=tmux:a", origin)
		if err == nil || resp == nil || resp.StatusCode != 403 {
			t.Fatalf("origin %q: err=%v resp=%v", origin, err, resp)
		}
	}
}

func TestRevokeDisconnects(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	a := startAgent(e, e.token, nil, nil)
	e.waitOnline(c, "m1", true)
	if err := e.store.RevokeAgent(testUser, "m1"); err != nil {
		t.Fatal(err)
	}
	if !a.waitClosed(3 * time.Second) {
		t.Fatal("revoked agent still connected")
	}
	for _, m := range e.machines(c) {
		if m.Name == "m1" {
			t.Fatal("revoked machine still listed")
		}
	}
	if _, resp, err := dialAgent(e, e.token); err == nil || resp == nil || resp.StatusCode != 401 {
		t.Fatalf("revoked token reconnect: %v %v", err, resp)
	}
}

func TestDuplicateConnectionKicksOld(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	a1 := startAgent(e, e.token, nil, nil)
	e.waitOnline(c, "m1", true)
	a2 := startAgent(e, e.token, nil, func(m proto.Msg) *proto.Msg { return &proto.Msg{OK: true, Data: json.RawMessage(`{}`)} })
	if !a1.waitClosed(3 * time.Second) {
		t.Fatal("old connection not closed")
	}
	e.waitOnline(c, "m1", true)
	resp := e.post(c, "/api/machines/m1/call", `{"method":"session.kill","params":{"session":"tmux:a"}}`)
	if s := status(t, resp); s != 200 {
		t.Fatalf("call via new connection: %d", s)
	}
	if a2.waitClosed(100 * time.Millisecond) {
		t.Fatal("new connection closed")
	}
}

func TestAgentReadTimeout(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.ReadTimeout = 600 * time.Millisecond; o.PingInterval = time.Hour })
	c := e.login()
	ws, _, err := dialAgent(e, e.token)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	_ = ws.WriteJSON(proto.Msg{Type: proto.TypeHello, Machine: &proto.Machine{}})
	e.waitOnline(c, "m1", true)
	// silent agent -> offline after ReadTimeout
	e.waitOnline(c, "m1", false)
}

func TestStaticAndHeaders(t *testing.T) {
	e := newEnv(t, nil)
	resp := e.get(e.client(), "/")
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "<title>t</title>") {
		t.Fatalf("static: %d %s", resp.StatusCode, body)
	}
	csp := resp.Header.Get("Content-Security-Policy")
	for _, want := range []string{"frame-ancestors 'none'", "script-src 'self'", "style-src 'self' 'unsafe-inline'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP missing %q: %s", want, csp)
		}
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" || resp.Header.Get("Referrer-Policy") == "" {
		t.Errorf("missing headers: %v", resp.Header)
	}
}

func TestStoreTokens(t *testing.T) {
	st, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddAgent("nobody", "box"); err == nil {
		t.Fatal("agent for unknown user accepted")
	}
	if err := st.AddUser("u1", testPassword); err != nil {
		t.Fatal(err)
	}
	// Keep an admin around so u1 is an ordinary, deletable user.
	if err := st.AddUserRole("admin0", testPassword, proto.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	tok, err := st.AddAgent("u1", "box")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok, "ccf_") || len(tok) != 4+43 {
		t.Fatalf("token format: %q", tok)
	}
	if _, err := st.AddAgent("u1", "box"); err == nil {
		t.Fatal("duplicate agent accepted")
	}
	if _, err := st.AddAgent("u1", "bad name"); err == nil {
		t.Fatal("invalid name accepted")
	}
	cfg, _ := st.Load()
	if a, ok := cfg.LookupToken(tok); !ok || a.Name != "box" || a.Owner != "u1" {
		t.Fatal("lookup failed")
	}
	raw, _ := os.ReadFile(st.ConfigPath())
	if bytes.Contains(raw, []byte(tok)) {
		t.Fatal("plain token stored")
	}
	fi, _ := os.Stat(st.ConfigPath())
	di, _ := os.Stat(st.Dir)
	if fi.Mode().Perm() != 0o600 || di.Mode().Perm() != 0o700 {
		t.Fatalf("perms: file %v dir %v", fi.Mode().Perm(), di.Mode().Perm())
	}
	for _, pw := range []string{"short", "123456789", strings.Repeat("x", 73)} {
		if err := st.AddUser("u2", pw); err == nil {
			t.Fatalf("bad password %q accepted", pw)
		}
	}
	for _, name := range []string{"U1", "a", "1abc", "a b", "admin/x", strings.Repeat("a", 33)} {
		if err := st.AddUser(name, testPassword); err == nil {
			t.Fatalf("bad user name %q accepted", name)
		}
	}
	if err := st.AddUser("u1", testPassword); err == nil {
		t.Fatal("duplicate user accepted")
	}
	if err := st.SetUserPassword("nobody", testPassword); err == nil {
		t.Fatal("passwd for unknown user accepted")
	}
	if err := st.AddUser("u2", testPassword); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddAgent("u2", "box"); err != nil { // same machine name, other user
		t.Fatal(err)
	}
	if n, err := st.DelUser("u1"); err != nil || n != 1 {
		t.Fatalf("del user: %d %v", n, err)
	}
	cfg, _ = st.Load()
	if _, ok := cfg.LookupToken(tok); ok || len(cfg.Agents) != 1 || cfg.Agents[0].Owner != "u2" {
		t.Fatalf("after del: %+v", cfg)
	}
}

// ---- review fixes ----

func TestTermLargePasteChunked(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	a := startAgent(e, e.token, nil, nil)
	e.waitOnline(c, "m1", true)
	ws, _, err := dialTerm(e, c, "machine=m1&session=tmux:a", e.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	var op proto.TermOpenParams
	_ = json.Unmarshal(a.next(proto.TypeReq).Params, &op)

	paste := bytes.Repeat([]byte("0123456789abcdef"), (1<<20)/16) // 1 MiB, well over the old 64 KiB limit
	paste = append(paste, "tail"...)
	if err := ws.WriteMessage(websocket.BinaryMessage, paste); err != nil {
		t.Fatal(err)
	}
	var got []byte
	frames := 0
	for len(got) < len(paste) {
		in := a.next(proto.TypeTermIn)
		if in.Stream != op.Stream {
			t.Fatalf("term_in for %q", in.Stream)
		}
		if len(in.Bytes) == 0 || len(in.Bytes) > termInChunk {
			t.Fatalf("term_in chunk of %d bytes", len(in.Bytes))
		}
		got = append(got, in.Bytes...)
		frames++
	}
	if !bytes.Equal(got, paste) {
		t.Fatal("paste corrupted in transit")
	}
	if want := (len(paste) + termInChunk - 1) / termInChunk; frames != want {
		t.Fatalf("%d frames, want %d", frames, want)
	}
	// The connection is still alive.
	a.send(proto.Msg{Type: proto.TypeTermOut, Stream: op.Stream, Bytes: []byte("ok")})
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, data, err := ws.ReadMessage(); err != nil || string(data) != "ok" {
		t.Fatalf("after paste: %q %v", data, err)
	}
	// Above the 4 MiB limit the browser connection is dropped (1009).
	_ = ws.WriteMessage(websocket.BinaryMessage, make([]byte, browserReadLimit+1))
	a.next(proto.TypeTermClose)
}

func TestTermClosedWhenLoginEnds(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.SessionIdle = time.Hour })
	a := startAgent(e, e.token, nil, nil)
	c1, c2 := e.login(), e.login()
	e.waitOnline(c1, "m1", true)
	open := func(c *http.Client) (*websocket.Conn, string) {
		t.Helper()
		ws, _, err := dialTerm(e, c, "machine=m1&session=tmux:a", e.srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		var op proto.TermOpenParams
		_ = json.Unmarshal(a.next(proto.TypeReq).Params, &op)
		return ws, op.Stream
	}
	ws1, id1 := open(c1)
	ws2, id2 := open(c2)

	// Logout of c1 closes only c1's terminal.
	if st := status(t, e.post(c1, "/api/logout", "{}")); st != http.StatusNoContent {
		t.Fatalf("logout: %d", st)
	}
	if ctl := readExit(t, ws1); ctl.Error != "logged out" {
		t.Fatalf("exit after logout: %+v", ctl)
	}
	if cl := a.next(proto.TypeTermClose); cl.Stream != id1 {
		t.Fatalf("term_close for %q, want %q", cl.Stream, id1)
	}
	a.send(proto.Msg{Type: proto.TypeTermOut, Stream: id2, Bytes: []byte("still here")})
	_ = ws2.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, data, err := ws2.ReadMessage(); err != nil || string(data) != "still here" {
		t.Fatalf("other login's terminal affected: %q %v", data, err)
	}

	// A password change (config reload) closes every terminal.
	if err := e.store.SetUserPassword(testUser, "another-password-1"); err != nil {
		t.Fatal(err)
	}
	if ctl := readExit(t, ws2); ctl.Error != "logged out" {
		t.Fatalf("exit after password change: %+v", ctl)
	}
	if cl := a.next(proto.TypeTermClose); cl.Stream != id2 {
		t.Fatalf("term_close for %q, want %q", cl.Stream, id2)
	}
	// The revoked cookie cannot open new terminals.
	if _, resp, err := dialTerm(e, c2, "machine=m1&session=tmux:a", e.srv.URL); err == nil || resp == nil || resp.StatusCode != 401 {
		t.Fatalf("term with revoked login: %v %v", err, resp)
	}
}

func TestTermClosedWhenLoginExpires(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.SessionIdle = 400 * time.Millisecond })
	a := startAgent(e, e.token, nil, nil)
	c := e.login()
	e.waitOnline(c, "m1", true)
	ws, _, err := dialTerm(e, c, "machine=m1&session=tmux:a&readonly=1", e.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	a.next(proto.TypeReq)
	// Don't answer the hub's pings while not reading: a late pong written
	// after the hub closed the socket would turn into a connection reset.
	ws.SetPingHandler(func(string) error { return nil })
	time.Sleep(600 * time.Millisecond) // no activity: login idles out
	e.h.sessions.gc()
	if ctl := readExit(t, ws); ctl.Error != "logged out" {
		t.Fatalf("exit after expiry: %+v", ctl)
	}
	a.next(proto.TypeTermClose)
}

func TestTermReadOnlyIgnoresResize(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	a := startAgent(e, e.token, nil, nil)
	e.waitOnline(c, "m1", true)
	ws, _, err := dialTerm(e, c, "machine=m1&session=tmux:a&readonly=1", e.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	a.next(proto.TypeReq)
	_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"resize","cols":20,"rows":5}`))
	_ = ws.WriteMessage(websocket.BinaryMessage, []byte("x"))
	ws.Close()
	// Frames are ordered: anything forwarded would arrive before term_close.
	for {
		select {
		case m := <-a.frames:
			switch m.Type {
			case proto.TypeTermResize, proto.TypeTermIn:
				t.Fatalf("read-only stream forwarded %s", m.Type)
			case proto.TypeTermClose:
				return
			}
		case <-time.After(3 * time.Second):
			t.Fatal("no term_close")
		}
	}
}

func reqFrom(remote string, hdr map[string]string) *http.Request {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = remote
	for k, v := range hdr {
		for _, x := range strings.Split(v, "\n") {
			r.Header.Add(k, x)
		}
	}
	return r
}

func TestClientIPTrustedProxy(t *testing.T) {
	trusted, err := ParseTrustedProxies([]string{"10.0.0.0/8, 127.0.0.1", "::1/128"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseTrustedProxies([]string{"10.0.0.0/33"}); err == nil {
		t.Fatal("bad CIDR accepted")
	}
	if _, err := ParseTrustedProxies([]string{"nope"}); err == nil {
		t.Fatal("bad IP accepted")
	}
	none := &Hub{}
	h := &Hub{opts: Options{TrustedProxies: trusted}}
	xff := "X-Forwarded-For"
	cases := []struct {
		h      *Hub
		remote string
		hdr    map[string]string
		want   string
	}{
		{none, "127.0.0.1:5000", map[string]string{xff: "1.2.3.4"}, "127.0.0.1"},               // default: header ignored
		{h, "192.0.2.9:5000", map[string]string{xff: "1.2.3.4"}, "192.0.2.9"},                  // untrusted peer
		{h, "127.0.0.1:5000", nil, "127.0.0.1"},                                                // proxy, no header
		{h, "127.0.0.1:5000", map[string]string{xff: "1.2.3.4"}, "1.2.3.4"},                    // proxy
		{h, "127.0.0.1:5000", map[string]string{xff: "6.6.6.6, 1.2.3.4"}, "1.2.3.4"},           // spoofed left part ignored
		{h, "127.0.0.1:5000", map[string]string{xff: "6.6.6.6, 1.2.3.4, 10.1.2.3"}, "1.2.3.4"}, // proxy chain
		{h, "127.0.0.1:5000", map[string]string{xff: "6.6.6.6\n1.2.3.4"}, "1.2.3.4"},           // multiple header lines
		{h, "[::1]:5000", map[string]string{xff: "2001:db8::7"}, "2001:db8::7"},
		{h, "[::ffff:127.0.0.1]:5000", map[string]string{xff: "1.2.3.4:999"}, "1.2.3.4"},
		{h, "127.0.0.1:5000", map[string]string{xff: "10.0.0.1, 10.0.0.2"}, "10.0.0.1"}, // all hops trusted
		{h, "127.0.0.1:5000", map[string]string{xff: "1.2.3.4, garbage"}, "127.0.0.1"},
	}
	for i, tc := range cases {
		if got := tc.h.clientIP(reqFrom(tc.remote, tc.hdr)); got != tc.want {
			t.Errorf("case %d: clientIP = %q, want %q", i, got, tc.want)
		}
	}
	xfp := "X-Forwarded-Proto"
	if none.isHTTPS(reqFrom("127.0.0.1:1", map[string]string{xfp: "https"})) {
		t.Error("X-Forwarded-Proto trusted without --trusted-proxy")
	}
	if h.isHTTPS(reqFrom("192.0.2.9:1", map[string]string{xfp: "https"})) {
		t.Error("X-Forwarded-Proto trusted from untrusted peer")
	}
	if !h.isHTTPS(reqFrom("127.0.0.1:1", map[string]string{xfp: "https"})) {
		t.Error("X-Forwarded-Proto ignored from trusted proxy")
	}
	if h.isHTTPS(reqFrom("127.0.0.1:1", map[string]string{xfp: "https, http"})) {
		t.Error("client-supplied X-Forwarded-Proto beat the proxy's value")
	}
}

func loginVia(e *env, xff, proto, password string) *http.Response {
	e.t.Helper()
	req, _ := http.NewRequest("POST", e.srv.URL+"/api/login", strings.NewReader(loginBody(testUser, password)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", xff)
	if proto != "" {
		req.Header.Set("X-Forwarded-Proto", proto)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp
}

func TestLoginBehindTrustedProxy(t *testing.T) {
	trusted, _ := ParseTrustedProxies([]string{"127.0.0.1/32,::1/128"})
	e := newEnv(t, func(o *Options) { o.LoginMaxFails = 3; o.TrustedProxies = trusted })
	for i := 0; i < 3; i++ {
		status(t, loginVia(e, "198.51.100.1", "", "wrong"))
	}
	if st := status(t, loginVia(e, "198.51.100.1", "", testPassword)); st != http.StatusTooManyRequests {
		t.Fatalf("attacker not locked: %d", st)
	}
	// Another user behind the same proxy is unaffected.
	resp := loginVia(e, "198.51.100.2", "https", testPassword)
	if st := status(t, resp); st != http.StatusNoContent {
		t.Fatalf("other client locked out too: %d", st)
	}
	if ck := resp.Cookies(); len(ck) != 1 || !ck[0].Secure {
		t.Fatalf("cookie via https proxy not Secure: %+v", ck)
	}
	data, _ := os.ReadFile(e.store.AuditPath())
	if !bytes.Contains(data, []byte(`"198.51.100.1"`)) || !bytes.Contains(data, []byte(`"198.51.100.2"`)) {
		t.Fatalf("audit log lacks forwarded client IPs:\n%s", data)
	}
}

func TestForwardedHeadersIgnoredByDefault(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.LoginMaxFails = 2 })
	resp := loginVia(e, "198.51.100.2", "https", testPassword)
	if st := status(t, resp); st != http.StatusNoContent {
		t.Fatalf("login: %d", st)
	}
	if ck := resp.Cookies(); len(ck) != 1 || ck[0].Secure {
		t.Fatalf("untrusted X-Forwarded-Proto made the cookie Secure: %+v", ck)
	}
	for i := 0; i < 2; i++ {
		status(t, loginVia(e, "198.51.100."+string(rune('3'+i)), "", "wrong"))
	}
	// Spoofed X-Forwarded-For does not dodge the limiter.
	if st := status(t, loginVia(e, "198.51.100.9", "", testPassword)); st != http.StatusTooManyRequests {
		t.Fatalf("spoofed XFF dodged rate limit: %d", st)
	}
	data, _ := os.ReadFile(e.store.AuditPath())
	if bytes.Contains(data, []byte("198.51.100.")) {
		t.Fatalf("audit log trusted X-Forwarded-For:\n%s", data)
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestBrokenConfigLoggedOnce(t *testing.T) {
	var buf syncBuf
	e := newEnv(t, func(o *Options) { o.Logger = log.New(&buf, "", 0) })
	good, err := os.ReadFile(e.store.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.store.ConfigPath(), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond) // ~10 reload polls
	if n := strings.Count(buf.String(), "reload config"); n != 1 {
		t.Fatalf("broken config reported %d times:\n%s", n, buf.String())
	}
	// Still serving with the previous config; a fixed file is picked up.
	c := e.login()
	if err := os.WriteFile(e.store.ConfigPath(), good, 0o600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(buf.String(), "config reloaded") {
		if time.Now().After(deadline) {
			t.Fatalf("fixed config not reloaded:\n%s", buf.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.machines(c)
}

// ---- multi-user ----

func jsonHdr() map[string]string { return map[string]string{"Content-Type": "application/json"} }

func readBody(t *testing.T, resp *http.Response) (int, string) {
	t.Helper()
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp.StatusCode, string(b)
}

// identityHandler answers every RPC with the agent's identity.
func identityHandler(id string) func(proto.Msg) *proto.Msg {
	return func(m proto.Msg) *proto.Msg {
		d, _ := json.Marshal(map[string]string{"who": id})
		return &proto.Msg{OK: true, Data: d}
	}
}

func TestIsolation(t *testing.T) {
	e := newEnv(t, nil)
	tokBOnly, err := e.store.AddAgent(testUserB, "bonly")
	if err != nil {
		t.Fatal(err)
	}
	e.h.maybeReload()
	ca, cb := e.login(), e.loginAs(testUserB, testPasswordB)
	aliceM1 := startAgentHost(e, e.token, "alice-host", nil, identityHandler("alice-m1"))
	bobM1 := startAgentHost(e, e.tokenB, "bob-host", nil, identityHandler("bob-m1"))
	bobOnly := startAgentHost(e, tokBOnly, "bob-only-host", nil, identityHandler("bob-only"))
	e.waitOnline(ca, "m1", true)
	e.waitOnline(cb, "m1", true)
	e.waitOnline(cb, "bonly", true)

	// Each user sees only their own machines, with their own info.
	ms := e.machines(ca)
	if len(ms) != 2 || ms[0].Name != "m1" || ms[1].Name != "m2" || ms[0].Machine.Hostname != "alice-host" {
		t.Fatalf("alice machines: %+v", ms)
	}
	if ms[1].Machine != nil || ms[1].Online || ms[1].Created == 0 {
		t.Fatalf("never-connected machine: %+v", ms[1])
	}
	mb := e.machines(cb)
	if len(mb) != 2 || mb[0].Name != "bonly" || mb[1].Name != "m1" || mb[1].Machine.Hostname != "bob-host" || mb[1].Created == 0 {
		t.Fatalf("bob machines: %+v", mb)
	}

	call := func(c *http.Client, machine string) (int, string) {
		return readBody(t, e.post(c, "/api/machines/"+machine+"/call", `{"method":"session.kill","params":{"session":"tmux:a"}}`))
	}
	// Same name resolves per user.
	if code, body := call(ca, "m1"); code != 200 || !strings.Contains(body, "alice-m1") {
		t.Fatalf("alice m1: %d %s", code, body)
	}
	if code, body := call(cb, "m1"); code != 200 || !strings.Contains(body, "bob-m1") {
		t.Fatalf("bob m1: %d %s", code, body)
	}
	// Another user's machine looks exactly like a nonexistent one.
	c1, b1 := call(ca, "bonly")
	c2, b2 := call(ca, "doesnotexist")
	if c1 != 404 || c1 != c2 || b1 != b2 {
		t.Fatalf("foreign machine distinguishable: %d %s / %d %s", c1, b1, c2, b2)
	}
	// Bob's offline-for-alice: m2 is alice's (offline, 409); bob has no m2.
	if code, _ := call(cb, "m2"); code != 404 {
		t.Fatalf("bob calling alice's m2: %d", code)
	}

	// Terminals.
	for _, q := range []string{"machine=bonly&session=tmux:a", "machine=m2&session=tmux:a"} {
		c := ca
		if q == "machine=m2&session=tmux:a" {
			c = cb
		}
		ws, _, err := dialTerm(e, c, q, e.srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		if ctl := readExit(t, ws); ctl.Error != "unknown machine" {
			t.Fatalf("foreign term %s: %+v", q, ctl)
		}
		ws.Close()
	}
	ws, _, err := dialTerm(e, cb, "machine=m1&session=tmux:x", e.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	if open := bobM1.next(proto.TypeReq); open.Method != proto.MethodTermOpen {
		t.Fatalf("bob's agent got %+v", open)
	}
	select {
	case m := <-aliceM1.frames:
		t.Fatalf("alice's agent got bob's frame %+v", m)
	case <-time.After(100 * time.Millisecond):
	}

	// Revoking another user's machine: 404, nothing happens.
	r1, rb1 := readBody(t, e.do(ca, "DELETE", "/api/agents/bonly", "", nil))
	r2, rb2 := readBody(t, e.do(ca, "DELETE", "/api/agents/doesnotexist", "", nil))
	if r1 != 404 || r1 != r2 || rb1 != rb2 {
		t.Fatalf("foreign revoke: %d %s / %d %s", r1, rb1, r2, rb2)
	}
	if bobOnly.waitClosed(200 * time.Millisecond) {
		t.Fatal("bob's machine disconnected by alice's revoke")
	}
	e.waitOnline(cb, "bonly", true)
	// Alice revoking her m1 leaves bob's m1 alone.
	if s := status(t, e.do(ca, "DELETE", "/api/agents/m1", "", nil)); s != 204 {
		t.Fatalf("alice revoke m1: %d", s)
	}
	if !aliceM1.waitClosed(3 * time.Second) {
		t.Fatal("alice's m1 not disconnected")
	}
	if bobM1.waitClosed(200 * time.Millisecond) {
		t.Fatal("bob's m1 disconnected by alice's revoke")
	}
	if code, body := call(cb, "m1"); code != 200 || !strings.Contains(body, "bob-m1") {
		t.Fatalf("bob m1 after alice revoke: %d %s", code, body)
	}
	// Bob's token cannot be used to impersonate a different machine name:
	// the hub derives owner and name from the token only.
	cfg, _ := e.store.Load()
	if a, ok := cfg.LookupToken(e.tokenB); !ok || a.Owner != testUserB || a.Name != "m1" {
		t.Fatalf("token lookup: %+v", a)
	}
}

func TestPasswordChangeWeb(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.SessionIdle = time.Hour })
	a := startAgent(e, e.token, nil, nil)
	c1, c2 := e.login(), e.login()
	cb := e.loginAs(testUserB, testPasswordB)
	e.waitOnline(c1, "m1", true)
	ws1, _, err := dialTerm(e, c1, "machine=m1&session=tmux:a", e.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer ws1.Close()
	a.next(proto.TypeReq)
	ws2, _, err := dialTerm(e, c2, "machine=m1&session=tmux:a", e.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	var op2 proto.TermOpenParams
	_ = json.Unmarshal(a.next(proto.TypeReq).Params, &op2)

	body := func(old, nw string) string {
		b, _ := json.Marshal(proto.PasswordReq{OldPassword: old, NewPassword: nw})
		return string(b)
	}
	const newPw = "brand-new-password-9"
	if s := status(t, e.post(c1, "/api/password", body("wrong-old-password", newPw))); s != 403 {
		t.Fatalf("wrong old password: %d", s)
	}
	if s := status(t, e.post(c1, "/api/password", body(testPassword, "short"))); s != 400 {
		t.Fatalf("short new password: %d", s)
	}
	if s := status(t, e.do(c1, "POST", "/api/password", body(testPassword, newPw), map[string]string{"Content-Type": "text/plain"})); s != 415 {
		t.Fatalf("text/plain: %d", s)
	}
	if s := status(t, e.do(c1, "POST", "/api/password", body(testPassword, newPw),
		map[string]string{"Content-Type": "application/json", "Origin": "https://evil.example"})); s != 403 {
		t.Fatalf("cross-origin: %d", s)
	}
	if s := status(t, e.post(e.client(), "/api/password", body(testPassword, newPw))); s != 401 {
		t.Fatalf("anonymous: %d", s)
	}
	if s := status(t, e.post(c1, "/api/password", body(testPassword, newPw))); s != 204 {
		t.Fatalf("change: %d", s)
	}
	// Immediately effective: current login kept, the other one ended.
	if s := status(t, e.get(c1, "/api/me")); s != 200 {
		t.Fatalf("current login after change: %d", s)
	}
	if s := status(t, e.get(c2, "/api/me")); s != 401 {
		t.Fatalf("other login after change: %d", s)
	}
	if ctl := readExit(t, ws2); ctl.Error != loggedOutMsg {
		t.Fatalf("other login's terminal: %+v", ctl)
	}
	if cl := a.next(proto.TypeTermClose); cl.Stream != op2.Stream {
		t.Fatalf("term_close %q want %q", cl.Stream, op2.Stream)
	}
	// The current login's terminal is still alive.
	_ = ws1.WriteMessage(websocket.BinaryMessage, []byte("x"))
	a.next(proto.TypeTermIn)
	// Bob unaffected.
	if s := status(t, e.get(cb, "/api/me")); s != 200 {
		t.Fatalf("bob after alice's change: %d", s)
	}
	// Persisted; still valid after the reload loop has seen the file.
	time.Sleep(200 * time.Millisecond)
	if s := status(t, e.get(c1, "/api/me")); s != 200 {
		t.Fatalf("current login after reload: %d", s)
	}
	if s := status(t, e.post(e.client(), "/api/login", loginBody(testUser, testPassword))); s != 401 {
		t.Fatalf("old password still works: %d", s)
	}
	e.loginAs(testUser, newPw)
	cfg, _ := e.store.Load()
	if u, _ := cfg.User(testUser); bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(newPw)) != nil || u.PasswordChanged == 0 {
		t.Fatal("new password not persisted")
	}
	data, _ := os.ReadFile(e.store.AuditPath())
	if bytes.Contains(data, []byte(newPw)) || !bytes.Contains(data, []byte(`"event":"password_change","user":"alice"`)) {
		t.Fatalf("audit:\n%s", data)
	}
}

func TestPasswordChangeCLIEndsAllLogins(t *testing.T) {
	e := newEnv(t, nil)
	c1, c2 := e.login(), e.login()
	cb := e.loginAs(testUserB, testPasswordB)
	if err := e.store.SetUserPassword(testUser, "set-by-the-admin-1"); err != nil {
		t.Fatal(err)
	}
	e.waitStatus(c1, "/api/me", 401)
	e.waitStatus(c2, "/api/me", 401)
	if s := status(t, e.get(cb, "/api/me")); s != 200 {
		t.Fatalf("bob: %d", s)
	}
	e.loginAs(testUser, "set-by-the-admin-1")
}

func TestUserDeleted(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	cb := e.loginAs(testUserB, testPasswordB)
	a := startAgent(e, e.token, nil, nil)
	b := startAgent(e, e.tokenB, nil, nil)
	e.waitOnline(c, "m1", true)
	e.waitOnline(cb, "m1", true)
	ws, _, err := dialTerm(e, c, "machine=m1&session=tmux:a", e.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	a.next(proto.TypeReq)
	if _, err := e.store.DelUser(testUser); err != nil {
		t.Fatal(err)
	}
	if !a.waitClosed(3 * time.Second) {
		t.Fatal("deleted user's agent still connected")
	}
	if ctl := readExit(t, ws); ctl.Type != "exit" {
		t.Fatalf("terminal: %+v", ctl)
	}
	e.waitStatus(c, "/api/me", 401)
	if s := status(t, e.post(e.client(), "/api/login", loginBody(testUser, testPassword))); s != 401 {
		t.Fatalf("deleted user login: %d", s)
	}
	if _, resp, err := dialAgent(e, e.token); err == nil || resp == nil || resp.StatusCode != 401 {
		t.Fatalf("deleted user's token: %v %v", err, resp)
	}
	if b.waitClosed(100 * time.Millisecond) {
		t.Fatal("bob's agent disconnected")
	}
	if s := status(t, e.get(cb, "/api/me")); s != 200 {
		t.Fatalf("bob: %d", s)
	}
}

func TestAgentAddRevokeAPI(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	cb := e.loginAs(testUserB, testPasswordB)
	add := func(c *http.Client, body string, hdr map[string]string) (int, proto.AgentAddResp) {
		resp := e.do(c, "POST", "/api/agents", body, hdr)
		defer resp.Body.Close()
		var ar proto.AgentAddResp
		_ = json.NewDecoder(resp.Body).Decode(&ar)
		return resp.StatusCode, ar
	}
	code, ar := add(c, `{"name":"new1"}`, jsonHdr())
	if code != 200 || ar.Name != "new1" || !strings.HasPrefix(ar.Token, TokenPrefix) {
		t.Fatalf("add: %d %+v", code, ar)
	}
	// Visible right away, never connected.
	var found *proto.MachineView
	for _, m := range e.machines(c) {
		if m.Name == "new1" {
			m := m
			found = &m
		}
	}
	if found == nil || found.Machine != nil || found.Online || found.Created == 0 {
		t.Fatalf("new machine view: %+v", found)
	}
	for _, m := range e.machines(cb) {
		if m.Name == "new1" {
			t.Fatal("bob sees alice's new machine")
		}
	}
	if code, _ := add(c, `{"name":"new1"}`, jsonHdr()); code != 409 {
		t.Fatalf("duplicate: %d", code)
	}
	if code, _ := add(c, `{"name":"m1"}`, jsonHdr()); code != 409 {
		t.Fatalf("duplicate m1: %d", code)
	}
	for _, bad := range []string{`{"name":"bad name"}`, `{"name":""}`, `{"name":"a.b"}`, `{"name":"../x"}`, `nope`} {
		if code, _ := add(c, bad, jsonHdr()); code != 400 {
			t.Fatalf("invalid %s: %d", bad, code)
		}
	}
	if code, _ := add(c, `{"name":"new2"}`, map[string]string{"Content-Type": "text/plain"}); code != 415 {
		t.Fatalf("text/plain: %d", code)
	}
	if code, _ := add(c, `{"name":"new2"}`, map[string]string{"Content-Type": "application/json", "Origin": "http://evil.example"}); code != 403 {
		t.Fatalf("cross-origin: %d", code)
	}
	if code, _ := add(e.client(), `{"name":"new2"}`, jsonHdr()); code != 401 {
		t.Fatalf("anonymous: %d", code)
	}
	// Same name under another user is independent.
	if code, _ := add(cb, `{"name":"new1"}`, jsonHdr()); code != 200 {
		t.Fatalf("bob add new1: %d", code)
	}

	// The token connects (as alice's new1).
	a := startAgentHost(e, ar.Token, "new-host", nil, nil)
	if m := e.waitOnline(c, "new1", true); m.Machine == nil || m.Machine.Hostname != "new-host" {
		t.Fatalf("online view: %+v", m)
	}
	// Persisted to disk.
	cfg, _ := e.store.Load()
	if en, ok := cfg.LookupToken(ar.Token); !ok || en.Owner != testUser || en.Name != "new1" {
		t.Fatalf("not persisted: %+v", cfg.Agents)
	}

	// DELETE: cross-origin refused, then revoke disconnects immediately.
	if s := status(t, e.do(c, "DELETE", "/api/agents/new1", "", map[string]string{"Origin": "http://evil.example"})); s != 403 {
		t.Fatalf("cross-origin delete: %d", s)
	}
	if s := status(t, e.do(e.client(), "DELETE", "/api/agents/new1", "", nil)); s != 401 {
		t.Fatalf("anonymous delete: %d", s)
	}
	if s := status(t, e.do(c, "DELETE", "/api/agents/new1", "", nil)); s != 204 {
		t.Fatalf("delete: %d", s)
	}
	if !a.waitClosed(time.Second) {
		t.Fatal("revoked agent still connected")
	}
	if s := status(t, e.do(c, "DELETE", "/api/agents/new1", "", nil)); s != 404 {
		t.Fatalf("second delete: %d", s)
	}
	if _, resp, err := dialAgent(e, ar.Token); err == nil || resp == nil || resp.StatusCode != 401 {
		t.Fatalf("revoked token: %v %v", err, resp)
	}
	cfg, _ = e.store.Load()
	if _, ok := cfg.agent(testUser, "new1"); ok {
		t.Fatal("revocation not persisted")
	}
	if _, ok := cfg.agent(testUserB, "new1"); !ok {
		t.Fatal("bob's new1 removed")
	}
	data, _ := os.ReadFile(e.store.AuditPath())
	if bytes.Contains(data, []byte(ar.Token)) || !bytes.Contains(data, []byte(`"event":"agent_revoke","user":"alice"`)) {
		t.Fatalf("audit:\n%s", data)
	}
}

func TestLegacyConfigMigration(t *testing.T) {
	dir := t.TempDir()
	hash, _ := bcrypt.GenerateFromPassword([]byte(testPassword), bcrypt.MinCost)
	tok, _ := NewAgentToken()
	legacy, _ := json.Marshal(map[string]any{
		"password_hash": string(hash),
		"agents":        []map[string]any{{"name": "old-box", "token_sha256": HashToken(tok), "created": 1700000000}},
	})
	if err := os.WriteFile(filepath.Join(dir, "config.json"), legacy, 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := New(Options{DataDir: dir, Logger: log.New(io.Discard, "", 0), LoginFailDelay: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h.Handler())
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close(); h.Close() })
	e := &env{t: t, h: h, srv: srv, store: h.Store(), token: tok}

	raw, _ := os.ReadFile(filepath.Join(dir, "config.json"))
	var generic map[string]json.RawMessage
	_ = json.Unmarshal(raw, &generic)
	if _, ok := generic["password_hash"]; ok {
		t.Fatalf("legacy field kept:\n%s", raw)
	}
	var cfg Config
	_ = json.Unmarshal(raw, &cfg)
	if len(cfg.Users) != 1 || cfg.Users[0].Name != LegacyUser || cfg.Users[0].PasswordHash != string(hash) ||
		len(cfg.Agents) != 1 || cfg.Agents[0].Owner != LegacyUser || cfg.Agents[0].Name != "old-box" || cfg.Agents[0].Created != 1700000000 {
		t.Fatalf("migrated config:\n%s", raw)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "config.json")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
	c := e.loginAs(LegacyUser, testPassword)
	startAgent(e, tok, nil, nil)
	e.waitOnline(c, "old-box", true)
}

func TestDist(t *testing.T) {
	base := t.TempDir()
	dist := filepath.Join(base, "dist")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Mkdir(dist, 0o755))
	must(os.WriteFile(filepath.Join(dist, "install.sh"), []byte("#!/bin/sh\necho hi\n"), 0o755))
	must(os.WriteFile(filepath.Join(dist, "install.ps1"), []byte("Write-Host '安装'\n"), 0o644))
	must(os.WriteFile(filepath.Join(dist, "cc-fleet-agent-linux-amd64"), []byte("\x7fELF-binary"), 0o755))
	must(os.WriteFile(filepath.Join(dist, ".hidden"), []byte("SECRET-hidden"), 0o644))
	must(os.Mkdir(filepath.Join(dist, "sub"), 0o755))
	must(os.WriteFile(filepath.Join(dist, "sub", "f"), []byte("SECRET-sub"), 0o644))
	must(os.WriteFile(filepath.Join(base, "outside"), []byte("SECRET-outside"), 0o644))
	must(os.Symlink(filepath.Join(base, "outside"), filepath.Join(dist, "escape")))
	must(os.Symlink("../outside", filepath.Join(dist, "escape-rel")))
	must(os.Symlink(base, filepath.Join(dist, "dirlink")))
	must(os.Symlink("install.sh", filepath.Join(dist, "latest.sh"))) // in-dir symlink is fine

	e := newEnv(t, func(o *Options) { o.DistDir = dist })
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(path string) (*http.Response, string) {
		t.Helper()
		resp, err := noRedirect.Get(e.srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_, body := readBody(t, resp)
		return resp, body
	}
	// No login needed.
	resp, body := get("/dl/install.sh")
	if resp.StatusCode != 200 || body != "#!/bin/sh\necho hi\n" || resp.Header.Get("Content-Type") != "text/x-shellscript; charset=utf-8" {
		t.Fatalf("install.sh: %d %q %q", resp.StatusCode, resp.Header.Get("Content-Type"), body)
	}
	// .ps1 must advertise charset=utf-8 so PowerShell's iwr|iex does not mangle
	// the script's Chinese text into "??????".
	resp, body = get("/dl/install.ps1")
	if resp.StatusCode != 200 || body != "Write-Host '安装'\n" || resp.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("install.ps1: %d %q %q", resp.StatusCode, resp.Header.Get("Content-Type"), body)
	}
	resp, body = get("/dl/cc-fleet-agent-linux-amd64")
	if resp.StatusCode != 200 || body != "\x7fELF-binary" || resp.Header.Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("binary: %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if resp, _ := get("/dl/latest.sh"); resp.StatusCode != 200 {
		t.Fatalf("in-dir symlink: %d", resp.StatusCode)
	}
	if req, _ := http.NewRequest("HEAD", e.srv.URL+"/dl/install.sh", nil); true {
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("HEAD: %v %v", err, resp)
		}
		resp.Body.Close()
	}
	for _, p := range []string{
		"/dl/", "/dl", "/dl/.hidden", "/dl/sub", "/dl/sub/", "/dl/sub/f", "/dl/escape", "/dl/escape-rel",
		"/dl/dirlink", "/dl/dirlink/outside", "/dl/..%2foutside", "/dl/%2e%2e%2foutside", "/dl/%2e%2e",
		"/dl/../outside", "/dl/sub%2ff", "/dl/nonexistent", "/dl/..%5coutside", "/dl/install.sh%00",
	} {
		resp, body := get(p)
		if resp.StatusCode == 200 || strings.Contains(body, "SECRET") || strings.Contains(body, "install.sh") {
			t.Errorf("%s: %d %q", p, resp.StatusCode, body)
		}
	}
	// Raw (uncleaned) traversal straight on the wire.
	conn, err := net.Dial("tcp", strings.TrimPrefix(e.srv.URL, "http://"))
	must(err)
	fmt.Fprintf(conn, "GET /dl/../../outside HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
	raw, _ := io.ReadAll(conn)
	conn.Close()
	if bytes.Contains(raw, []byte("SECRET")) || bytes.HasPrefix(raw, []byte("HTTP/1.1 200")) {
		t.Fatalf("raw traversal:\n%s", raw)
	}
	// POST is not served.
	if s := status(t, e.post(e.client(), "/dl/install.sh", "{}")); s == 200 {
		t.Fatal("POST /dl/ served")
	}

	// Without --dist nothing is served.
	e2 := newEnv(t, nil)
	if resp, err := http.Get(e2.srv.URL + "/dl/install.sh"); err != nil || status(t, resp) != 404 {
		t.Fatalf("no dist: %v %v", err, resp)
	}
}

func TestConcurrentWebAndCLIUpdates(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			if s := status(t, e.post(c, "/api/agents", fmt.Sprintf(`{"name":"web%d"}`, i))); s != 200 {
				t.Errorf("web add %d: %d", i, s)
			}
		}(i)
		go func(i int) {
			defer wg.Done()
			if _, err := e.store.AddAgent(testUserB, fmt.Sprintf("cli%d", i)); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	cfg, _ := e.store.Load()
	if len(cfg.Agents) != 3+20 {
		t.Fatalf("lost updates: %d agents", len(cfg.Agents))
	}
	deadline := time.Now().Add(3 * time.Second)
	for len(e.machines(c)) != 2+10 {
		if time.Now().After(deadline) {
			t.Fatalf("alice machines: %d", len(e.machines(c)))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Production acceptance findings: unknown /api routes need auth, probes of
// unknown (or other users') machines are audited, and HTTPS pages only allow wss.
func TestProbesAuditedAndRoutesHidden(t *testing.T) {
	e := newEnv(t, nil)
	anon := e.client()
	for _, p := range []string{"/api/nonexist", "/api/agents", "/api/machines/x/call"} {
		resp := e.get(anon, p)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("anonymous GET %s: %d, want 401", p, resp.StatusCode)
		}
	}
	c := e.login()
	resp := e.get(c, "/api/nonexist")
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("logged-in GET /api/nonexist: %d, want 404", resp.StatusCode)
	}
	resp = e.post(c, "/api/machines/ghost/call", `{"method":"session.kill","params":{"session":"tmux:x"}}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("call on unknown machine: %d", resp.StatusCode)
	}
	resp = e.do(c, "DELETE", "/api/agents/ghost", "", map[string]string{"Origin": e.srv.URL})
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("revoke unknown machine: %d", resp.StatusCode)
	}
	data, _ := os.ReadFile(e.store.AuditPath())
	for _, ev := range []string{`"event":"call"`, `"event":"agent_revoke"`} {
		found := false
		for _, line := range strings.Split(string(data), "\n") {
			if strings.Contains(line, ev) && strings.Contains(line, `"machine":"ghost"`) && strings.Contains(line, "unknown machine") {
				found = true
			}
		}
		if !found {
			t.Fatalf("no audit record %s for unknown machine:\n%s", ev, data)
		}
	}

	plain := e.get(e.client(), "/")
	plain.Body.Close()
	if !strings.Contains(plain.Header.Get("Content-Security-Policy"), "ws://") {
		t.Fatalf("plain HTTP CSP should allow ws://: %s", plain.Header.Get("Content-Security-Policy"))
	}
	tp, err := ParseTrustedProxies([]string{"127.0.0.1/32"})
	if err != nil {
		t.Fatal(err)
	}
	e2 := newEnv(t, func(o *Options) { o.TrustedProxies = tp })
	req, _ := http.NewRequest("GET", e2.srv.URL+"/", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	csp := resp.Header.Get("Content-Security-Policy")
	if strings.Contains(csp, "ws://") || !strings.Contains(csp, "wss://") {
		t.Fatalf("HTTPS CSP must allow only wss://: %s", csp)
	}
}
