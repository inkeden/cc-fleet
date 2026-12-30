package agent

import (
	"os"
	"path/filepath"
	"testing"

	"ccfleet/internal/proto"
)

// appendEv appends a small event and returns the id the spool assigned it.
func appendEv(sp *EventSpool, session string) string {
	ev := &proto.SessionEvent{Session: session, Agent: "claude", Type: proto.EventPrompt, T: 1}
	sp.Append(ev)
	return ev.ID
}

func ids(recs []EventRecord) []string {
	out := make([]string, len(recs))
	for i, r := range recs {
		out[i] = r.Event.ID
	}
	return out
}

// TestEventSpoolRoundTrip covers append, read-unacked, ack advancing the cursor
// and truncating, restart recovery and the id assignment.
func TestEventSpoolRoundTrip(t *testing.T) {
	dir := t.TempDir()
	sp, err := OpenEventSpool(dir, 0, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	id1 := appendEv(sp, "s1")
	id2 := appendEv(sp, "s2")
	id3 := appendEv(sp, "s3")
	if id1 == "" || id1 == id2 || id2 == id3 || len(id1) != 32 {
		t.Fatalf("ids not unique 128-bit hex: %q %q %q", id1, id2, id3)
	}

	// Unacked(0) returns the whole backlog, in order.
	got := ids(sp.Unacked(0))
	if len(got) != 3 || got[0] != id1 || got[2] != id3 {
		t.Fatalf("unacked = %v", got)
	}

	// The sender cursor: after "sending" seq of id1, only id2,id3 remain.
	first := sp.Unacked(0)
	rest := ids(sp.Unacked(first[0].Seq))
	if len(rest) != 2 || rest[0] != id2 {
		t.Fatalf("unacked after first seq = %v", rest)
	}

	// Ack id1: it is dropped, id2/id3 stay.
	sp.Ack(id1)
	if sp.Len() != 2 {
		t.Fatalf("after ack id1, len = %d", sp.Len())
	}
	if got := ids(sp.Unacked(0)); len(got) != 2 || got[0] != id2 {
		t.Fatalf("after ack id1, unacked = %v", got)
	}

	// Ack of an unknown / already-acked id is a no-op.
	sp.Ack(id1)
	sp.Ack("deadbeef")
	if sp.Len() != 2 {
		t.Fatalf("spurious ack changed len to %d", sp.Len())
	}

	// Restart: the un-acked backlog survives, the acked event does not.
	if err := sp.Close(); err != nil {
		t.Fatal(err)
	}
	sp2, err := OpenEventSpool(dir, 0, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer sp2.Close()
	if got := ids(sp2.Unacked(0)); len(got) != 2 || got[0] != id2 || got[1] != id3 {
		t.Fatalf("after restart, unacked = %v (want %s,%s)", got, id2, id3)
	}

	// Ack the rest: empty backlog, compaction resets the file.
	sp2.Ack(id2)
	sp2.Ack(id3)
	if sp2.Len() != 0 {
		t.Fatalf("after acking all, len = %d", sp2.Len())
	}
	if n := appendEv(sp2, "s4"); n == "" || sp2.Len() != 1 {
		t.Fatalf("append after drain broken: len=%d", sp2.Len())
	}
}

// TestEventSpoolOverCapDropsOldest checks the spool drops the oldest un-acked
// events (and counts them) once it exceeds its size cap.
func TestEventSpoolOverCapDropsOldest(t *testing.T) {
	dir := t.TempDir()
	// A tiny cap so a handful of events overflow it.
	sp, err := OpenEventSpool(dir, 2048, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Close()
	var lastID string
	for i := 0; i < 200; i++ {
		lastID = appendEv(sp, "sess-with-a-longish-name")
	}
	if sp.Dropped() == 0 {
		t.Fatal("expected some events dropped over the cap")
	}
	// The newest event is still present; the backlog is bounded.
	found := false
	for _, r := range sp.Unacked(0) {
		if r.Event.ID == lastID {
			found = true
		}
	}
	if !found {
		t.Fatal("newest event was dropped")
	}
}

// TestEventSpoolSkipsCorruptLine checks a torn/corrupt line in the file is
// skipped on load without losing the good events around it.
func TestEventSpoolSkipsCorruptLine(t *testing.T) {
	dir := t.TempDir()
	sp, err := OpenEventSpool(dir, 0, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	id1 := appendEv(sp, "a")
	id2 := appendEv(sp, "b")
	sp.Close()

	// Append a corrupt line directly to the spool file.
	f, err := os.OpenFile(filepath.Join(dir, eventSpoolFileName), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("this is not json\n")
	f.Close()

	sp2, err := OpenEventSpool(dir, 0, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer sp2.Close()
	got := ids(sp2.Unacked(0))
	if len(got) != 2 || got[0] != id1 || got[1] != id2 {
		t.Fatalf("after corrupt line, unacked = %v (want %s,%s)", got, id1, id2)
	}
}
