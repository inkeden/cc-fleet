package agent

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"ccfleet/internal/proto"
)

// EventSpool is a durable, bounded, FIFO buffer of SessionEvents backed by one
// newline-delimited JSON file, used for at-least-once delivery of Claude/Codex
// activity events to the hub. It is the event-side analogue of record.Spool,
// but driven by per-event acks instead of a send-and-forget batch cursor:
//
//   - Append assigns each event a unique id (128-bit crypto-random hex), writes
//     it to disk and keeps it in the live set. Nothing is dropped until it is
//     acked (or the spool hits its size cap, see below).
//   - The agent's sender (conn.eventSendLoop) reads the un-acked events with
//     Unacked and sends them in order. After a connect or reconnect it resends
//     everything from the last ack, so events produced while disconnected — or
//     sent but not yet acked when the link broke — are delivered again.
//   - Ack(id) advances the head past an acked event and persists the new head,
//     so a restart resumes from the last ack. The hub dedups by id, so a resend
//     never produces a duplicate row.
//
// The live region is [head:size) of the file. head is persisted to a small
// sidecar so Ack is O(1); the acked prefix is physically reclaimed by an
// occasional compaction once it grows past eventCompactThreshold. A crash
// between Ack and the sidecar write re-sends at most the already-acked tail,
// which the hub dedups.
//
// All file and in-memory mutations hold mu. The network send runs outside the
// lock: Unacked copies the events out, and the sender never holds mu while
// writing to the socket.
type EventSpool struct {
	mu       sync.Mutex
	path     string
	headPath string
	f        *os.File
	maxBytes int64
	size     int64 // total file size, including the acked prefix [0:head)
	head     int64 // byte offset of the first un-acked event
	nextSeq  int64 // monotonic per-process sequence for the sender cursor
	entries  []eventEntry
	dropped  uint64
	closed   bool
	logf     func(string, ...any)

	ready chan struct{}
}

// eventEntry is one un-acked (live) event held in memory. off/size locate its
// line in the file; seq orders it for the sender; ev is the parsed payload.
type eventEntry struct {
	seq  int64
	id   string
	off  int64
	size int64 // bytes of the line, including the trailing '\n'
	ev   proto.SessionEvent
}

// EventRecord is one un-acked event handed to the sender by Unacked.
type EventRecord struct {
	Seq   int64
	Event proto.SessionEvent
}

const (
	eventSpoolFileName = "events.ndjson"
	eventSpoolHeadName = "events.head"
	// DefaultEventSpoolMaxBytes bounds the on-disk event spool. Over it, the
	// oldest un-acked events are dropped and counted. Events are small, so this
	// holds a large backlog.
	DefaultEventSpoolMaxBytes = 8 << 20 // 8 MiB
	// eventCompactThreshold is how large the acked prefix may grow before the
	// file is physically rewritten to reclaim it.
	eventCompactThreshold = 256 << 10 // 256 KiB
)

// OpenEventSpool opens (creating if needed) the event spool file under dir and
// loads any un-acked backlog left by a previous run.
func OpenEventSpool(dir string, maxBytes int64, logf func(string, ...any)) (*EventSpool, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultEventSpoolMaxBytes
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, eventSpoolFileName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	s := &EventSpool{
		path: path, headPath: filepath.Join(dir, eventSpoolHeadName),
		f: f, maxBytes: maxBytes, size: st.Size(), logf: logf,
		// Sequence numbers start at 1 so the sender's zero-valued cursor
		// (afterSeq == 0) means "nothing sent yet" and Unacked returns the
		// whole backlog — the resend-from-last-ack behaviour on each connect.
		nextSeq: 1,
		ready:   make(chan struct{}, 1),
	}
	s.head = s.loadHead()
	s.loadEntries()
	return s, nil
}

// loadHead reads the persisted head offset, clamped to the file size.
func (s *EventSpool) loadHead() int64 {
	b, err := os.ReadFile(s.headPath)
	if err != nil {
		return 0
	}
	n, err := strconv.ParseInt(string(bytes.TrimSpace(b)), 10, 64)
	if err != nil || n < 0 || n > s.size {
		return 0
	}
	return n
}

func (s *EventSpool) persistHead() {
	tmp := s.headPath + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.FormatInt(s.head, 10)), 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, s.headPath)
}

// loadEntries scans the live region [head:size) into the in-memory entry list,
// skipping any corrupt or id-less lines (their bytes are still accounted for so
// offsets stay aligned, and a corrupt line is simply never delivered).
func (s *EventSpool) loadEntries() {
	n := s.size - s.head
	if n <= 0 {
		return
	}
	buf := make([]byte, n)
	m, err := s.f.ReadAt(buf, s.head)
	if err != nil && m == 0 {
		return
	}
	buf = buf[:m]
	pos := s.head
	for len(buf) > 0 {
		nl := bytes.IndexByte(buf, '\n')
		if nl < 0 {
			break // torn trailing partial line: ignore it
		}
		line := buf[:nl]
		lineLen := int64(nl + 1)
		var ev proto.SessionEvent
		if json.Unmarshal(line, &ev) == nil && ev.ID != "" {
			s.entries = append(s.entries, eventEntry{
				seq: s.nextSeq, id: ev.ID, off: pos, size: lineLen, ev: ev,
			})
			s.nextSeq++
		} else if len(line) > 0 {
			s.logf("agent: event spool: skipping corrupt line at offset %d", pos)
		}
		pos += lineLen
		buf = buf[nl+1:]
	}
}

// Ready yields a channel signalled when an event is appended.
func (s *EventSpool) Ready() <-chan struct{} { return s.ready }

func (s *EventSpool) signal() {
	select {
	case s.ready <- struct{}{}:
	default:
	}
}

// newEventID returns a 128-bit crypto-random hex id.
func newEventID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	return hex.EncodeToString(b[:])
}

// Append assigns ev a unique id if it has none, persists it and keeps it in the
// live set for delivery. ev.ID is set on return. When the spool is over its
// size cap, the oldest un-acked events are dropped (and counted) to make room.
func (s *EventSpool) Append(ev *proto.SessionEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	if ev.ID == "" {
		ev.ID = newEventID()
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return
	}
	b = append(b, '\n')
	off := s.size
	if _, err := s.f.Write(b); err != nil {
		s.logf("agent: event spool write: %v", err)
		return
	}
	s.size += int64(len(b))
	s.entries = append(s.entries, eventEntry{
		seq: s.nextSeq, id: ev.ID, off: off, size: int64(len(b)), ev: *ev,
	})
	s.nextSeq++
	if s.size-s.head > s.maxBytes {
		s.trimLocked()
	}
	s.signal()
}

// Unacked returns the un-acked events with seq greater than afterSeq, in order.
// The sender passes the seq of the last event it sent on the current connection
// so steady-state appends are sent once; afterSeq <= 0 (a fresh connection)
// returns the whole backlog, which is how a reconnect resends from the last ack.
func (s *EventSpool) Unacked(afterSeq int64) []EventRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []EventRecord
	for _, e := range s.entries {
		if e.seq > afterSeq {
			out = append(out, EventRecord{Seq: e.seq, Event: e.ev})
		}
	}
	return out
}

// Ack advances the head past the event with the given id (and any still-live
// events before it, which an in-order hub has necessarily acked already),
// persists the new head and compacts when the acked prefix grows large. An ack
// for an unknown id (already acked, pruned or dropped) is ignored.
func (s *EventSpool) Ack(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := -1
	for i := range s.entries {
		if s.entries[i].id == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return
	}
	e := s.entries[idx]
	s.head = e.off + e.size
	if s.head > s.size {
		s.head = s.size
	}
	s.entries = append(s.entries[:0], s.entries[idx+1:]...)
	if s.head >= eventCompactThreshold || s.head >= s.size {
		s.compactLocked()
	} else {
		s.persistHead()
	}
}

// trimLocked drops the oldest un-acked events until the backlog is back under
// the cap, advancing the head past them. Called only while mu is held.
func (s *EventSpool) trimLocked() {
	target := s.maxBytes * 9 / 10
	drop := 0
	for len(s.entries) > 0 && s.size-s.head > target {
		e := s.entries[0]
		s.head = e.off + e.size
		s.entries = s.entries[1:]
		drop++
	}
	if drop == 0 {
		return
	}
	s.dropped += uint64(drop)
	s.compactLocked()
	s.logf("agent: event spool over %d bytes, dropped %d oldest un-acked events (dropped %d total)",
		s.maxBytes, drop, s.dropped)
}

// compactLocked rewrites the file to contain only the live (un-acked) events,
// resetting head to 0 and each entry's offset. Called only while mu is held.
func (s *EventSpool) compactLocked() {
	var live []byte
	off := int64(0)
	for i := range s.entries {
		b, err := json.Marshal(s.entries[i].ev)
		if err != nil {
			continue
		}
		b = append(b, '\n')
		s.entries[i].off = off
		s.entries[i].size = int64(len(b))
		off += int64(len(b))
		live = append(live, b...)
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, live, 0o600); err != nil {
		s.logf("agent: event spool compact: %v", err)
		return
	}
	_ = s.f.Close()
	if err := os.Rename(tmp, s.path); err != nil {
		s.logf("agent: event spool rename: %v", err)
	}
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		s.logf("agent: event spool reopen: %v", err)
		s.closed = true
		return
	}
	s.f = f
	s.size = int64(len(live))
	s.head = 0
	_ = os.Remove(s.headPath)
}

// Dropped is how many events were dropped because the spool hit its size cap.
func (s *EventSpool) Dropped() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dropped
}

// Len is the number of un-acked events in the backlog (test helper).
func (s *EventSpool) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

// Close closes the underlying file.
func (s *EventSpool) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	return s.f.Close()
}
