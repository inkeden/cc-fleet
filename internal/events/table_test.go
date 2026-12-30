package events

import (
	"testing"
	"time"

	"ccfleet/internal/proto"
)

func TestTableApplyAndStamp(t *testing.T) {
	tbl := NewTable()
	// An event for an unresolved session changes nothing.
	if tbl.Apply(&proto.SessionEvent{Session: "", Status: proto.StatusRunning}) {
		t.Fatal("empty-session event should not change the table")
	}
	// A status change is recorded.
	if !tbl.Apply(&proto.SessionEvent{Session: "tmux:a", Agent: "claude", Type: proto.EventNotification, Status: proto.StatusWaitingApproval, T: 1_700_000_000_000}) {
		t.Fatal("status change not reported")
	}
	// Re-applying the same status does not count as a change.
	if tbl.Apply(&proto.SessionEvent{Session: "tmux:a", Agent: "claude", Status: proto.StatusWaitingApproval, T: 1_700_000_001_000}) {
		t.Fatal("same status reported as change")
	}
	// A Stop with last_assistant_message updates the preview.
	if !tbl.Apply(&proto.SessionEvent{Session: "tmux:a", Agent: "claude", Type: proto.EventStop, Status: proto.StatusWaitingInput, Message: "all done", T: 1_700_000_002_000}) {
		t.Fatal("stop should change status/preview")
	}

	sess := []proto.Session{{ID: "tmux:a", Kind: "tmux", Name: "a", Agent: "claude"}}
	tbl.Stamp(sess)
	eq(t, sess[0].Status, proto.StatusWaitingInput)
	if sess[0].StatusAt != 1_700_000_002 {
		t.Errorf("StatusAt = %d", sess[0].StatusAt)
	}
	eq(t, sess[0].Preview, "all done")
}

func TestTablePrunesGoneSessions(t *testing.T) {
	tbl := NewTable()
	tbl.Apply(&proto.SessionEvent{Session: "tmux:a", Agent: "claude", Status: proto.StatusRunning, T: 1_700_000_000_000})
	// A discovery that no longer lists tmux:a drops its state.
	tbl.Stamp([]proto.Session{{ID: "tmux:b", Name: "b"}})
	eq(t, tbl.Status("tmux:a"), "")
}

func TestTableProcessGoneEnds(t *testing.T) {
	now := time.Unix(2_000_000_000, 0)
	tbl := NewTable()
	tbl.now = func() time.Time { return now }
	// Running, agent was seen (claude).
	tbl.Apply(&proto.SessionEvent{Session: "tmux:a", Agent: "claude", Status: proto.StatusRunning, T: 1_000}) // at=1s

	// Within the grace window: still running even though discovery shows no agent.
	now = time.Unix(1+endedGraceSec-1, 0)
	sess := []proto.Session{{ID: "tmux:a", Name: "a", Agent: ""}}
	tbl.Stamp(sess)
	eq(t, sess[0].Status, proto.StatusRunning)

	// Past the grace window with the AI process gone => ended.
	now = time.Unix(1+endedGraceSec+1, 0)
	sess = []proto.Session{{ID: "tmux:a", Name: "a", Agent: ""}}
	tbl.Stamp(sess)
	eq(t, sess[0].Status, proto.StatusEnded)
}

func TestTableSessionEndEnds(t *testing.T) {
	tbl := NewTable()
	tbl.Apply(&proto.SessionEvent{Session: "tmux:a", Agent: "claude", Status: proto.StatusRunning, T: 1_000})
	tbl.Apply(&proto.SessionEvent{Session: "tmux:a", Agent: "claude", Type: proto.EventSessionEnd, Status: proto.StatusEnded, T: 2_000})
	// Even while the AI process is still detected, SessionEnd wins.
	sess := []proto.Session{{ID: "tmux:a", Name: "a", Agent: "claude"}}
	tbl.Stamp(sess)
	eq(t, sess[0].Status, proto.StatusEnded)
}
