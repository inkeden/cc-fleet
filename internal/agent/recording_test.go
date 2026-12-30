package agent

import (
	"strings"
	"testing"
	"time"

	"ccfleet/internal/proto"
)

// withRecord configures a temp recording spool for a test agent.
func withRecord(dir string) func(*Config) {
	return func(c *Config) { c.RecordDir = dir }
}

// TestRecordingSendAndResume checks the agent batches spooled events into
// TypeRec frames, and resumes unsent events across a reconnect without loss.
func TestRecordingSendAndResume(t *testing.T) {
	h := newFakeHub(t)
	be := &fakeBackend{} // no sessions: no real recorders are started
	a, _, _ := startAgent(t, h, be, 50*time.Millisecond, withRecord(t.TempDir()))
	c := waitConn(t, h, 5*time.Second)
	c.next(t, 2*time.Second, typ(proto.TypeHello))

	rec := a.Recorder()
	if rec == nil {
		t.Fatal("recorder not created")
	}
	rec.Spool().Append(proto.RecEvent{Session: "tmux:x", Pane: "%0", Dir: "o", Data: []byte("中文录制")})

	m := c.next(t, 3*time.Second, typ(proto.TypeRec))
	if m.Rec == nil || len(m.Rec.Events) == 0 {
		t.Fatalf("rec frame has no events: %+v", m)
	}
	if got := string(m.Rec.Events[0].Data); got != "中文录制" {
		t.Fatalf("recorded data = %q, want 中文录制", got)
	}
	if m.Rec.Events[0].Pane != "%0" || m.Rec.Events[0].Dir != "o" {
		t.Fatalf("event metadata wrong: %+v", m.Rec.Events[0])
	}

	// Drop the connection, spool more while disconnected, then reconnect.
	c.ws.Close()
	rec.Spool().Append(proto.RecEvent{Session: "tmux:x", Dir: "o", Data: []byte("after-reconnect")})
	c2 := waitConn(t, h, 10*time.Second)
	c2.next(t, 2*time.Second, typ(proto.TypeHello))

	var acc strings.Builder
	deadline := time.After(6 * time.Second)
	for !strings.Contains(acc.String(), "after-reconnect") {
		select {
		case m := <-c2.in:
			if m.Type == proto.TypeRec && m.Rec != nil {
				for _, e := range m.Rec.Events {
					acc.Write(e.Data)
				}
			}
		case <-deadline:
			t.Fatalf("spooled event not resent after reconnect; got %q", acc.String())
		}
	}
}

// TestRecordConfigToggle checks record.config turns recording on and off.
func TestRecordConfigToggle(t *testing.T) {
	h := newFakeHub(t)
	a, _, _ := startAgent(t, h, &fakeBackend{}, 50*time.Millisecond, withRecord(t.TempDir()))
	c := waitConn(t, h, 5*time.Second)
	c.next(t, 2*time.Second, typ(proto.TypeHello))

	rec := a.Recorder()
	if !rec.Enabled() {
		t.Fatal("recording should default to enabled")
	}
	if r := c.call(t, "rc1", proto.MethodRecordConfig, proto.RecordConfigParams{Enabled: false}); !r.OK {
		t.Fatalf("record.config off: %+v", r)
	}
	if rec.Enabled() {
		t.Fatal("recording still enabled after record.config{enabled:false}")
	}
	if r := c.call(t, "rc2", proto.MethodRecordConfig, proto.RecordConfigParams{Enabled: true}); !r.OK {
		t.Fatalf("record.config on: %+v", r)
	}
	if !rec.Enabled() {
		t.Fatal("recording not re-enabled")
	}
}
