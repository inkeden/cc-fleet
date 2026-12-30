package hub

import (
	"testing"
	"time"

	"ccfleet/internal/proto"
)

// TestInsertEventDedup checks insertEvent is idempotent on (owner, machine, id):
// a second call with the same id adds no row and reports it as not inserted,
// while id-less (legacy) events are always inserted.
func TestInsertEventDedup(t *testing.T) {
	d, err := openDB(t.TempDir() + "/fleet.db")
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()

	countFor := func(machine, session string) int {
		rows, err := d.queryEvents(eventFilter{owner: "alice", machine: machine, session: session})
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}

	ev := &proto.SessionEvent{ID: "evt-1", Session: "tmux:x", Agent: "claude", Type: proto.EventPrompt, T: time.Now().UnixMilli()}
	id1, ins1, err := d.insertEvent("alice", "m1", "x", ev)
	if err != nil || !ins1 || id1 == 0 {
		t.Fatalf("first insert: id=%d inserted=%v err=%v", id1, ins1, err)
	}
	// Same id again: no new row, reported as a duplicate, no error.
	id2, ins2, err := d.insertEvent("alice", "m1", "x", ev)
	if err != nil {
		t.Fatalf("duplicate insert errored: %v", err)
	}
	if ins2 {
		t.Fatal("duplicate id reported as inserted")
	}
	if id2 != id1 {
		t.Fatalf("duplicate returned row id %d, want existing %d", id2, id1)
	}
	if n := countFor("m1", "tmux:x"); n != 1 {
		t.Fatalf("duplicate id produced %d rows, want 1", n)
	}

	// The same id for a different machine is a distinct event.
	if _, ins, err := d.insertEvent("alice", "m2", "x", ev); err != nil || !ins {
		t.Fatalf("same id other machine: inserted=%v err=%v", ins, err)
	}

	// A different id is a new row.
	ev2 := &proto.SessionEvent{ID: "evt-2", Session: "tmux:x", Agent: "claude", Type: proto.EventStop, T: time.Now().UnixMilli()}
	if _, ins, err := d.insertEvent("alice", "m1", "x", ev2); err != nil || !ins {
		t.Fatalf("new id: inserted=%v err=%v", ins, err)
	}
	if n := countFor("m1", "tmux:x"); n != 2 {
		t.Fatalf("after distinct id, %d rows on m1, want 2", n)
	}

	// Id-less legacy events never dedup: two inserts give two rows.
	for i := 0; i < 2; i++ {
		legacy := &proto.SessionEvent{Session: "tmux:legacy", Agent: "codex", Type: proto.EventTurnComplete, T: time.Now().UnixMilli()}
		if _, ins, err := d.insertEvent("alice", "m1", "legacy", legacy); err != nil || !ins {
			t.Fatalf("legacy insert %d: inserted=%v err=%v", i, ins, err)
		}
	}
	if n := countFor("m1", "tmux:legacy"); n != 2 {
		t.Fatalf("id-less events deduped: %d rows, want 2", n)
	}
}

// TestEventAckAndDedupE2E checks the hub acks every delivered event by id and
// that a resend of an already-stored id is deduped to a single row (still
// acked), while an id-less event is stored without an ack.
func TestEventAckAndDedupE2E(t *testing.T) {
	e := newEnv(t, nil)
	c := e.login()
	a := startAgent(e, e.token, []proto.Session{{ID: "tmux:work", Kind: "tmux", Name: "work"}}, nil)
	e.waitOnline(c, "m1", true)

	ev := proto.SessionEvent{ID: "e1", Session: "tmux:work", Agent: "claude", Type: proto.EventPrompt, Status: proto.StatusRunning, T: time.Now().UnixMilli()}
	sendEvent(a, ev)
	if ack := a.next(proto.TypeEventAck); ack.ID != "e1" {
		t.Fatalf("first ack = %+v", ack)
	}

	// Resend the same id (at-least-once): still acked, still one row.
	sendEvent(a, ev)
	if ack := a.next(proto.TypeEventAck); ack.ID != "e1" {
		t.Fatalf("resend ack = %+v", ack)
	}
	rows := e.waitEvents(c, "?session=tmux:work", 1)
	// Give any (wrongly) duplicated insert a chance to show, then re-check.
	time.Sleep(150 * time.Millisecond)
	if rows = e.getEvents(c, "?session=tmux:work"); len(rows) != 1 {
		t.Fatalf("resent event stored %d times, want exactly 1", len(rows))
	}

	// An id-less (legacy) event is stored but never acked.
	sendEvent(a, proto.SessionEvent{Session: "tmux:work", Agent: "claude", Type: proto.EventStop, T: time.Now().UnixMilli()})
	e.waitEvents(c, "?session=tmux:work", 2)
	select {
	case m := <-a.frames:
		if m.Type == proto.TypeEventAck {
			t.Fatalf("id-less event was acked: %+v", m)
		}
	case <-time.After(500 * time.Millisecond):
		// good: no ack for a legacy event
	}
}
