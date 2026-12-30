package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"ccfleet/internal/proto"
	"ccfleet/internal/record"
)

func TestSpoolNotDeliveredToAnotherAccount(t *testing.T) {
	base := t.TempDir()
	recDir, evDir := filepath.Join(base, "rec"), filepath.Join(base, "ev")
	// open starts an agent with token and reports what it would upload.
	open := func(token string) (*Agent, int, int) {
		t.Helper()
		a, err := New(Config{HubURL: "ws://127.0.0.1:1", Token: token, RecordDir: recDir, EventSpoolDir: evDir, Logf: t.Logf, Backend: &fakeBackend{}})
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(1200 * time.Millisecond) // one pass over the direct recordings
		evs := a.rec.Spool().Batch(1 << 20)
		a.rec.Spool().Abort()
		return a, len(evs), len(a.evspool.Unacked(0))
	}
	stop := func(a *Agent) { a.rec.Close(); a.evspool.Close() }

	a, _, _ := open("token-alice")
	a.rec.Spool().Append(proto.RecEvent{Session: "tmux:a", T: 1, Dir: "o", Data: []byte("alice")})
	a.evspool.Append(&proto.SessionEvent{Session: "tmux:a", Type: proto.EventStop})
	stop(a)
	// A session still being recorded by its own process.
	w, err := record.OpenDirectWriter(recDir, "tmux:live")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	_ = w.Write(proto.RecEvent{Session: "tmux:live", Data: []byte("alice")})

	a, r, e := open("token-alice")
	stop(a)
	if r != 2 || e != 1 {
		t.Fatalf("same account lost its backlog: %d recorded, %d events", r, e)
	}
	a, r, e = open("token-bob")
	if r != 0 || e != 0 {
		t.Fatalf("bob would receive alice's data: %d recorded, %d events", r, e)
	}
	// Recording goes on for the new account.
	_ = w.Write(proto.RecEvent{Session: "tmux:live", Data: []byte("bob")})
	time.Sleep(1200 * time.Millisecond)
	got := a.rec.Spool().Batch(1 << 20)
	if len(got) != 1 || string(got[0].Data) != "bob" {
		t.Fatalf("after the switch: %+v", got)
	}
	stop(a)

	// Upgrading from a version without marks keeps the backlog.
	_ = os.Remove(filepath.Join(recDir, spoolOwnerFile))
	a, r, _ = open("token-bob")
	stop(a)
	if r == 0 {
		t.Fatal("upgrade dropped the backlog")
	}
}
