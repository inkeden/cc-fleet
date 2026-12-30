package agent

import (
	"testing"
	"time"

	"ccfleet/internal/events"
	"ccfleet/internal/proto"
)

func TestCodexApprovalsTTL(t *testing.T) {
	table := events.NewTable()
	srv := events.NewServer(table, nil, nil, nil) // Ingest needs no started listener
	ca := newCodexApprovals(srv)
	ca.ttl = 60 * time.Millisecond

	ca.note("tmux:x", "Codex needs your approval to run rm")
	if got := table.Status("tmux:x"); got != proto.StatusWaitingApproval {
		t.Fatalf("after note: status=%q, want waiting_approval", got)
	}

	// After the TTL with no clearing event, the approval is disarmed.
	waitStatus(t, table, "tmux:x", proto.StatusWaitingInput)

	// A fresh approval re-arms; a second note before expiry must keep it armed
	// past the original deadline (the timer is reset, not stacked).
	ca.note("tmux:x", "needs your approval again")
	time.Sleep(40 * time.Millisecond)
	ca.note("tmux:x", "needs your approval once more")
	time.Sleep(40 * time.Millisecond) // 80ms since first re-arm, but only 40ms since the last
	if got := table.Status("tmux:x"); got != proto.StatusWaitingApproval {
		t.Fatalf("re-arm reset: status=%q, want still waiting_approval", got)
	}
	waitStatus(t, table, "tmux:x", proto.StatusWaitingInput)
}

func waitStatus(t *testing.T, table *events.Table, id, want string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if table.Status(id) == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("status of %s never became %q (is %q)", id, want, table.Status(id))
}
