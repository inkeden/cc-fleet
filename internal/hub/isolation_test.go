package hub

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"ccfleet/internal/proto"

	"github.com/gorilla/websocket"
)

// These tests pin down that no user's data reaches another user: across
// port-forward previews, ended logins, role changes, deleted and re-created
// accounts, push subscriptions and shared browsers.

// ---- helpers ----

// wsFrom dials a browser WebSocket path with c's login.
func (e *env) wsFrom(c *http.Client, path string) (*websocket.Conn, *http.Response, error) {
	d := websocket.Dialer{Jar: c.Jar, HandshakeTimeout: 3 * time.Second}
	return d.Dial(e.wsURL(path), http.Header{"Origin": {e.srv.URL}})
}

// ended reports whether ws is closed by the hub within d.
func ended(ws *websocket.Conn, d time.Duration) bool {
	_ = ws.SetReadDeadline(time.Now().Add(d))
	for {
		if _, _, err := ws.ReadMessage(); err != nil {
			ne, ok := err.(interface{ Timeout() bool })
			return !(ok && ne.Timeout())
		}
	}
}

// ageUser moves name's creation time into the past, so that re-creating the
// account within the same second is still a different account.
func (e *env) ageUser(name string) {
	e.t.Helper()
	if _, _, err := e.store.Update(func(c *Config) error {
		c.Users[c.userIndex(name)].Created -= 1000
		return nil
	}); err != nil {
		e.t.Fatal(err)
	}
	e.h.maybeReload()
}

func (e *env) pushSubs(user string) int {
	e.t.Helper()
	subs, err := e.h.db.listPushSubs(user)
	if err != nil {
		e.t.Fatal(err)
	}
	return len(subs)
}

func adminUpdate(e *env, ca *http.Client, name, body string) {
	e.t.Helper()
	if s := status(e.t, e.post(ca, "/api/admin/users/"+name, body)); s != 200 {
		e.t.Fatalf("update %s: %d", name, s)
	}
}

// ---- 1: a previewed page must not act with the viewer's login ----

func TestForwardPageIsSandboxed(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	startAgent(e, e.token, nil, func(m proto.Msg) *proto.Msg {
		data, _ := json.Marshal(proto.FwdHTTPResult{Status: 200, Body: []byte("<script src=x.js></script>"), Header: map[string][]string{
			"Content-Type":                     {"text/html"},
			"Set-Cookie":                       {CookieName + "=evil; Path=/", "app=1; Path=/; Domain=127.0.0.1; HttpOnly"},
			"Service-Worker-Allowed":           {"/"},
			"Clear-Site-Data":                  {`"*"`},
			"Nel":                              {"{}"},
			"Report-To":                        {"{}"},
			"Cache-Control":                    {"public, max-age=9999"},
			"Access-Control-Allow-Origin":      {"https://evil.example"},
			"Access-Control-Allow-Credentials": {"true"},
		}})
		return &proto.Msg{OK: true, Data: data}
	})
	e.waitOnline(c, "m1", true)
	_, v := e.createForward(c, "/api/machines/m1/forward", `{"port":8080}`)

	for _, path := range []string{v.URL, "/fwd/unknown-token/"} {
		r := e.get(e.client(), path)
		status(t, r)
		boxed := false
		for _, p := range r.Header.Values("Content-Security-Policy") {
			if strings.Contains(p, "allow-same-origin") {
				t.Errorf("%s: sandbox grants the hub's origin: %q", path, p)
			}
			boxed = boxed || strings.Contains(p, "sandbox")
		}
		if !boxed {
			t.Errorf("%s: response is not sandboxed", path)
		}
		if cc := r.Header.Values("Cache-Control"); len(cc) != 1 || cc[0] != "no-store" {
			t.Errorf("%s: Cache-Control %q", path, cc)
		}
	}
	r := e.get(e.client(), v.URL)
	status(t, r)
	for _, k := range []string{"Service-Worker-Allowed", "Clear-Site-Data", "Nel", "Report-To", "Access-Control-Allow-Credentials"} {
		if r.Header.Get(k) != "" {
			t.Errorf("backend header %s passed through", k)
		}
	}
	if got := r.Header.Values("Access-Control-Allow-Origin"); len(got) != 1 || got[0] != "*" {
		t.Errorf("Access-Control-Allow-Origin %q", got)
	}
	cookies := r.Cookies()
	if len(cookies) != 1 || cookies[0].Name != "app" || cookies[0].Path != v.URL || cookies[0].Domain != "" || !cookies[0].HttpOnly {
		t.Errorf("cookies not confined to the forward: %+v", cookies)
	}
	// Such a page must never become a service worker of the hub's origin.
	if s := status(t, e.do(e.client(), "GET", v.URL+"sw.js", "", map[string]string{"Service-Worker": "script"})); s != 403 {
		t.Errorf("service worker script: %d", s)
	}
}

// ---- 2: spectating ends with the login ----

func TestWatchEndsWithLogin(t *testing.T) {
	const other = "carol"
	for name, end := range map[string]func(e *env, c, ca *http.Client){
		"logout":  func(e *env, c, _ *http.Client) { status(e.t, e.post(c, "/api/logout", `{}`)) },
		"disable": func(e *env, _, ca *http.Client) { adminUpdate(e, ca, other, `{"disabled":true}`) },
		"password": func(e *env, _, ca *http.Client) {
			adminUpdate(e, ca, other, `{"new_password":"another-password-1"}`)
		},
		"demote": func(e *env, _, ca *http.Client) { adminUpdate(e, ca, other, `{"role":"user"}`) },
		"delete": func(e *env, _, ca *http.Client) {
			status(e.t, e.do(ca, "DELETE", "/api/admin/users/"+other, "", nil))
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, nil)
			if err := e.store.AddUserRole(other, "carols-password-1", proto.RoleAdmin); err != nil {
				t.Fatal(err)
			}
			e.h.maybeReload()
			c, ca := e.loginAs(other, "carols-password-1"), e.admin()
			startAgent(e, e.token, nil, nil)
			e.waitOnline(e.login(), "m1", true)
			ws, _, err := e.wsFrom(c, "/ws/watch?owner=alice&machine=m1&session=tmux:a")
			if err != nil {
				t.Fatal(err)
			}
			defer ws.Close()
			time.Sleep(50 * time.Millisecond)
			end(e, c, ca)
			if !ended(ws, time.Second) {
				t.Fatal("still spectating after the login ended")
			}
		})
	}
}

// ---- 3: demoting an administrator closes what they had open ----

func TestDemotionEndsCrossUserStreams(t *testing.T) {
	e := newEnv(t, nil)
	if err := e.store.AddUserRole("carol", "carols-password-1", proto.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	e.h.maybeReload()
	c, ca := e.loginAs("carol", "carols-password-1"), e.admin()
	a := startAgent(e, e.token, nil, func(proto.Msg) *proto.Msg { return &proto.Msg{OK: true, Data: json.RawMessage(`{}`)} })
	e.waitOnline(e.login(), "m1", true)
	_, v := e.createForward(c, "/api/machines/m1/forward?owner=alice", `{"port":8080}`)
	var open []*websocket.Conn
	for _, p := range []string{
		"/ws/term?owner=alice&machine=m1&session=tmux:a",
		"/ws/vnc?owner=alice&machine=m1",
		"/ws/tail?owner=alice&machine=m1&path=/x&follow=1",
	} {
		ws, _, err := e.wsFrom(c, p)
		if err != nil {
			t.Fatal(err)
		}
		defer ws.Close()
		open = append(open, ws)
	}
	a.next(proto.TypeReq)
	adminUpdate(e, ca, "carol", `{"role":"user"}`)
	for i, ws := range open {
		if !ended(ws, time.Second) {
			t.Errorf("stream %d survives the demotion", i)
		}
	}
	if s := status(t, e.get(e.client(), v.URL)); s != 404 {
		t.Errorf("forward made as administrator survives the demotion: %d", s)
	}
}

// ---- 4: a re-created account starts empty ----

func TestRecreatedUserSeesNothingOld(t *testing.T) {
	for name, recreate := range map[string]func(e *env) *env{
		"web": func(e *env) *env {
			ca := e.admin()
			if s := status(e.t, e.do(ca, "DELETE", "/api/admin/users/alice", "", nil)); s != 204 {
				e.t.Fatalf("delete: %d", s)
			}
			if s := status(e.t, e.post(ca, "/api/admin/users", `{"name":"alice","new_password":"correct-horse-battery"}`)); s != 200 {
				e.t.Fatalf("create: %d", s)
			}
			return e
		},
		"cli in one reload": func(e *env) *env {
			e.h.writeMu.Lock() // keep the reload loop from seeing the deletion alone
			_, err := e.store.DelUser(testUser)
			if err == nil {
				err = e.store.AddUser(testUser, testPassword)
			}
			e.h.writeMu.Unlock()
			if err != nil {
				e.t.Fatal(err)
			}
			e.h.maybeReload()
			return e
		},
		"cli while hub is down": func(e *env) *env {
			e.srv.CloseClientConnections()
			e.h.Close()
			if _, err := e.store.DelUser(testUser); err != nil {
				e.t.Fatal(err)
			}
			if err := e.store.AddUser(testUser, testPassword); err != nil {
				e.t.Fatal(err)
			}
			return newEnvAt(e.t, e.store.Dir)
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, nil)
			e.ageUser(testUser)
			fp := newFakePush()
			defer fp.close()
			c := e.login()
			p, k := testSubKeys(t)
			if s := e.subscribe(c, fp.srv.URL, p, k); s != 204 {
				t.Fatalf("subscribe: %d", s)
			}
			a := startAgent(e, e.token, nil, nil)
			b := startAgent(e, e.tokenB, nil, nil)
			cb := e.loginAs(testUserB, testPasswordB)
			e.waitOnline(c, "m1", true)
			e.waitOnline(cb, "m1", true)
			sendEvent(b, proto.SessionEvent{ID: "b1", Session: "tmux:b", Type: proto.EventStop, T: time.Now().UnixMilli()})
			sendEvent(a, proto.SessionEvent{ID: "a1", Session: "tmux:a", Type: proto.EventStop, Message: "old secret", T: time.Now().UnixMilli()})
			sendRec(a, "tmux:a", proto.RecEvent{T: time.Now().UnixMilli(), Dir: "o", Data: []byte("old secret")})
			e.waitEvents(c, "", 1)
			e.waitEvents(cb, "", 1)
			_, fwd := e.createForward(c, "/api/machines/m1/forward", `{"port":8080}`)

			e = recreate(e)
			c, ca := e.login(), e.admin()
			if ev := e.getEvents(c, ""); len(ev) != 0 {
				t.Errorf("new alice sees the old account's events: %+v", ev)
			}
			if n := e.pushSubs(testUser); n != 0 {
				t.Errorf("the old account's browser still gets notifications (%d)", n)
			}
			if s := status(t, e.get(e.client(), fwd.URL)); s != 404 {
				t.Errorf("old forward still answers: %d", s)
			}
			if r := decode[[]proto.RecordingView](t, e.get(ca, "/api/admin/recordings?owner=alice")); len(r) != 0 {
				t.Errorf("old recordings filed under the new account: %+v", r)
			}
			// Nothing is lost: an administrator still finds the old data.
			var kept int
			for _, ev := range e.getEvents(ca, "?all=1") {
				if strings.HasPrefix(ev.Owner, "alice#deleted-") {
					kept++
				}
			}
			if kept != 1 {
				t.Errorf("old events kept for administrators: %d, want 1", kept)
			}
			var recs int
			for _, r := range decode[[]proto.RecordingView](t, e.get(ca, "/api/admin/recordings")) {
				if strings.HasPrefix(r.Owner, "alice#deleted-") {
					recs++
					if s := status(t, e.get(ca, "/api/admin/recordings/"+itoa(r.ID)+"/cast")); s != 200 {
						t.Errorf("archived recording unreadable: %d", s)
					}
				}
			}
			if recs != 1 {
				t.Errorf("old recordings kept for administrators: %d, want 1", recs)
			}
			// Bob is untouched.
			if ev := e.getEvents(e.loginAs(testUserB, testPasswordB), ""); len(ev) != 1 {
				t.Errorf("bob's events changed: %+v", ev)
			}
		})
	}
}

// Restarting the hub, or upgrading a data dir written before accounts were
// tracked, must not touch anybody's data.
func TestRestartKeepsData(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	a := startAgent(e, e.token, nil, nil)
	e.waitOnline(c, "m1", true)
	sendEvent(a, proto.SessionEvent{ID: "a1", Session: "tmux:a", Type: proto.EventStop, T: time.Now().UnixMilli()})
	e.waitEvents(c, "", 1)
	if err := e.h.db.upsertPushSub("gone-user", "", "https://push.example/x", "k", "a"); err != nil {
		t.Fatal(err)
	}
	if err := e.h.db.upsertPushSub(testUser, "", "https://push.example/alice", "k", "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.h.db.sql.Exec(`DELETE FROM meta WHERE key LIKE 'user%' AND key<>'x'`); err != nil {
		t.Fatal(err)
	}
	e.h.Close()
	for i := 0; i < 2; i++ {
		e = newEnvAt(t, e.store.Dir)
		if ev := e.getEvents(e.login(), ""); len(ev) != 1 {
			t.Fatalf("restart %d: events %+v", i, ev)
		}
		if e.pushSubs(testUser) != 1 || e.pushSubs("gone-user") != 0 {
			t.Fatalf("restart %d: push subscriptions alice=%d gone=%d", i, e.pushSubs(testUser), e.pushSubs("gone-user"))
		}
		e.h.Close()
	}
}

// ---- 5, 13: notifications follow the login ----

func TestPushEndsWithLogin(t *testing.T) {
	e := newEnv(t, nil)
	ca := e.admin()
	p, k := testSubKeys(t)
	sub := func(c *http.Client, ep string) {
		t.Helper()
		if s := e.subscribe(c, "https://push.example/"+ep, p, k); s != 204 {
			t.Fatalf("subscribe: %d", s)
		}
	}
	c1, c2 := e.login(), e.login()
	sub(c1, "one")
	sub(c2, "two")
	// Bob cannot remove Alice's subscription.
	cb := e.loginAs(testUserB, testPasswordB)
	status(t, e.post(cb, "/api/push/unsubscribe", `{"endpoint":"https://push.example/one"}`))
	if n := e.pushSubs(testUser); n != 2 {
		t.Fatalf("bob removed alice's subscription (%d left)", n)
	}
	// Logging out one browser silences that browser only.
	status(t, e.post(c1, "/api/logout", `{}`))
	if n := e.pushSubs(testUser); n != 1 {
		t.Fatalf("after logout: %d subscriptions, want 1", n)
	}
	// Changing the password keeps the browser that did it.
	c3 := e.login()
	sub(c3, "three")
	if s := status(t, e.post(c2, "/api/password", `{"old_password":"`+testPassword+`","new_password":"brand-new-password-9"}`)); s != 204 {
		t.Fatalf("password: %d", s)
	}
	if n := e.pushSubs(testUser); n != 1 {
		t.Fatalf("after password change: %d subscriptions, want 1", n)
	}
	adminUpdate(e, ca, testUser, `{"disabled":true}`)
	if n := e.pushSubs(testUser); n != 0 {
		t.Fatalf("after disabling: %d subscriptions", n)
	}
}

func TestRespondChecksAccount(t *testing.T) {
	e := newEnv(t, nil)
	cb := e.loginAs(testUserB, testPasswordB)
	sent := make(chan struct{}, 4)
	startAgent(e, e.tokenB, []proto.Session{{ID: "tmux:a", Status: proto.StatusWaitingApproval}}, func(m proto.Msg) *proto.Msg {
		if m.Method == proto.MethodSessionSend {
			sent <- struct{}{}
		}
		return &proto.Msg{OK: true}
	})
	e.waitOnline(cb, "m1", true)
	time.Sleep(50 * time.Millisecond)
	// Alice's notification tapped in a browser where Bob is logged in.
	if s := status(t, e.post(cb, "/api/machines/m1/respond", `{"session":"tmux:a","action":"approve","user":"alice"}`)); s != 409 {
		t.Errorf("answering for another account: %d", s)
	}
	if len(sent) != 0 {
		t.Error("alice's answer reached bob's machine")
	}
	if s := status(t, e.post(cb, "/api/machines/m1/respond", `{"session":"tmux:a","action":"approve","user":"bob"}`)); s != 200 {
		t.Errorf("own answer: %d", s)
	}
}

// ---- 8: a page left open by the previous account ----

func TestStalePageRejected(t *testing.T) {
	e := newEnv(t, nil)
	cb := e.loginAs(testUserB, testPasswordB)
	startAgent(e, e.tokenB, nil, identityHandler("bob-m1"))
	e.waitOnline(cb, "m1", true)
	body := `{"method":"session.kill","params":{"session":"tmux:a"}}`
	call := func(as string) int {
		return status(t, e.do(cb, "POST", "/api/machines/m1/call", body, map[string]string{"Content-Type": "application/json", "X-Ccf-User": as}))
	}
	if s := call("alice"); s != 409 {
		t.Errorf("alice's page acting as bob: %d", s)
	}
	if s := call("bob"); s != 200 {
		t.Errorf("bob's page: %d", s)
	}
	if ws, resp, err := e.wsFrom(cb, "/ws/term?machine=m1&session=tmux:a&as=alice"); err == nil {
		ws.Close()
		t.Error("alice's page opened bob's terminal")
	} else if resp == nil || resp.StatusCode != 409 {
		t.Errorf("stale terminal: %v", resp)
	}
}

// ---- 11: a forward belongs to one registered machine ----

func TestForwardEndsWithMachineAndOwner(t *testing.T) {
	for name, end := range map[string]func(e *env, c *http.Client){
		"machine re-added": func(e *env, c *http.Client) {
			if err := e.store.RevokeAgent(testUser, "m1"); err != nil {
				e.t.Fatal(err)
			}
			tok, err := e.store.AddAgent(testUser, "m1")
			if err != nil {
				e.t.Fatal(err)
			}
			e.h.maybeReload()
			fwdAgent(e, tok, nil)
			e.waitOnline(c, "m1", true)
		},
		"owner disabled": func(e *env, _ *http.Client) { adminUpdate(e, e.admin(), testUser, `{"disabled":true}`) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, nil)
			c := e.login()
			fwdAgent(e, e.token, nil)
			e.waitOnline(c, "m1", true)
			_, v := e.createForward(c, "/api/machines/m1/forward", `{"port":8080}`)
			if s := status(t, e.get(e.client(), v.URL)); s != 200 {
				t.Fatalf("before: %d", s)
			}
			end(e, c)
			if s := status(t, e.get(e.client(), v.URL)); s != 404 {
				t.Fatalf("old link still answers: %d", s)
			}
		})
	}
}

// ---- 12: sessions whose names look alike on disk ----

func TestRecordingsOfSimilarNamesStaySeparate(t *testing.T) {
	e := newEnv(t, nil)
	c, ca := e.login(), e.admin()
	a := startAgent(e, e.token, nil, nil)
	e.waitOnline(c, "m1", true)
	now := time.Now().UnixMilli()
	want := map[string]string{"tmux:中文": "chinese-content", "tmux:日本": "japanese-content"}
	for s, text := range want {
		sendRec(a, s, proto.RecEvent{T: now, Dir: "o", Data: []byte(text)})
	}
	time.Sleep(100 * time.Millisecond)
	a.ws.Close()
	e.waitOnline(c, "m1", false)
	recs := decode[[]proto.RecordingView](t, e.get(ca, "/api/admin/recordings?owner=alice"))
	if len(recs) != 2 {
		t.Fatalf("recordings: %+v", recs)
	}
	for _, r := range recs {
		resp := e.get(ca, "/api/admin/recordings/"+itoa(r.ID)+"/cast")
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		for s, text := range want {
			if has := strings.Contains(string(b), text); has != (s == r.Session) {
				t.Errorf("recording of %s: contains %q = %v", r.Session, text, has)
			}
		}
	}
}

// ---- every user-facing route, with two users owning a machine "m1" ----

// routeChecks lists every route an ordinary user can reach and how alice tries
// to use it against bob. A route missing here fails the test, so new endpoints
// cannot be added without deciding how they are isolated.
var routeChecks = map[string]string{
	"POST /api/login":                   "public",
	"GET /ws/agent":                     "machine token",
	"GET /dl/{file}":                    "public files",
	"/dl/":                              "public files",
	"/fwd/{token}/{path...}":            "forward token",
	"/api/":                             "unknown route",
	"/":                                 "static files",
	"POST /api/logout":                  "own login",
	"GET /api/me":                       "own login",
	"POST /api/password":                "own login",
	"GET /api/push/vapid":               "no user data",
	"POST /api/activity":                "written as caller",
	"POST /api/agents":                  "checked",
	"GET /api/machines":                 "checked",
	"DELETE /api/agents/{name}":         "checked",
	"POST /api/machines/{name}/call":    "checked",
	"POST /api/machines/{name}/respond": "checked",
	"POST /api/machines/{name}/forward": "checked",
	"GET /api/forwards":                 "checked",
	"DELETE /api/forwards/{token}":      "checked",
	"GET /api/events":                   "checked",
	"POST /api/push/subscribe":          "TestPushEndsWithLogin",
	"POST /api/push/unsubscribe":        "TestPushEndsWithLogin",
	"GET /ws/term":                      "checked",
	"GET /ws/vnc":                       "checked",
	"GET /ws/tail":                      "checked",
}

func TestEveryRouteIsolated(t *testing.T) {
	src, err := os.ReadFile("hub.go")
	if err != nil {
		t.Fatal(err)
	}
	var adminRoutes []string
	seen := map[string]bool{}
	for _, m := range regexp.MustCompile(`mux\.Handle(?:Func)?\("([^"]+)", ?(h\.requireAdmin)?`).FindAllStringSubmatch(string(src), -1) {
		seen[m[1]] = true
		if m[2] != "" {
			adminRoutes = append(adminRoutes, m[1])
		} else if routeChecks[m[1]] == "" {
			t.Errorf("route %q has no isolation check", m[1])
		}
	}
	for r := range routeChecks {
		if !seen[r] {
			t.Errorf("route %q no longer exists", r)
		}
	}
	if len(adminRoutes) < 14 {
		t.Fatalf("only %d administrator routes found", len(adminRoutes))
	}

	e := newEnv(t, nil)
	tokBOnly, err := e.store.AddAgent(testUserB, "bonly")
	if err != nil {
		t.Fatal(err)
	}
	e.h.maybeReload()
	ca, cb := e.login(), e.loginAs(testUserB, testPasswordB)
	reached := make(chan string, 100) // requests that got to bob's machines
	bob := func(m proto.Msg) *proto.Msg {
		if m.Method != proto.MethodRecordConfig {
			reached <- m.Method
		}
		return &proto.Msg{OK: true, Data: json.RawMessage(`{}`)}
	}
	sess := []proto.Session{{ID: "tmux:bobs", Name: "bobs", Status: proto.StatusWaitingApproval}}
	startAgent(e, e.token, nil, identityHandler("alice"))
	bm1 := startAgentHost(e, e.tokenB, "bob-host", sess, bob)
	bonly := startAgentHost(e, tokBOnly, "bob-host", sess, bob)
	e.waitOnline(ca, "m1", true)
	e.waitOnline(cb, "m1", true)
	e.waitOnline(cb, "bonly", true)
	sendEvent(bm1, proto.SessionEvent{ID: "x", Session: "tmux:bobs", Type: proto.EventStop, Message: "bob-secret", T: time.Now().UnixMilli()})
	e.waitEvents(cb, "", 1)
	_, bfwd := e.createForward(cb, "/api/machines/bonly/forward", `{"port":9}`)
	bm1.next(proto.TypeEventAck) // the only frame bob's machines are due

	fetch := func(method, path, body string) (int, string) {
		return readBody(t, e.do(ca, method, path, body, e.jsonHdr()))
	}
	// Lists never show bob, whatever the query says.
	for _, p := range []string{"/api/machines", "/api/forwards", "/api/events"} {
		for _, q := range []string{"", "?all=1", "?owner=bob", "?all=1&owner=bob"} {
			if code, body := fetch("GET", p+q, ""); code != 200 || strings.Contains(body, "bob") || strings.Contains(body, bfwd.Token) {
				t.Errorf("GET %s%s: %d %s", p, q, code, body)
			}
		}
	}
	// Bob's machine answers exactly like one that does not exist.
	actions := []struct{ method, path, body string }{
		{"POST", "/api/machines/%s/call%s", `{"method":"session.kill","params":{"session":"tmux:bobs"}}`},
		{"POST", "/api/machines/%s/respond%s", `{"session":"tmux:bobs","action":"approve"}`},
		{"POST", "/api/machines/%s/forward%s", `{"port":8080}`},
	}
	fill := func(tpl, name, q string) string {
		return strings.Replace(strings.Replace(tpl, "%s", name, 1), "%s", q, 1)
	}
	for _, a := range actions {
		for _, q := range []string{"", "?owner=bob"} {
			c1, b1 := fetch(a.method, fill(a.path, "bonly", q), a.body)
			c2, b2 := fetch(a.method, fill(a.path, "nosuch", q), a.body)
			if c1 != 404 || c1 != c2 || b1 != b2 {
				t.Errorf("%s: bob's %d %s, unknown %d %s", a.path+q, c1, b1, c2, b2)
			}
		}
		if code, _ := fetch(a.method, fill(a.path, "m1", "?owner=bob"), a.body); code != 404 {
			t.Errorf("%s on bob's m1: %d", a.path, code)
		}
	}
	if code, _ := fetch("DELETE", "/api/agents/bonly", ""); code != 404 {
		t.Errorf("revoking bob's machine: %d", code)
	}
	if code, _ := fetch("DELETE", "/api/forwards/"+bfwd.Token, ""); code != 404 {
		t.Errorf("deleting bob's forward: %d", code)
	}
	for _, p := range []string{"/ws/term?session=tmux:bobs&", "/ws/vnc?", "/ws/tail?path=/etc/hosts&"} {
		for _, q := range []string{"machine=bonly", "machine=bonly&owner=bob", "machine=m1&owner=bob"} {
			ws, _, err := e.wsFrom(ca, p+q)
			if err != nil {
				t.Fatal(err)
			}
			if ctl := readExit(t, ws); ctl.Error != "unknown machine" {
				t.Errorf("%s%s: %+v", p, q, ctl)
			}
			ws.Close()
		}
	}
	// The same machine name can be registered by both users independently.
	if code, _ := fetch("POST", "/api/agents", `{"name":"bonly"}`); code != 200 {
		t.Errorf("registering own bonly: %d", code)
	}
	// Administrator routes look like unknown routes.
	_, unknown := fetch("GET", "/api/nosuch", "")
	for _, r := range adminRoutes {
		method, path, _ := strings.Cut(r, " ")
		path = strings.NewReplacer("{name}", "bob", "{owner}", "bob", "{id}", "1").Replace(path)
		if code, body := fetch(method, path, `{}`); code != 404 || body != unknown {
			t.Errorf("%s: %d %s", r, code, body)
		}
	}
	if len(reached) != 0 {
		t.Errorf("alice's requests reached bob's machines: %s", <-reached)
	}
	for _, a := range []*fakeAgent{bm1, bonly} {
		if len(a.frames) != 0 || a.waitClosed(50*time.Millisecond) {
			t.Error("alice's requests disturbed bob's machine")
		}
	}
}
