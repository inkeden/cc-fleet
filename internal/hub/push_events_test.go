package hub

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"ccfleet/internal/proto"
	"testing/fstest"
)

// ---- helpers ----

// sendEvent delivers one TypeEvent frame from a fake agent.
func sendEvent(a *fakeAgent, ev proto.SessionEvent) {
	a.send(proto.Msg{Type: proto.TypeEvent, Event: &ev})
}

// getEvents fetches GET /api/events with an optional query.
func (e *env) getEvents(c *http.Client, query string) []proto.EventView {
	e.t.Helper()
	resp := e.get(c, "/api/events"+query)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		e.t.Fatalf("events: status %d", resp.StatusCode)
	}
	var out []proto.EventView
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		e.t.Fatal(err)
	}
	return out
}

// waitEvents polls GET /api/events until at least n rows are present.
func (e *env) waitEvents(c *http.Client, query string, n int) []proto.EventView {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		ev := e.getEvents(c, query)
		if len(ev) >= n {
			return ev
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("events %q never reached %d rows (have %d)", query, n, len(ev))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// testSubKeys returns a valid (p256dh, auth) pair so webpush-go can encrypt a
// payload for the fake endpoint.
func testSubKeys(t *testing.T) (string, string) {
	t.Helper()
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authBytes := make([]byte, 16)
	if _, err := rand.Read(authBytes); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes()),
		base64.RawURLEncoding.EncodeToString(authBytes)
}

// fakePush is an httptest push service that counts delivered notifications and
// answers with a configurable status code.
type fakePush struct {
	srv  *httptest.Server
	hits atomic.Int64
	code atomic.Int64 // status to return (default 201)
}

func newFakePush() *fakePush {
	fp := &fakePush{}
	fp.code.Store(http.StatusCreated)
	fp.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		fp.hits.Add(1)
		w.WriteHeader(int(fp.code.Load()))
	}))
	return fp
}

func (fp *fakePush) close() { fp.srv.Close() }

// subscribe registers a push subscription whose endpoint is the fake service.
func (e *env) subscribe(c *http.Client, endpoint, p256dh, auth string) int {
	e.t.Helper()
	body, _ := json.Marshal(proto.PushSubscription{Endpoint: endpoint, Keys: map[string]string{"p256dh": p256dh, "auth": auth}})
	return status(e.t, e.post(c, "/api/push/subscribe", string(body)))
}

// ---- events ----

func TestEventsIngestAndQuery(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	a := startAgent(e, e.token, []proto.Session{{ID: "tmux:work", Kind: "tmux", Name: "work"}}, nil)
	e.waitOnline(c, "m1", true)

	// Three events on one session, one on another.
	sendEvent(a, proto.SessionEvent{Session: "tmux:work", Agent: "claude", Type: proto.EventPrompt, Status: proto.StatusRunning, T: time.Now().UnixMilli()})
	sendEvent(a, proto.SessionEvent{Session: "tmux:work", Agent: "claude", Type: proto.EventNotification, Notif: "permission_prompt", Status: proto.StatusWaitingApproval, Command: "rm -rf /tmp/x", T: time.Now().UnixMilli()})
	sendEvent(a, proto.SessionEvent{Session: "tmux:work", Agent: "claude", Type: proto.EventStop, Status: proto.StatusWaitingInput, T: time.Now().UnixMilli()})
	sendEvent(a, proto.SessionEvent{Session: "tmux:other", Agent: "codex", Type: proto.EventTurnComplete, Status: proto.StatusWaitingInput, T: time.Now().UnixMilli()})

	all := e.waitEvents(c, "", 4)
	if len(all) != 4 {
		t.Fatalf("want 4 events, got %d", len(all))
	}
	// Newest first: the tmux:other turn_complete was last.
	if all[0].Session != "tmux:other" || all[0].Agent != "codex" {
		t.Errorf("newest first broken: %+v", all[0])
	}
	// Name resolved from the live session list, owner hidden for own query.
	for _, ev := range all {
		if ev.Session == "tmux:work" && ev.Name != "work" {
			t.Errorf("name not resolved: %+v", ev)
		}
		if ev.Owner != "" {
			t.Errorf("owner should be empty for own query: %+v", ev)
		}
	}
	// The permission_prompt carried its command.
	var perm *proto.EventView
	for i := range all {
		if all[i].Type == proto.EventNotification {
			perm = &all[i]
		}
	}
	if perm == nil || perm.Command != "rm -rf /tmp/x" || perm.Notif != "permission_prompt" {
		t.Errorf("permission event fields: %+v", perm)
	}

	// Filter by session.
	if ev := e.getEvents(c, "?session=tmux:other"); len(ev) != 1 || ev[0].Session != "tmux:other" {
		t.Errorf("session filter: %+v", ev)
	}
	// Filter by machine.
	if ev := e.getEvents(c, "?machine=m1"); len(ev) != 4 {
		t.Errorf("machine filter: %d", len(ev))
	}
	if ev := e.getEvents(c, "?machine=nope"); len(ev) != 0 {
		t.Errorf("unknown machine filter: %d", len(ev))
	}
	// limit + before paging.
	page1 := e.getEvents(c, "?limit=2")
	if len(page1) != 2 {
		t.Fatalf("limit=2: got %d", len(page1))
	}
	page2 := e.getEvents(c, "?limit=2&before="+itoa(page1[1].ID))
	if len(page2) != 2 {
		t.Fatalf("page2: got %d", len(page2))
	}
	if page2[0].ID >= page1[1].ID {
		t.Errorf("before paging not strict: %d >= %d", page2[0].ID, page1[1].ID)
	}
}

func TestEventsIsolationAndAdmin(t *testing.T) {
	e := newEnv(t, nil)
	alice := e.login()
	bob := e.loginAs(testUserB, testPasswordB)
	root := e.loginAs(adminUser, adminPassword)

	aa := startAgent(e, e.token, []proto.Session{{ID: "tmux:a", Kind: "tmux", Name: "a"}}, nil)
	ab := startAgentHost(e, e.tokenB, "host-bob", []proto.Session{{ID: "tmux:b", Kind: "tmux", Name: "b"}}, nil)
	e.waitOnline(alice, "m1", true)
	e.waitOnline(bob, "m1", true)

	sendEvent(aa, proto.SessionEvent{Session: "tmux:a", Agent: "claude", Type: proto.EventPrompt, T: time.Now().UnixMilli()})
	sendEvent(ab, proto.SessionEvent{Session: "tmux:b", Agent: "claude", Type: proto.EventPrompt, T: time.Now().UnixMilli()})

	a1 := e.waitEvents(alice, "", 1)
	b1 := e.waitEvents(bob, "", 1)
	// Each user sees only their own event.
	if len(a1) != 1 || a1[0].Session != "tmux:a" {
		t.Errorf("alice sees: %+v", a1)
	}
	if len(b1) != 1 || b1[0].Session != "tmux:b" {
		t.Errorf("bob sees: %+v", b1)
	}
	// A normal user naming another owner gets nothing (no leak).
	if ev := e.getEvents(alice, "?owner="+testUserB); len(ev) != 0 {
		t.Errorf("alice owner=bob leaked: %+v", ev)
	}
	// Admin can query cross-user and the owner is surfaced.
	rv := e.waitEvents(root, "?owner="+testUserB, 1)
	if len(rv) != 1 || rv[0].Session != "tmux:b" || rv[0].Owner != testUserB {
		t.Errorf("admin cross-user: %+v", rv)
	}
}

// ---- VAPID ----

func TestPushVapidStableAcrossRestart(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	resp := e.get(c, "/api/push/vapid")
	var vr proto.VapidResp
	json.NewDecoder(resp.Body).Decode(&vr)
	resp.Body.Close()
	if vr.PublicKey == "" {
		t.Fatal("vapid public key empty")
	}
	// A second hub on the same data dir reuses the stored key pair.
	h2, err := New(Options{DataDir: e.store.Dir, Logger: log.New(io.Discard, "", 0),
		Static: fstest.MapFS{"index.html": {Data: []byte("x")}}})
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	if h2.push.pubKey != vr.PublicKey {
		t.Errorf("vapid key not stable: %q vs %q", h2.push.pubKey, vr.PublicKey)
	}
	if h2.push.privKey != e.h.push.privKey {
		t.Error("vapid private key not stable across restart")
	}
}

func TestPushVapidEmptyWhenDisabled(t *testing.T) {
	off := false
	e := newEnv(t, func(o *Options) { o.Push = &off })
	c := e.login()
	resp := e.get(c, "/api/push/vapid")
	var vr proto.VapidResp
	json.NewDecoder(resp.Body).Decode(&vr)
	resp.Body.Close()
	if vr.PublicKey != "" {
		t.Errorf("push disabled: vapid should be empty, got %q", vr.PublicKey)
	}
}

// ---- subscribe / unsubscribe ----

func TestPushSubscribeUnsubscribe(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	p256dh, auth := testSubKeys(t)
	if s := e.subscribe(c, "https://push.example/ep1", p256dh, auth); s != http.StatusNoContent {
		t.Fatalf("subscribe status %d", s)
	}
	subs, err := e.h.db.listPushSubs(testUser)
	if err != nil || len(subs) != 1 || subs[0].endpoint != "https://push.example/ep1" {
		t.Fatalf("stored subs: %+v err %v", subs, err)
	}
	// Re-subscribing the same endpoint updates in place (still one row).
	if s := e.subscribe(c, "https://push.example/ep1", p256dh, auth); s != http.StatusNoContent {
		t.Fatalf("re-subscribe status %d", s)
	}
	if subs, _ := e.h.db.listPushSubs(testUser); len(subs) != 1 {
		t.Fatalf("duplicate endpoint stored twice: %d", len(subs))
	}
	// Missing keys are rejected.
	bad, _ := json.Marshal(proto.PushSubscription{Endpoint: "https://x/y"})
	if s := status(t, e.post(c, "/api/push/subscribe", string(bad))); s != http.StatusBadRequest {
		t.Errorf("subscribe without keys: status %d", s)
	}
	// Unsubscribe removes it.
	if s := status(t, e.post(c, "/api/push/unsubscribe", `{"endpoint":"https://push.example/ep1"}`)); s != http.StatusNoContent {
		t.Fatalf("unsubscribe status %d", s)
	}
	if subs, _ := e.h.db.listPushSubs(testUser); len(subs) != 0 {
		t.Fatalf("unsubscribe left %d rows", len(subs))
	}
}

// ---- push triggers ----

func TestPushTriggers(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	fp := newFakePush()
	defer fp.close()
	p256dh, auth := testSubKeys(t)
	if s := e.subscribe(c, fp.srv.URL+"/ep", p256dh, auth); s != http.StatusNoContent {
		t.Fatalf("subscribe status %d", s)
	}
	a := startAgent(e, e.token, []proto.Session{
		{ID: "tmux:perm", Kind: "tmux", Name: "perm"},
		{ID: "tmux:idle", Kind: "tmux", Name: "idle"},
		{ID: "tmux:end", Kind: "tmux", Name: "end"},
		{ID: "tmux:stop", Kind: "tmux", Name: "stop"},
	}, nil)
	e.waitOnline(c, "m1", true)

	waitHits := func(want int64) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for fp.hits.Load() < want {
			if time.Now().After(deadline) {
				t.Fatalf("push hits never reached %d (have %d)", want, fp.hits.Load())
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	// permission_prompt, idle_prompt and session_end each push once.
	sendEvent(a, proto.SessionEvent{Session: "tmux:perm", Agent: "claude", Type: proto.EventNotification, Notif: "permission_prompt", Command: "rm x", T: time.Now().UnixMilli()})
	waitHits(1)
	sendEvent(a, proto.SessionEvent{Session: "tmux:idle", Agent: "claude", Type: proto.EventNotification, Notif: "idle_prompt", Message: "your turn", T: time.Now().UnixMilli()})
	waitHits(2)
	sendEvent(a, proto.SessionEvent{Session: "tmux:end", Agent: "claude", Type: proto.EventSessionEnd, T: time.Now().UnixMilli()})
	waitHits(3)

	// A plain Stop must not push.
	sendEvent(a, proto.SessionEvent{Session: "tmux:stop", Agent: "claude", Type: proto.EventStop, T: time.Now().UnixMilli()})
	// Give it a chance to (wrongly) fire, then confirm still 3.
	time.Sleep(200 * time.Millisecond)
	if got := fp.hits.Load(); got != 3 {
		t.Fatalf("plain stop pushed: hits=%d", got)
	}
}

func TestPushThrottleAndDeadEndpointPrune(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	fp := newFakePush()
	defer fp.close()
	p256dh, auth := testSubKeys(t)
	if s := e.subscribe(c, fp.srv.URL+"/ep", p256dh, auth); s != http.StatusNoContent {
		t.Fatalf("subscribe status %d", s)
	}
	a := startAgent(e, e.token, []proto.Session{{ID: "tmux:s", Kind: "tmux", Name: "s"}}, nil)
	e.waitOnline(c, "m1", true)

	// Two permission_prompts for the same session within the window: merged.
	fp.code.Store(http.StatusGone) // 410 -> endpoint should be pruned
	sendEvent(a, proto.SessionEvent{Session: "tmux:s", Agent: "claude", Type: proto.EventNotification, Notif: "permission_prompt", Command: "a", T: time.Now().UnixMilli()})
	sendEvent(a, proto.SessionEvent{Session: "tmux:s", Agent: "claude", Type: proto.EventNotification, Notif: "permission_prompt", Command: "b", T: time.Now().UnixMilli()})

	// Wait until the first (and only) delivery happened and the dead endpoint
	// was pruned.
	deadline := time.Now().Add(5 * time.Second)
	for {
		subs, _ := e.h.db.listPushSubs(testUser)
		if len(subs) == 0 && fp.hits.Load() >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected one delivery and prune: hits=%d subs=%d", fp.hits.Load(), len(subs))
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := fp.hits.Load(); got != 1 {
		t.Fatalf("throttle failed: hits=%d (want 1)", got)
	}
}
