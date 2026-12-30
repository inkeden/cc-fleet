package agent

import (
	"testing"
	"time"

	"ccfleet/internal/events"
	"ccfleet/internal/proto"
)

// TestEventPortForwardsAndStamps starts an agent with the event port enabled,
// POSTs a permission_prompt event, and asserts the agent forwards a TypeEvent
// to the hub and stamps the status onto the next sessions frame.
// SAFETY: only a ccf-test- session id is used; the port binds 127.0.0.1:0.
func TestEventPortForwardsAndStamps(t *testing.T) {
	h := newFakeHub(t)
	be := &fakeBackend{sessions: []proto.Session{
		{ID: "tmux:ccf-test-x", Kind: "tmux", Name: "ccf-test-x", Agent: "claude"},
	}}
	a, _, _ := startAgent(t, h, be, 50*time.Millisecond, func(c *Config) {
		c.EventAddr = "127.0.0.1:0"
	})
	c := waitConn(t, h, 5*time.Second)
	c.next(t, 2*time.Second, typ(proto.TypeHello))
	c.next(t, 2*time.Second, typ(proto.TypeSessions))

	addr := a.EventAddr()
	if addr == "" {
		t.Fatal("event port not listening")
	}
	ev := &proto.SessionEvent{
		Session: "tmux:ccf-test-x",
		Agent:   "claude",
		Type:    proto.EventNotification,
		Notif:   "permission_prompt",
		Status:  proto.StatusWaitingApproval,
		T:       time.Now().UnixMilli(),
	}
	if err := events.PostEvent(addr, "", ev); err != nil {
		t.Fatal(err)
	}

	// The event is forwarded to the hub as a TypeEvent frame.
	got := c.next(t, 3*time.Second, typ(proto.TypeEvent))
	if got.Event == nil || got.Event.Status != proto.StatusWaitingApproval {
		t.Fatalf("forwarded event = %+v", got.Event)
	}

	// The status is stamped onto the session list (resent after the change).
	sm := c.next(t, 3*time.Second, func(m proto.Msg) bool {
		return m.Type == proto.TypeSessions && len(m.Sessions) == 1 && m.Sessions[0].Status == proto.StatusWaitingApproval
	})
	if sm.Sessions[0].ID != "tmux:ccf-test-x" {
		t.Fatalf("stamped session = %+v", sm.Sessions[0])
	}
}
