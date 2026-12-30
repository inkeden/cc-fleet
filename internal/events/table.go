package events

import (
	"sync"
	"time"

	"ccfleet/internal/discover"
	"ccfleet/internal/proto"
)

// endedGraceSec delays the "AI process gone => ended" transition so a just
// started session (status running, agent not yet visible in ps) is not flipped
// to ended during the startup race.
const endedGraceSec = 8

// Table holds the latest AI activity status per fleet session, derived from
// hook/notify events. The agent stamps it onto discovered sessions and prunes
// entries for sessions that no longer exist.
type Table struct {
	mu  sync.Mutex
	m   map[string]entry
	now func() time.Time // injectable clock (tests)
}

type entry struct {
	status   string
	at       int64 // unix seconds of the last status change
	preview  string
	agent    string // "claude" | "codex" — the AI the events came from
	apprTool string // pending permission request's tool (while waiting_approval)
	apprCmd  string // pending permission request's command (while waiting_approval)
}

// NewTable returns an empty status table.
func NewTable() *Table {
	return &Table{m: map[string]entry{}, now: time.Now}
}

// Apply records an event. It returns true when the session's status or preview
// changed (the agent should then resend sessions soon). Events whose session
// could not be resolved ("") are ignored here (still forwarded by the caller).
func (t *Table) Apply(ev *proto.SessionEvent) bool {
	if ev == nil || ev.Session == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.m[ev.Session]
	changed := false
	if ev.Agent != "" {
		e.agent = ev.Agent
	}
	if ev.Status != "" && ev.Status != e.status {
		e.status = ev.Status
		e.at = evSeconds(ev.T)
		changed = true
		// Leaving an approval clears its structured context.
		if ev.Status != proto.StatusWaitingApproval {
			e.apprTool, e.apprCmd = "", ""
		}
	}
	// A structured permission request carries the tool/command to approve.
	if ev.Type == proto.EventPermission && (ev.Tool != e.apprTool || ev.Command != e.apprCmd) {
		e.apprTool, e.apprCmd = ev.Tool, ev.Command
		changed = true
	}
	// A finished turn carries the last assistant message; use it as the preview.
	if (ev.Type == proto.EventStop || ev.Type == proto.EventTurnComplete) && ev.Message != "" {
		if p := discover.Truncate(ev.Message, maxPreview); p != e.preview {
			e.preview = p
			changed = true
		}
	}
	t.m[ev.Session] = e
	return changed
}

// Stamp copies each session's known status/preview onto it (in place), marks a
// tracked AI session whose process has disappeared as ended, and drops table
// entries for sessions that no longer exist.
func (t *Table) Stamp(sessions []proto.Session) {
	t.mu.Lock()
	defer t.mu.Unlock()
	nowSec := t.now().Unix()
	live := make(map[string]bool, len(sessions))
	for i := range sessions {
		s := &sessions[i]
		if s.ID == "" {
			continue
		}
		live[s.ID] = true
		e, ok := t.m[s.ID]
		if !ok {
			continue
		}
		// AI process gone (we saw it, discovery no longer does) => ended.
		if e.status != "" && e.status != proto.StatusEnded && e.agent != "" &&
			s.Agent == "" && nowSec-e.at >= endedGraceSec {
			e.status = proto.StatusEnded
			e.at = nowSec
			t.m[s.ID] = e
		}
		if e.status != "" {
			s.Status = e.status
			s.StatusAt = e.at
		}
		if e.status == proto.StatusWaitingApproval {
			s.ApprovalTool = e.apprTool
			s.ApprovalCommand = e.apprCmd
		}
		if e.preview != "" {
			s.Preview = e.preview
		}
	}
	for id := range t.m {
		if !live[id] {
			delete(t.m, id)
		}
	}
}

// Status returns the recorded status for a session ("" if none); for tests.
func (t *Table) Status(id string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.m[id].status
}

// evSeconds converts an event's unix-millisecond timestamp to unix seconds,
// falling back to now for a missing/invalid value.
func evSeconds(tms int64) int64 {
	if tms <= 0 {
		return time.Now().Unix()
	}
	return tms / 1000
}
