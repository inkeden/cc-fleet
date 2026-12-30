package agent

import (
	"testing"
	"time"

	"ccfleet/internal/proto"
)

// withEventSpool configures a durable event spool for a test agent.
func withEventSpool(dir string) func(*Config) {
	return func(c *Config) { c.EventSpoolDir = dir }
}

// mkEvent produces one event through the agent's forward path (spool + sender)
// and returns the id the spool assigned it.
func (a *Agent) mkEvent(session string) string {
	ev := &proto.SessionEvent{Session: session, Agent: "claude", Type: proto.EventPrompt, T: time.Now().UnixMilli()}
	a.forwardEvent(ev)
	return ev.ID
}

// waitSpoolDrained blocks until the agent's event spool has no un-acked events.
func waitSpoolDrained(t *testing.T, a *Agent) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for a.evspool.Len() > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("event spool not drained; %d events still un-acked", a.evspool.Len())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestEventBackfillOnReconnect produces events while the agent is disconnected,
// then checks every one is delivered after reconnect, each exactly once, and
// that acking advances the cursor so nothing is resent on a later reconnect.
func TestEventBackfillOnReconnect(t *testing.T) {
	h := newFakeHub(t)
	a, _, _ := startAgent(t, h, &fakeBackend{}, 50*time.Millisecond, withEventSpool(t.TempDir()))
	c := waitConn(t, h, 5*time.Second)
	c.next(t, 2*time.Second, typ(proto.TypeHello))

	// Disconnect, then produce several events offline.
	c.ws.Close()
	want := map[string]bool{}
	for i := 0; i < 5; i++ {
		want[a.mkEvent("tmux:ccf-test-x")] = true
	}

	// Reconnect: the whole offline backlog is delivered, each id once.
	c2 := waitConn(t, h, 10*time.Second)
	c2.next(t, 2*time.Second, typ(proto.TypeHello))
	seen := map[string]int{}
	for len(seen) < len(want) {
		m := c2.next(t, 5*time.Second, typ(proto.TypeEvent))
		if m.Event == nil || !want[m.Event.ID] {
			t.Fatalf("unexpected event frame: %+v", m.Event)
		}
		seen[m.Event.ID]++
		c2.send(t, proto.Msg{Type: proto.TypeEventAck, ID: m.Event.ID})
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("event %s delivered %d times (want 1)", id, n)
		}
	}

	// Once the acks are processed the spool is empty.
	waitSpoolDrained(t, a)

	// A fresh reconnect must not resend anything (all acked).
	c2.ws.Close()
	c3 := waitConn(t, h, 10*time.Second)
	c3.next(t, 2*time.Second, typ(proto.TypeHello))
	select {
	case m := <-c3.in:
		if m.Type == proto.TypeEvent {
			t.Fatalf("acked event resent after reconnect: %+v", m.Event)
		}
	case <-time.After(1 * time.Second):
		// good: nothing resent
	}
}

// TestEventResendUntilAcked checks an event that was sent but not acked before
// the link broke is resent on reconnect, and stops being resent once acked.
func TestEventResendUntilAcked(t *testing.T) {
	h := newFakeHub(t)
	a, _, _ := startAgent(t, h, &fakeBackend{}, 50*time.Millisecond, withEventSpool(t.TempDir()))
	c := waitConn(t, h, 5*time.Second)
	c.next(t, 2*time.Second, typ(proto.TypeHello))

	id := a.mkEvent("tmux:ccf-test-y")

	// Receive the event but deliberately do not ack it, then drop the link.
	m := c.next(t, 5*time.Second, typ(proto.TypeEvent))
	if m.Event == nil || m.Event.ID != id {
		t.Fatalf("first delivery = %+v", m.Event)
	}
	c.ws.Close()

	// Reconnect: the un-acked event is resent.
	c2 := waitConn(t, h, 10*time.Second)
	c2.next(t, 2*time.Second, typ(proto.TypeHello))
	m2 := c2.next(t, 5*time.Second, typ(proto.TypeEvent))
	if m2.Event == nil || m2.Event.ID != id {
		t.Fatalf("resend = %+v", m2.Event)
	}
	c2.send(t, proto.Msg{Type: proto.TypeEventAck, ID: id})
	waitSpoolDrained(t, a)

	// After the ack, a further reconnect resends nothing.
	c2.ws.Close()
	c3 := waitConn(t, h, 10*time.Second)
	c3.next(t, 2*time.Second, typ(proto.TypeHello))
	select {
	case m := <-c3.in:
		if m.Type == proto.TypeEvent {
			t.Fatalf("event resent after ack: %+v", m.Event)
		}
	case <-time.After(1 * time.Second):
	}
}
