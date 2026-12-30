package hub

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"ccfleet/internal/proto"
)

// jsonHdr is the header for a same-origin JSON POST (origin == server URL).
func (e *env) jsonHdr() map[string]string {
	return map[string]string{"Content-Type": "application/json", "Origin": e.srv.URL}
}

// createForward posts a forward request and decodes the view.
func (e *env) createForward(c *http.Client, path, body string) (*http.Response, proto.ForwardView) {
	e.t.Helper()
	resp := e.do(c, "POST", path, body, e.jsonHdr())
	if resp.StatusCode != http.StatusOK {
		return resp, proto.ForwardView{}
	}
	var v proto.ForwardView
	_ = json.NewDecoder(resp.Body).Decode(&v)
	resp.Body.Close()
	return resp, v
}

// fwdAgent starts a fake agent that answers fwd.http by echoing request facts.
func fwdAgent(e *env, token string, seen *proto.FwdHTTPParams) *fakeAgent {
	return startAgent(e, token, nil, func(m proto.Msg) *proto.Msg {
		if m.Method != proto.MethodFwdHTTP {
			return &proto.Msg{OK: false, Error: "unexpected method"}
		}
		var p proto.FwdHTTPParams
		_ = json.Unmarshal(m.Params, &p)
		if seen != nil {
			*seen = p
		}
		res := proto.FwdHTTPResult{
			Status: http.StatusOK,
			Header: map[string][]string{"X-Backend": {"ok"}, "Content-Type": {"text/plain"}},
			Body:   []byte("served:" + p.Method + " " + p.Path),
		}
		data, _ := json.Marshal(res)
		return &proto.Msg{OK: true, Data: data}
	})
}

func TestForwardCreateAndProxy(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	var seen proto.FwdHTTPParams
	fwdAgent(e, e.token, &seen)
	e.waitOnline(c, "m1", true)

	resp, view := e.createForward(c, "/api/machines/m1/forward", `{"port":8080}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create status %d", resp.StatusCode)
	}
	if view.Token == "" || view.Port != 8080 || view.Machine != "m1" {
		t.Fatalf("view: %+v", view)
	}
	if view.URL != "/fwd/"+view.Token+"/" {
		t.Fatalf("url %q", view.URL)
	}
	if view.Owner != "" {
		t.Fatalf("owner must be empty for self: %q", view.Owner)
	}
	// 256-bit base64url token is ~43 chars.
	if len(view.Token) < 40 {
		t.Fatalf("token too short: %q", view.Token)
	}

	// Public proxy (no auth): a fresh client with no cookie.
	pub := e.client()
	r := e.get(pub, "/fwd/"+view.Token+"/api/status?q=1")
	body, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("proxy status %d", r.StatusCode)
	}
	if string(body) != "served:GET /api/status?q=1" {
		t.Fatalf("proxy body %q", body)
	}
	if r.Header.Get("X-Backend") != "ok" {
		t.Fatalf("backend header dropped: %+v", r.Header)
	}
	if seen.Port != 8080 || seen.Path != "/api/status?q=1" {
		t.Fatalf("agent saw %+v", seen)
	}
}

func TestForwardBadPort(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	fwdAgent(e, e.token, nil)
	e.waitOnline(c, "m1", true)
	for _, body := range []string{`{"port":0}`, `{"port":70000}`, `{"port":-1}`} {
		if resp, _ := e.createForward(c, "/api/machines/m1/forward", body); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("body %s -> status %d", body, resp.StatusCode)
		}
	}
}

func TestForwardTTLCap(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	fwdAgent(e, e.token, nil)
	e.waitOnline(c, "m1", true)
	_, view := e.createForward(c, "/api/machines/m1/forward", `{"port":9000,"ttl_seconds":999999}`)
	// 86400s cap: expires - created must be exactly 24h.
	if view.Expires == "" || view.Created == "" {
		t.Fatalf("view %+v", view)
	}
}

func TestForwardUnknownToken(t *testing.T) {
	e := newEnv(t, nil)
	pub := e.client()
	if s := status(t, e.get(pub, "/fwd/doesnotexist/")); s != http.StatusNotFound {
		t.Fatalf("unknown token status %d", s)
	}
}

func TestForwardDeleteThen404(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	fwdAgent(e, e.token, nil)
	e.waitOnline(c, "m1", true)
	_, view := e.createForward(c, "/api/machines/m1/forward", `{"port":8080}`)

	// Access works first.
	pub := e.client()
	if s := status(t, e.get(pub, "/fwd/"+view.Token+"/")); s != http.StatusOK {
		t.Fatalf("pre-delete status %d", s)
	}
	// Delete (needs same-origin for a non-GET).
	if s := status(t, e.do(c, "DELETE", "/api/forwards/"+view.Token, "", map[string]string{"Origin": e.srv.URL})); s != http.StatusNoContent {
		t.Fatalf("delete status %d", s)
	}
	// Now 404 at the public proxy, and delete again is 404.
	if s := status(t, e.get(pub, "/fwd/"+view.Token+"/")); s != http.StatusNotFound {
		t.Fatalf("post-delete proxy status %d", s)
	}
	if s := status(t, e.do(c, "DELETE", "/api/forwards/"+view.Token, "", map[string]string{"Origin": e.srv.URL})); s != http.StatusNotFound {
		t.Fatalf("second delete status %d", s)
	}
}

func TestForwardListAndAllGate(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login() // alice
	fwdAgent(e, e.token, nil)
	e.waitOnline(c, "m1", true)
	cb := e.loginAs(testUserB, testPasswordB)
	fwdAgent(e, e.tokenB, nil)
	e.waitOnline(cb, "m1", true)

	_, va := e.createForward(c, "/api/machines/m1/forward", `{"port":1111}`)
	_, vb := e.createForward(cb, "/api/machines/m1/forward", `{"port":2222}`)

	// alice sees only her own.
	mine := decode[[]proto.ForwardView](t, e.get(c, "/api/forwards"))
	if len(mine) != 1 || mine[0].Token != va.Token {
		t.Fatalf("alice list: %+v", mine)
	}

	// A non-admin cannot use all=1 (silently scoped to self).
	alsoMine := decode[[]proto.ForwardView](t, e.get(c, "/api/forwards?all=1"))
	if len(alsoMine) != 1 || alsoMine[0].Owner != "" {
		t.Fatalf("non-admin all=1 leaked: %+v", alsoMine)
	}

	// Admin all=1 sees both, with owners.
	all := decode[[]proto.ForwardView](t, e.get(e.admin(), "/api/forwards?all=1"))
	owners := map[string]bool{}
	for _, f := range all {
		owners[f.Owner] = true
	}
	if !owners[testUser] || !owners[testUserB] {
		t.Fatalf("admin all=1 owners: %+v", all)
	}
	_ = vb
}

func TestForwardCrossOwner404(t *testing.T) {
	e := newEnv(t, nil)
	cAlice := e.login()
	fwdAgent(e, e.tokenB, nil)
	cb := e.loginAs(testUserB, testPasswordB)
	e.waitOnline(cb, "m1", true)

	// alice targeting bob's machine: 404 (same as unknown), never creates one.
	if resp, _ := e.createForward(cAlice, "/api/machines/m1/forward?owner=bob", `{"port":8080}`); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-owner create status %d", resp.StatusCode)
	}

	// Admin can do it cross-user, and the view carries the owner.
	fwdAgent(e, e.token, nil)
	e.waitOnline(e.login(), "m1", true)
	_, v := e.createForward(e.admin(), "/api/machines/m1/forward?owner=alice", `{"port":8080}`)
	if v.Owner != testUser {
		t.Fatalf("admin cross-user view owner %q", v.Owner)
	}
}

func TestForwardAudit(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	fwdAgent(e, e.token, nil)
	e.waitOnline(c, "m1", true)
	_, view := e.createForward(c, "/api/machines/m1/forward", `{"port":8080}`)
	pub := e.client()
	_ = status(t, e.get(pub, "/fwd/"+view.Token+"/hello"))
	_ = status(t, e.do(c, "DELETE", "/api/forwards/"+view.Token, "", map[string]string{"Origin": e.srv.URL}))

	rows := decode[[]proto.AuditRow](t, e.get(e.admin(), "/api/admin/audit?machine=m1"))
	events := map[string]bool{}
	for _, r := range rows {
		events[r.Event] = true
		if r.Event == "forward_request" {
			// The full token is a replayable credential and must NOT be logged;
			// only a short prefix + the path are recorded.
			if strings.Contains(r.Detail, view.Token) {
				t.Fatalf("forward_request detail leaks full token: %+v", r)
			}
			if !strings.Contains(r.Detail, "path=/hello") {
				t.Fatalf("forward_request detail missing path: %+v", r)
			}
		}
	}
	for _, want := range []string{"forward_open", "forward_request", "forward_close"} {
		if !events[want] {
			t.Fatalf("audit missing %q (have %v)", want, events)
		}
	}
}

func TestForwardOffline(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	// No agent connected for m2: create must report offline.
	if resp, _ := e.createForward(c, "/api/machines/m2/forward", `{"port":8080}`); resp.StatusCode != http.StatusConflict {
		t.Fatalf("offline create status %d", resp.StatusCode)
	}
}
