package hub

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"ccfleet/internal/proto"

	"github.com/gorilla/websocket"
)

// admin logs in as the dedicated admin user.
func (e *env) admin() *http.Client { return e.loginAs(adminUser, adminPassword) }

// newEnvAt starts a hub on an existing data dir (users/machines already set up)
// and returns the env, mirroring newEnv's server wiring.
func newEnvAt(t *testing.T, dir string) *env {
	t.Helper()
	st, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	h, err := New(Options{
		DataDir:        dir,
		CallTimeout:    300 * time.Millisecond,
		ReadTimeout:    2 * time.Second,
		PingInterval:   300 * time.Millisecond,
		ReloadInterval: 50 * time.Millisecond,
		HelloTimeout:   2 * time.Second,
		LoginFailDelay: 10 * time.Millisecond,
		Static:         fstest.MapFS{"index.html": {Data: []byte("<!doctype html><title>t</title>")}},
		Logger:         log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h.Handler())
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
		h.Close()
	})
	return &env{t: t, h: h, srv: srv, store: st}
}

func decode[T any](t *testing.T, resp *http.Response) T {
	t.Helper()
	var v T
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatalf("decode: %v", err)
	}
	resp.Body.Close()
	return v
}

// ---- roles & non-admin 404 ----

func TestRoleAndAdminGate(t *testing.T) {
	e := newEnv(t, nil)
	// /api/me reports the role.
	me := decode[proto.MeResp](t, e.get(e.login(), "/api/me"))
	if me.Role != proto.RoleUser {
		t.Fatalf("alice role = %q, want user", me.Role)
	}
	ca := e.admin()
	me = decode[proto.MeResp](t, e.get(ca, "/api/me"))
	if me.Role != proto.RoleAdmin {
		t.Fatalf("root role = %q, want admin", me.Role)
	}

	// Non-admin gets 404 on every admin route, identical to an unknown route.
	c := e.login()
	unknown := status(t, e.get(c, "/api/does-not-exist"))
	for _, p := range []string{"/api/admin/users", "/api/admin/machines", "/api/admin/audit",
		"/api/admin/activity", "/api/admin/recordings", "/api/admin/storage"} {
		if s := status(t, e.get(c, p)); s != unknown || s != http.StatusNotFound {
			t.Fatalf("non-admin %s: status %d (unknown route gives %d)", p, s, unknown)
		}
	}
	// Admin can reach them.
	if s := status(t, e.get(ca, "/api/admin/users")); s != 200 {
		t.Fatalf("admin users: %d", s)
	}
}

// ---- admin user management ----

func TestAdminUserCRUD(t *testing.T) {
	e := newEnv(t, nil)
	ca := e.admin()

	// Create a user with a random password.
	resp := e.post(ca, "/api/admin/users", `{"name":"carol","role":"user","random":true}`)
	if resp.StatusCode != 200 {
		t.Fatalf("create carol: %d", resp.StatusCode)
	}
	created := decode[proto.AdminUserCreated](t, resp)
	if created.Name != "carol" || len(created.Password) < 12 {
		t.Fatalf("created: %+v", created)
	}
	// The password works for login.
	e.loginAs("carol", created.Password)

	// Duplicate name -> 409, invalid name -> 400.
	if s := status(t, e.post(ca, "/api/admin/users", `{"name":"carol","random":true}`)); s != 409 {
		t.Fatalf("dup: %d", s)
	}
	if s := status(t, e.post(ca, "/api/admin/users", `{"name":"Bad Name","random":true}`)); s != 400 {
		t.Fatalf("bad name: %d", s)
	}

	// Promote carol to admin, then disable, then reset password.
	if s := status(t, e.post(ca, "/api/admin/users/carol", `{"role":"admin"}`)); s != 200 {
		t.Fatalf("promote: %d", s)
	}
	if s := status(t, e.post(ca, "/api/admin/users/carol", `{"new_password":"carol-new-password-9"}`)); s != 200 {
		t.Fatalf("reset pw: %d", s)
	}
	e.loginAs("carol", "carol-new-password-9")
	dis := true
	body, _ := json.Marshal(proto.AdminUserReq{Disabled: &dis})
	if s := status(t, e.post(ca, "/api/admin/users/carol", string(body))); s != 200 {
		t.Fatalf("disable: %d", s)
	}
	// Disabled user cannot log in (same 401 as a wrong password).
	r := e.post(e.client(), "/api/login", loginBody("carol", "carol-new-password-9"))
	if r.StatusCode != 401 {
		t.Fatalf("disabled login: %d", r.StatusCode)
	}
	r.Body.Close()

	// The users listing reflects role/disabled and sorts by name.
	users := decode[[]proto.AdminUserView](t, e.get(ca, "/api/admin/users"))
	var carol *proto.AdminUserView
	for i := range users {
		if users[i].Name == "carol" {
			carol = &users[i]
		}
	}
	if carol == nil || carol.Role != proto.RoleAdmin || !carol.Disabled {
		t.Fatalf("carol view: %+v", carol)
	}

	// Delete carol.
	if s := status(t, e.do(ca, "DELETE", "/api/admin/users/carol", "", nil)); s != 204 {
		t.Fatalf("delete carol: %d", s)
	}
}

func TestAdminLastAdminProtected(t *testing.T) {
	e := newEnv(t, nil)
	ca := e.admin()
	// root is the only admin; demoting, disabling or deleting it is refused.
	if s := status(t, e.post(ca, "/api/admin/users/"+adminUser, `{"role":"user"}`)); s != 409 {
		t.Fatalf("demote last admin: %d", s)
	}
	dis := true
	body, _ := json.Marshal(proto.AdminUserReq{Disabled: &dis})
	if s := status(t, e.post(ca, "/api/admin/users/"+adminUser, string(body))); s != 409 {
		t.Fatalf("disable last admin: %d", s)
	}
	if s := status(t, e.do(ca, "DELETE", "/api/admin/users/"+adminUser, "", nil)); s != 409 {
		t.Fatalf("delete last admin: %d", s)
	}
	// Store-level invariant too.
	if _, err := e.store.DelUser(adminUser); err == nil {
		t.Fatal("store allowed deleting the last admin")
	}
	if err := e.store.SetUserRole(adminUser, proto.RoleUser); err == nil {
		t.Fatal("store allowed demoting the last admin")
	}
}

// ---- cross-user control ----

func TestAdminCrossUser(t *testing.T) {
	e := newEnv(t, nil)
	ca := e.admin()
	cAlice := e.login()
	// alice's machine m1 is online.
	a := startAgent(e, e.token, []proto.Session{{ID: "tmux:a", Kind: "tmux", Name: "a"}},
		func(m proto.Msg) *proto.Msg { return &proto.Msg{OK: true, Data: json.RawMessage(`{}`)} })
	e.waitOnline(cAlice, "m1", true)

	// Admin lists all machines with owner via ?all=1.
	all := decode[[]proto.AdminMachineView](t, e.get(ca, "/api/machines?all=1"))
	owners := map[string]bool{}
	for _, m := range all {
		owners[m.Owner] = true
	}
	if !owners[testUser] || !owners[testUserB] {
		t.Fatalf("all=1 missing owners: %+v", all)
	}
	// A normal user's ?all=1 is ignored (only their own machines, no foreign owner).
	mine := decode[[]proto.MachineView](t, e.get(cAlice, "/api/machines?all=1"))
	for _, m := range mine {
		if m.Name != "m1" && m.Name != "m2" {
			t.Fatalf("alice saw foreign machine %q", m.Name)
		}
	}

	// Admin calls alice's machine with owner=.
	resp := e.do(ca, "POST", "/api/machines/m1/call?owner="+testUser,
		`{"method":"session.kill","params":{"session":"tmux:a"}}`, map[string]string{"Content-Type": "application/json"})
	cr := decode[proto.CallResp](t, resp)
	if !cr.OK {
		t.Fatalf("admin cross-user call: %+v", cr)
	}
	_ = a

	// A normal user naming another owner gets 404, identical to an unknown machine.
	foreign := status(t, e.do(cAlice, "POST", "/api/machines/m1/call?owner="+testUserB,
		`{"method":"session.kill","params":{}}`, map[string]string{"Content-Type": "application/json"}))
	unknown := status(t, e.do(cAlice, "POST", "/api/machines/nope/call",
		`{"method":"session.kill","params":{}}`, map[string]string{"Content-Type": "application/json"}))
	if foreign != 404 || unknown != 404 {
		t.Fatalf("foreign owner %d, unknown %d (want both 404)", foreign, unknown)
	}

	// Audit records the executor (user=root) and owner=alice for the admin call.
	rows := decode[[]proto.AuditRow](t, e.get(ca, "/api/admin/audit?event=call&machine=m1"))
	var found bool
	for _, r := range rows {
		if r.User == adminUser && r.Owner == testUser && r.Method == proto.MethodSessionKill {
			found = true
		}
	}
	if !found {
		t.Fatalf("audit missing user+owner for cross-user call: %+v", rows)
	}
}

func TestAdminCrossUserTerm(t *testing.T) {
	e := newEnv(t, nil)
	ca := e.admin()
	cAlice := e.login()
	startAgent(e, e.token, []proto.Session{{ID: "tmux:a", Kind: "tmux", Name: "a"}}, nil)
	e.waitOnline(cAlice, "m1", true)

	// Admin opens alice's terminal with owner=.
	ws, _, err := dialTerm(e, ca, "machine=m1&session=tmux:a&owner="+testUser, e.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	// No exit frame should arrive immediately (the stream is live).
	_ = ws.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if typ, data, err := ws.ReadMessage(); err == nil && typ == websocket.TextMessage {
		var ctl proto.BrowserCtl
		_ = json.Unmarshal(data, &ctl)
		if ctl.Type == "exit" {
			t.Fatalf("admin term got exit: %q", ctl.Error)
		}
	}
	ws.Close()

	// A normal user with a foreign owner gets an "unknown machine" exit frame,
	// exactly like a truly unknown machine.
	ws2, _, err := dialTerm(e, cAlice, "machine=m1&session=tmux:a&owner="+testUserB, e.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if ctl := readExit(t, ws2); ctl.Error != "unknown machine" {
		t.Fatalf("foreign-owner term exit: %q", ctl.Error)
	}
}

// ---- activity ----

func TestActivity(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	body := `{"events":[{"t":1,"route":"/m/aws/s/tmux:x","target":"aws"},{"t":2,"route":"/settings"}]}`
	if s := status(t, e.post(c, "/api/activity", body)); s != 204 {
		t.Fatalf("activity post: %d", s)
	}
	rows := decode[[]proto.ActivityRow](t, e.get(e.admin(), "/api/admin/activity?user="+testUser))
	if len(rows) != 2 {
		t.Fatalf("activity rows: %d", len(rows))
	}
	for _, r := range rows {
		if r.User != testUser {
			t.Fatalf("activity user: %q", r.User)
		}
	}
	// Filter by route substring.
	hit := decode[[]proto.ActivityRow](t, e.get(e.admin(), "/api/admin/activity?q=settings"))
	if len(hit) != 1 || hit[0].Route != "/settings" {
		t.Fatalf("activity q filter: %+v", hit)
	}
}

// ---- recording receive, listing, search, playback ----

func sendRec(a *fakeAgent, session string, events ...proto.RecEvent) {
	for i := range events {
		events[i].Session = session
	}
	a.send(proto.Msg{Type: proto.TypeRec, Rec: &proto.RecBatch{Events: events}})
}

func TestRecording(t *testing.T) {
	e := newEnv(t, nil)
	ca := e.admin()
	c := e.login()
	a := startAgent(e, e.token, []proto.Session{{ID: "tmux:a", Kind: "tmux", Name: "a"}}, nil)
	e.waitOnline(c, "m1", true)

	now := time.Now().UnixMilli()
	sendRec(a, "tmux:a",
		proto.RecEvent{T: now, Dir: "o", Data: []byte("hello \x1b[31mworld\x1b[0m\r\n")},
		proto.RecEvent{T: now + 500, Dir: "o", Data: []byte("the quick brown fox\r\n")},
	)
	// Disconnect so the segment is flushed and its end stamped.
	a.ws.Close()
	e.waitOnline(c, "m1", false)

	// Listing shows the segment for alice/m1/tmux:a.
	var recs []proto.RecordingView
	deadline := time.Now().Add(3 * time.Second)
	for {
		recs = decode[[]proto.RecordingView](t, e.get(ca, "/api/admin/recordings?owner="+testUser+"&machine=m1"))
		if len(recs) >= 1 && recs[0].End != 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("recording not indexed/closed: %+v", recs)
		}
		time.Sleep(20 * time.Millisecond)
	}
	rv := recs[0]
	if rv.Session != "tmux:a" || rv.Owner != testUser || rv.Machine != "m1" || rv.Bytes == 0 {
		t.Fatalf("recording view: %+v", rv)
	}

	// Playback: a valid asciicast v2 (header line + event lines).
	resp := e.get(ca, "/api/admin/recordings/"+itoa(rv.ID)+"/cast")
	if resp.StatusCode != 200 {
		t.Fatalf("cast: %d", resp.StatusCode)
	}
	castText, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	lines := strings.Split(strings.TrimSpace(string(castText)), "\n")
	var header struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &header); err != nil || header.Version != 2 {
		t.Fatalf("cast header: %q (%v)", lines[0], err)
	}
	var sawOutput bool
	for _, ln := range lines[1:] {
		var ev []json.RawMessage
		if json.Unmarshal([]byte(ln), &ev) == nil && len(ev) == 3 {
			var dir string
			_ = json.Unmarshal(ev[1], &dir)
			if dir == "o" {
				sawOutput = true
			}
		}
	}
	if !sawOutput {
		t.Fatalf("cast has no output events:\n%s", castText)
	}

	// Full-text search finds the ANSI-stripped word and returns a hit.
	hits := decode[[]recHit](t, e.get(ca, "/api/admin/recordings/"+itoa(rv.ID)+"/cast?q=world"))
	if len(hits) == 0 {
		t.Fatalf("search 'world' found nothing")
	}
	none := decode[[]recHit](t, e.get(ca, "/api/admin/recordings/"+itoa(rv.ID)+"/cast?q=zebra"))
	if len(none) != 0 {
		t.Fatalf("search 'zebra' unexpectedly hit: %+v", none)
	}
}

func TestWatchLive(t *testing.T) {
	e := newEnv(t, nil)
	ca := e.admin()
	c := e.login()
	a := startAgent(e, e.token, []proto.Session{{ID: "tmux:a", Kind: "tmux", Name: "a"}}, nil)
	e.waitOnline(c, "m1", true)

	// Subscribe as a spectator first.
	d := websocket.Dialer{Jar: ca.Jar, HandshakeTimeout: 3 * time.Second}
	hdr := http.Header{"Origin": {e.srv.URL}}
	ws, _, err := d.Dial(e.wsURL("/ws/watch?owner="+testUser+"&machine=m1&session=tmux:a"), hdr)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	// Give the subscription a moment to register, then push output.
	time.Sleep(100 * time.Millisecond)
	sendRec(a, "tmux:a", proto.RecEvent{T: time.Now().UnixMilli(), Dir: "o", Data: []byte("live-output-123")})

	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	var got []byte
	for {
		typ, data, err := ws.ReadMessage()
		if err != nil {
			t.Fatalf("watch read: %v (got %q)", err, got)
		}
		if typ == websocket.BinaryMessage {
			got = append(got, data...)
			if strings.Contains(string(got), "live-output-123") {
				break
			}
		}
	}

	// When the machine goes offline, the spectator receives an exit frame.
	a.ws.Close()
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	sawExit := false
	for {
		typ, data, err := ws.ReadMessage()
		if err != nil {
			break
		}
		if typ == websocket.TextMessage {
			var ctl proto.BrowserCtl
			if json.Unmarshal(data, &ctl) == nil && ctl.Type == "exit" {
				sawExit = true
				break
			}
		}
	}
	if !sawExit {
		t.Fatal("watch never got exit frame after machine offline")
	}
}

func TestWatchNonAdmin404(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	d := websocket.Dialer{Jar: c.Jar, HandshakeTimeout: 3 * time.Second}
	hdr := http.Header{"Origin": {e.srv.URL}}
	_, resp, err := d.Dial(e.wsURL("/ws/watch?owner="+testUser+"&machine=m1&session=tmux:a"), hdr)
	if err == nil {
		t.Fatal("non-admin watch handshake succeeded")
	}
	if resp == nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("non-admin watch: status %v", resp)
	}
}

// ---- storage ----

func TestStorage(t *testing.T) {
	e := newEnv(t, nil)
	si := decode[proto.StorageInfo](t, e.get(e.admin(), "/api/admin/storage"))
	if si.DataDir == "" || si.TotalBytes <= 0 || si.FreeBytes <= 0 || si.UsedBytes <= 0 {
		t.Fatalf("storage info unreasonable: %+v", si)
	}
	if si.FreeBytes > si.TotalBytes {
		t.Fatalf("free > total: %+v", si)
	}
}

// ---- audit.jsonl import & retention ----

func TestAuditImport(t *testing.T) {
	dir := t.TempDir()
	// Pre-seed an audit.jsonl before the hub ever opens the DB.
	line, _ := json.Marshal(AuditEvent{Time: time.Now().UTC().Format(time.RFC3339Nano),
		Event: "login_ok", User: "olduser", OK: boolp(true)})
	if err := os.WriteFile(filepath.Join(dir, "audit.jsonl"), append(line, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddUserRole(adminUser, adminPassword, proto.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	e := newEnvAt(t, dir)
	rows := decode[[]proto.AuditRow](t, e.get(e.admin(), "/api/admin/audit?user=olduser"))
	if len(rows) != 1 || rows[0].Event != "login_ok" {
		t.Fatalf("imported audit rows: %+v", rows)
	}
}

func TestRetentionCleanup(t *testing.T) {
	e := newEnv(t, func(o *Options) {
		o.RecordingRetention = time.Hour
		o.RetentionInterval = 50 * time.Millisecond
	})
	// Insert an already-closed, old recording segment + a file + an FTS row.
	old := time.Now().Add(-2 * time.Hour).Unix()
	seg := filepath.Join(e.store.Dir, "recordings", "old.cast.gz")
	_ = os.MkdirAll(filepath.Dir(seg), 0o700)
	if err := os.WriteFile(seg, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := e.h.db.insertRecording(testUser, "m1", "tmux:a", "a", old, 80, 24, seg)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.h.db.updateRecording(id, old+10, 100); err != nil {
		t.Fatal(err)
	}
	_ = e.h.db.insertRecFTS(id, old*1000, "stale text")

	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, _, ok, _ := e.h.db.getRecording(id); !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("expired recording was not cleaned up")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(seg); !os.IsNotExist(err) {
		t.Fatalf("segment file not removed: %v", err)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// TestPreRolesConfigPromotion checks that loading a config written before roles
// existed (users with no role) promotes one to admin, so the admin surface is
// reachable, while an ordinary user added afterwards is never promoted.
func TestPreRolesConfigPromotion(t *testing.T) {
	dir := t.TempDir()
	st, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Write a pre-roles config.json directly (role fields absent).
	raw := `{"users":[{"name":"amy","password_hash":"h1"},{"name":"ben","password_hash":"h2"}],"agents":[]}`
	if err := os.WriteFile(st.ConfigPath(), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := st.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.enabledAdmins() != 1 {
		t.Fatalf("want exactly one admin after migration, got %d: %+v", cfg.enabledAdmins(), cfg.Users)
	}
	// "amy" sorts first and is preferred.
	if a, _ := cfg.User("amy"); !a.IsAdmin() {
		t.Fatalf("amy should be the promoted admin: %+v", cfg.Users)
	}
	// Adding an ordinary user afterwards does not promote it.
	if err := st.AddUser("cat", testPassword); err != nil {
		t.Fatal(err)
	}
	cfg, _ = st.Load()
	if c, _ := cfg.User("cat"); c.Role != proto.RoleUser {
		t.Fatalf("cat should stay a user: %+v", c)
	}
	if cfg.enabledAdmins() != 1 {
		t.Fatalf("admins changed after adding a user: %d", cfg.enabledAdmins())
	}
}

// TestMachineRecordToggle checks the admin per-machine recording switch: when
// off, rec events for that machine are dropped (not indexed).
func TestMachineRecordToggle(t *testing.T) {
	e := newEnv(t, nil)
	ca := e.admin()
	c := e.login()
	a := startAgent(e, e.token, []proto.Session{{ID: "tmux:a", Kind: "tmux", Name: "a"}}, nil)
	e.waitOnline(c, "m1", true)

	// Machines list reports recording on by default.
	ms := decode[[]proto.AdminMachineView](t, e.get(ca, "/api/admin/machines"))
	if len(ms) == 0 || !ms[0].Recording {
		t.Fatalf("expected recording on by default: %+v", ms)
	}

	// Turn recording off for m1.
	if r := e.post(ca, "/api/admin/machines/"+testUser+"/m1/record", `{"enabled":false}`); r.StatusCode != 204 {
		t.Fatalf("record off: %d", r.StatusCode)
	}
	ms = decode[[]proto.AdminMachineView](t, e.get(ca, "/api/admin/machines"))
	if ms[0].Recording {
		t.Fatalf("recording should be off: %+v", ms[0])
	}

	// Events sent while off are dropped.
	now := time.Now().UnixMilli()
	sendRec(a, "tmux:a", proto.RecEvent{T: now, Dir: "o", Data: []byte("while-off\r\n")})
	time.Sleep(200 * time.Millisecond)
	recs := decode[[]proto.RecordingView](t, e.get(ca, "/api/admin/recordings?owner="+testUser+"&machine=m1"))
	if len(recs) != 0 {
		t.Fatalf("no recording expected while off, got %+v", recs)
	}

	// Turn it back on; now events are recorded.
	if r := e.post(ca, "/api/admin/machines/"+testUser+"/m1/record", `{"enabled":true}`); r.StatusCode != 204 {
		t.Fatalf("record on: %d", r.StatusCode)
	}
	sendRec(a, "tmux:a", proto.RecEvent{T: now + 500, Dir: "o", Data: []byte("back-on\r\n")})
	deadline := time.Now().Add(3 * time.Second)
	for {
		recs = decode[[]proto.RecordingView](t, e.get(ca, "/api/admin/recordings?owner="+testUser+"&machine=m1"))
		if len(recs) >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("recording not indexed after re-enable")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// A non-admin cannot toggle recording (404, like an unknown route).
	if r := e.post(c, "/api/admin/machines/"+testUser+"/m1/record", `{"enabled":false}`); r.StatusCode != 404 {
		t.Fatalf("non-admin record toggle: %d, want 404", r.StatusCode)
	}
}
