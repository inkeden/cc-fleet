package agent

import (
	"sync"
	"time"

	"ccfleet/internal/events"
	"ccfleet/internal/proto"
)

// codexApprovalTTL bounds how long a Codex approval detected from the output
// stream (record/osc9.go) stays armed without being cleared by a real event.
// Codex's notify hook fires agent-turn-complete when the turn ends, which
// clears waiting_approval the normal way; this backstop only matters when the
// user answers in the terminal and the turn does not complete for a long time,
// so a stale one-tap button cannot keep injecting a keystroke indefinitely.
const codexApprovalTTL = 120 * time.Second

// codexApprovals turns OSC 9 approval detections into waiting_approval events
// and expires each one after codexApprovalTTL unless refreshed. Codex sessions
// only ever carry waiting_approval (our detection) or waiting_input (turn
// complete) or ended, so expiring to waiting_input is a safe neutral that just
// disarms the button; the next real event corrects it.
type codexApprovals struct {
	srv    *events.Server
	ttl    time.Duration
	mu     sync.Mutex
	timers map[string]*time.Timer
}

func newCodexApprovals(srv *events.Server) *codexApprovals {
	return &codexApprovals{srv: srv, ttl: codexApprovalTTL, timers: map[string]*time.Timer{}}
}

// note records an approval request seen in a Codex session's output: it injects
// waiting_approval through the event pipeline and (re)arms the expiry timer.
func (c *codexApprovals) note(session, detail string) {
	c.srv.Ingest(&proto.SessionEvent{
		Session: session,
		Agent:   "codex",
		Type:    proto.EventPermission,
		Status:  proto.StatusWaitingApproval,
		Command: detail,
		T:       time.Now().UnixMilli(),
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	if t := c.timers[session]; t != nil {
		t.Stop()
	}
	c.timers[session] = time.AfterFunc(c.ttl, func() { c.expire(session) })
}

// expire disarms a stale approval. Applied through the same pipeline, it is a
// no-op if a real event already moved the session off waiting_approval.
func (c *codexApprovals) expire(session string) {
	c.mu.Lock()
	delete(c.timers, session)
	c.mu.Unlock()
	c.srv.Ingest(&proto.SessionEvent{
		Session: session,
		Agent:   "codex",
		Status:  proto.StatusWaitingInput,
		T:       time.Now().UnixMilli(),
	})
}
