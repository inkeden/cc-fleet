package hub

import (
	"net/http"

	"ccfleet/internal/proto"
)

// ingestEvent records one Claude/Codex activity event (from TypeEvent) into the
// events table and fires a push notification if the event warrants one. Called
// from the agent read loop; the push send itself is backgrounded.
//
// Delivery is at-least-once, so an agent may resend an event the hub already
// stored. insertEvent dedups by id, and ingestEvent only notifies on a fresh
// insert, so a resend neither duplicates a row nor re-pushes a notification.
func (h *Hub) ingestEvent(owner, machine string, ev *proto.SessionEvent) {
	if ev == nil {
		return
	}
	name := h.sessionName(owner, machine, ev.Session)
	_, inserted, err := h.db.insertEvent(owner, machine, name, ev)
	if err != nil {
		h.log.Printf("hub: event insert %s/%s: %v", owner, machine, err)
		return
	}
	if inserted {
		h.push.notify(owner, machine, ev, name)
	}
}

// sessionName returns the currently known display name of a session on a
// machine, falling back to the name embedded in the session id.
func (h *Hub) sessionName(owner, machine, session string) string {
	h.mu.Lock()
	if m := h.machines[machineKey{owner, machine}]; m != nil {
		for _, s := range m.sessions {
			if s.ID == session && s.Name != "" {
				h.mu.Unlock()
				return s.Name
			}
		}
	}
	h.mu.Unlock()
	return sessionName(session)
}

// handleEvents serves GET /api/events: a user's activity events, newest first,
// paged by before (id). Only the caller's own machines, unless an admin passes
// owner= for a cross-user query (a non-admin owner= yields an empty list, so a
// machine's existence is never revealed).
func (h *Hub) handleEvents(w http.ResponseWriter, r *http.Request) {
	user := authOf(r).user
	q := r.URL.Query()
	// all=1 (admin only) aggregates every user's events.
	allUsers := q.Get("all") == "1" && h.isAdmin(user)
	owner := user
	crossUser := false
	if allUsers {
		owner = "" // no owner filter
		crossUser = true
	} else {
		o, ok := h.targetOwner(r, user)
		if !ok {
			// A non-admin naming another owner: same as having no such events.
			writeJSON(w, http.StatusOK, []proto.EventView{})
			return
		}
		owner = o
		crossUser = owner != user
	}
	rows, err := h.db.queryEvents(eventFilter{
		owner:   owner,
		machine: q.Get("machine"),
		session: q.Get("session"),
		typ:     q.Get("type"),
		limit:   atoiDefault(q.Get("limit"), 0),
		before:  atoi64(q.Get("before")),
	})
	if err != nil {
		h.log.Printf("hub: query events: %v", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	// Owner is surfaced only on an admin cross-user query.
	if !crossUser {
		for i := range rows {
			rows[i].Owner = ""
		}
	}
	writeJSON(w, http.StatusOK, rows)
}
