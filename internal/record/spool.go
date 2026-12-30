package record

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"ccfleet/internal/proto"
)

// Spool is a durable, bounded, FIFO buffer of RecEvents backed by one
// newline-delimited JSON file. Recorders Append events; the agent's sender
// Batch()es the front of the backlog, sends it to the hub, then Commit()s to
// drop the sent events. Nothing is dropped until it is sent, so a hub
// disconnect never loses events: on reconnect the sender resumes from the
// front, and after a process restart the un-sent backlog is re-sent.
//
// The front of the backlog is tracked by a byte offset (head) persisted to a
// small sidecar file, so Commit is O(1) (advance + persist the offset) instead
// of rewriting the whole file every time — which turned draining a large
// backlog into O(n^2) work. The committed prefix is physically reclaimed by an
// occasional compaction (rewriteLocked) once it grows past compactThreshold.
// A crash between Commit and the sidecar write re-sends at most the last batch,
// the same bounded window the old rewrite-per-commit had.
//
// All file mutations hold mu; the network send happens outside the lock (Batch
// copies the events out, Commit/Abort run after the send). Trimming the oldest
// events only runs when no batch is checked out (inflight == 0), so it can
// never race a send in flight.
type Spool struct {
	mu          sync.Mutex
	path        string
	headPath    string
	f           *os.File
	maxBytes    int64
	size        int64 // total file size, including the committed prefix [0:head)
	head        int64 // byte offset of the first live (uncommitted) line
	inflight    int   // front lines handed to the sender, not yet committed
	inflightLen int64 // their total byte length (including newlines)
	dropped     uint64
	closed      bool
	logf        logf

	ready chan struct{}
}

const (
	spoolFileName = "rec-spool.ndjson"
	spoolHeadName = "rec-spool.head"
	// compactThreshold is how large the committed prefix may grow before the
	// file is physically rewritten to reclaim it.
	compactThreshold = 1 << 20 // 1 MiB
)

// OpenSpool opens (creating if needed) the spool file under dir.
func OpenSpool(dir string, maxBytes int64, logf logf) (*Spool, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultSpoolMaxBytes
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, spoolFileName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	s := &Spool{
		path: path, headPath: filepath.Join(dir, spoolHeadName),
		f: f, maxBytes: maxBytes, size: st.Size(), logf: logf,
		ready: make(chan struct{}, 1),
	}
	s.head = s.loadHead()
	return s, nil
}

// loadHead reads the persisted head offset, clamped to the file size.
func (s *Spool) loadHead() int64 {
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

func (s *Spool) persistHead() {
	tmp := s.headPath + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.FormatInt(s.head, 10)), 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, s.headPath)
}

// Ready yields a channel that is signalled when events are appended.
func (s *Spool) Ready() <-chan struct{} { return s.ready }

func (s *Spool) signal() {
	select {
	case s.ready <- struct{}{}:
	default:
	}
}

// Append adds one event to the backlog.
func (s *Spool) Append(ev proto.RecEvent) {
	b, err := json.Marshal(ev)
	if err != nil {
		return
	}
	b = append(b, '\n')
	s.mu.Lock()
	if !s.closed {
		if _, err := s.f.Write(b); err == nil {
			s.size += int64(len(b))
		}
		if s.size-s.head > s.maxBytes && s.inflight == 0 {
			s.trimLocked()
		}
	}
	s.mu.Unlock()
	s.signal()
}

// liveLocked reads the live region [head:size), dropping any torn trailing
// partial line, up to about limit bytes (0 = all).
func (s *Spool) liveLocked(limit int64) []byte {
	n := s.size - s.head
	if n <= 0 {
		return nil
	}
	if limit > 0 && n > limit {
		n = limit
	}
	buf := make([]byte, n)
	m, err := s.f.ReadAt(buf, s.head)
	if err != nil && m == 0 {
		return nil
	}
	buf = buf[:m]
	nl := bytes.LastIndexByte(buf, '\n')
	if nl < 0 {
		return nil
	}
	return buf[:nl+1]
}

// Batch returns the events at the front of the backlog, up to about maxBytes,
// and marks them in flight. It does not remove them; call Commit after the
// batch is sent, or Abort to release it unsent (e.g. the send failed).
func (s *Spool) Batch(maxBytes int) []proto.RecEvent {
	if maxBytes <= 0 {
		maxBytes = MaxBatchBytes
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Read a bounded head slice (maxBytes plus slack for one more line).
	data := s.liveLocked(int64(maxBytes) + 64*1024)
	var evs []proto.RecEvent
	total, consumed := 0, int64(0)
	for _, ln := range bytes.Split(data, []byte{'\n'}) {
		if len(ln) == 0 {
			continue // trailing empty field after the last '\n'
		}
		if len(evs) > 0 && total+len(ln)+1 > maxBytes {
			break
		}
		total += len(ln) + 1
		consumed += int64(len(ln) + 1)
		var ev proto.RecEvent
		if json.Unmarshal(ln, &ev) == nil {
			evs = append(evs, ev)
		}
		if total >= maxBytes {
			break
		}
	}
	s.inflight = len(evs)
	s.inflightLen = consumed
	return evs
}

// Commit drops the events the last Batch handed out by advancing the head
// offset and persisting it; it compacts the file when the committed prefix
// grows large.
func (s *Spool) Commit() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inflight <= 0 {
		return
	}
	s.head += s.inflightLen
	if s.head > s.size {
		s.head = s.size
	}
	s.inflight = 0
	s.inflightLen = 0
	if s.head >= compactThreshold || s.head >= s.size {
		s.compactLocked()
	} else {
		s.persistHead()
	}
	if s.size-s.head > s.maxBytes {
		s.trimLocked()
	}
}

// Abort releases an in-flight batch without removing it; the events stay at the
// front of the backlog to be re-sent.
func (s *Spool) Abort() {
	s.mu.Lock()
	s.inflight = 0
	s.inflightLen = 0
	s.mu.Unlock()
}

// Dropped is how many events were dropped because the spool hit its size cap.
func (s *Spool) Dropped() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dropped
}

// Len is the number of events in the backlog (test helper).
func (s *Spool) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	data := s.liveLocked(0)
	n := 0
	for _, ln := range bytes.Split(data, []byte{'\n'}) {
		if len(ln) > 0 {
			n++
		}
	}
	return n
}

// Close closes the underlying file.
func (s *Spool) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	return s.f.Close()
}

// trimLocked drops the oldest live events until the backlog is back under the
// cap. inflight is guaranteed to be 0 by every caller, so no in-flight batch is
// disturbed.
func (s *Spool) trimLocked() {
	data := s.liveLocked(0)
	target := s.maxBytes * 9 / 10
	cur := s.size - s.head
	drop := 0
	dropBytes := int64(0)
	for _, ln := range bytes.Split(data, []byte{'\n'}) {
		if cur <= target {
			break
		}
		if len(ln) == 0 {
			continue
		}
		cur -= int64(len(ln) + 1)
		dropBytes += int64(len(ln) + 1)
		drop++
	}
	if drop == 0 {
		return
	}
	s.dropped += uint64(drop)
	s.head += dropBytes
	s.compactLocked()
	s.logf("record: spool over %d bytes, dropped %d oldest events (dropped %d total)", s.maxBytes, drop, s.dropped)
}

// compactLocked physically rewrites the file to contain only the live region
// [head:size), then resets head to 0.
func (s *Spool) compactLocked() {
	live := s.liveLocked(0)
	// Preserve any torn trailing bytes beyond the last newline? No: Append only
	// writes whole lines, so the live region ends on '\n' in the normal case.
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, live, 0o600); err != nil {
		s.logf("record: spool compact: %v", err)
		return
	}
	_ = s.f.Close()
	if err := os.Rename(tmp, s.path); err != nil {
		s.logf("record: spool rename: %v", err)
	}
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		s.logf("record: spool reopen: %v", err)
		s.closed = true
		return
	}
	s.f = f
	s.size = int64(len(live))
	s.head = 0
	_ = os.Remove(s.headPath)
}
