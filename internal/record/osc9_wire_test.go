package record

import (
	"context"
	"testing"
	"time"

	"ccfleet/internal/proto"
)

// TestApprovalHookWiring proves the Recorder tees a Codex session's output
// through the OSC 9 scanner and fires the approval hook, while a non-Codex
// session with identical output does not.
func TestApprovalHookWiring(t *testing.T) {
	r, err := New(t.TempDir(), DefaultSpoolMaxBytes, t.Logf)
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	defer r.Close()

	got := make(chan string, 4)
	r.SetApprovalHook(func(session, detail string) { got <- session + "|" + detail })

	// A fake starter that emits one output event carrying an approval OSC 9,
	// then blocks until cancelled.
	fake := func(ctx context.Context, s proto.Session, emit func(proto.RecEvent), _ logf) {
		emit(proto.RecEvent{Session: s.ID, Dir: "o", Data: osc9BEL("Approval requested: run rm")})
		<-ctx.Done()
	}
	r.startTmux = fake

	// Codex session: the hook must fire.
	r.Update([]proto.Session{{ID: "tmux:cx", Kind: proto.KindTmux, Name: "cx", Agent: "codex"}})
	select {
	case v := <-got:
		if v != "tmux:cx|Approval requested: run rm" {
			t.Fatalf("unexpected hook payload %q", v)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("approval hook did not fire for codex session")
	}

	// Non-Codex session with the same output: the hook must NOT fire.
	r.Update([]proto.Session{
		{ID: "tmux:cx", Kind: proto.KindTmux, Name: "cx", Agent: "codex"},
		{ID: "tmux:cl", Kind: proto.KindTmux, Name: "cl", Agent: "claude"},
	})
	select {
	case v := <-got:
		t.Fatalf("hook fired for non-codex session: %q", v)
	case <-time.After(300 * time.Millisecond):
	}
}
