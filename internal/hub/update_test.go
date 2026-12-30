package hub

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"ccfleet/internal/proto"

	"github.com/gorilla/websocket"
)

// connectAgentVersion dials /ws/agent and sends a hello carrying agentVersion,
// then an empty session list, like a real agent. It returns the raw socket so
// the test can read frames directly (the shared fakeAgent helper hardcodes a
// hello without a version).
func connectAgentVersion(t *testing.T, e *env, token, agentVersion string) *websocket.Conn {
	t.Helper()
	ws, resp, err := dialAgent(e, token)
	if err != nil {
		code := 0
		if resp != nil {
			code = resp.StatusCode
		}
		t.Fatalf("agent dial: %v (status %d)", err, code)
	}
	t.Cleanup(func() { ws.Close() })
	hello := proto.Msg{Type: proto.TypeHello, Machine: &proto.Machine{
		Hostname: "host", OS: "linux", Arch: "amd64", AgentVersion: agentVersion,
		Proto: proto.Version, Kinds: []string{"tmux"},
	}}
	if err := ws.WriteJSON(hello); err != nil {
		t.Fatal(err)
	}
	if err := ws.WriteJSON(proto.Msg{Type: proto.TypeSessions, Sessions: []proto.Session{}}); err != nil {
		t.Fatal(err)
	}
	return ws
}

// readUntil returns the first frame of type typ within d, or fails. It drops
// other frames (record.config, ping, etc.). stop names the error on timeout.
func readUntil(t *testing.T, ws *websocket.Conn, typ string, d time.Duration) (proto.Msg, bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		_ = ws.SetReadDeadline(deadline)
		var m proto.Msg
		if err := ws.ReadJSON(&m); err != nil {
			return proto.Msg{}, false
		}
		if m.Type == typ {
			return m, true
		}
	}
}

func withDist(t *testing.T, version string) func(*Options) {
	t.Helper()
	dir := t.TempDir()
	if version != "" {
		if err := os.WriteFile(filepath.Join(dir, "VERSION"), []byte(version+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return func(o *Options) { o.DistDir = dir }
}

func TestAgentUpdateNotifiedOnOldVersion(t *testing.T) {
	e := newEnv(t, withDist(t, "v2.0.0"))
	ws := connectAgentVersion(t, e, e.token, "v1.0.0")

	m, ok := readUntil(t, ws, proto.TypeUpdate, 3*time.Second)
	if !ok {
		t.Fatal("agent did not receive a TypeUpdate frame")
	}
	if m.Update == nil || m.Update.Version != "v2.0.0" {
		t.Fatalf("update notice = %+v, want version v2.0.0", m.Update)
	}
	if m.Update.ManifestURL != "/dl/manifest.json" {
		t.Fatalf("manifest url = %q, want /dl/manifest.json", m.Update.ManifestURL)
	}
}

func TestAgentNotNotifiedOnSameVersion(t *testing.T) {
	e := newEnv(t, withDist(t, "v2.0.0"))
	ws := connectAgentVersion(t, e, e.token, "v2.0.0")

	if _, ok := readUntil(t, ws, proto.TypeUpdate, 800*time.Millisecond); ok {
		t.Fatal("agent received a TypeUpdate frame despite matching the dist version")
	}
}

func TestAgentNotNotifiedWithoutDist(t *testing.T) {
	e := newEnv(t, nil) // no DistDir
	ws := connectAgentVersion(t, e, e.token, "v1.0.0")

	if _, ok := readUntil(t, ws, proto.TypeUpdate, 800*time.Millisecond); ok {
		t.Fatal("agent received a TypeUpdate frame with no dist configured")
	}
}

func TestDistVersionCacheAndInvalidate(t *testing.T) {
	dir := t.TempDir()
	e := newEnv(t, func(o *Options) { o.DistDir = dir })

	if v := e.h.distVersion(); v != "" {
		t.Fatalf("no VERSION file: got %q, want empty", v)
	}
	path := filepath.Join(dir, "VERSION")
	if err := os.WriteFile(path, []byte("  v3  \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if v := e.h.distVersion(); v != "v3" {
		t.Fatalf("after write: got %q, want v3 (trimmed)", v)
	}
	// Rewrite with a different size so the stamp differs and the cache
	// invalidates (mtime resolution alone would be racy for a fast rewrite).
	if err := os.WriteFile(path, []byte("v3.0.1-rc2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if v := e.h.distVersion(); v != "v3.0.1-rc2" {
		t.Fatalf("after rewrite: got %q, want v3.0.1-rc2", v)
	}
}
