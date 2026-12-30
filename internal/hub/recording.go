package hub

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"ccfleet/internal/proto"
)

const (
	maxSegBytes = 8 << 20 // rotate a recording segment past this many output bytes
	watchBuffer = 256     // queued output chunks before a slow spectator drops them
	defaultCols = 80
	defaultRows = 24
)

// recKey identifies the recording of one session.
type recKey struct{ owner, machine, session string }

// recSegment is one open .cast.gz file.
type recSegment struct {
	id         int64
	f          *os.File
	gz         *gzip.Writer
	start      time.Time
	day        string // UTC date of start, for day-based rotation
	outBytes   int64
	dbBytes    int64     // outBytes last written to the index row
	lastDB     time.Time // when the index row's byte count was last updated
	cols, rows int
	name       string
}

// watchSub is one live spectator of a session (/ws/watch).
type watchSub struct {
	ch   chan []byte
	done chan struct{}
	once sync.Once
}

// closeDone signals the spectator that its stream ended (idempotent).
func (s *watchSub) closeDone() { s.once.Do(func() { close(s.done) }) }

// recorder receives rec frames, writes asciicast v2 segments, maintains the
// recordings index + FTS, and fans live output out to spectators.
type recorder struct {
	hub     *Hub
	db      *db
	dir     string // <data>/recordings
	enabled bool

	mu       sync.Mutex
	segs     map[recKey]*recSegment
	watchers map[recKey]map[*watchSub]struct{}
	size     map[recKey][2]int // last-known [cols,rows] per session, for new segment headers
}

func newRecorder(h *Hub, d *db, dir string, enabled bool) *recorder {
	return &recorder{
		hub: h, db: d, dir: dir, enabled: enabled,
		segs:     map[recKey]*recSegment{},
		watchers: map[recKey]map[*watchSub]struct{}{},
		size:     map[recKey][2]int{},
	}
}

// ---- ANSI stripping (for the FTS body) ----

var ansiRe = regexp.MustCompile(
	// CSI sequences, OSC sequences (terminated by BEL or ST), and lone escapes.
	"\x1b\\[[0-9;?]*[ -/]*[@-~]" +
		"|\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)" +
		"|\x1b[@-_]")

var ctrlRe = regexp.MustCompile("[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]")

// stripANSI removes escape sequences and control bytes, leaving searchable text.
func stripANSI(b []byte) string {
	s := ansiRe.ReplaceAllString(string(b), "")
	s = ctrlRe.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\r", "")
	return strings.TrimSpace(s)
}

// ---- segment path ----

var unsafePathRe = regexp.MustCompile(`[^A-Za-z0-9_.-]`)

func safeComponent(s string) string {
	s = unsafePathRe.ReplaceAllString(s, "_")
	if s == "" || s == "." || s == ".." {
		s = "_"
	}
	return s
}

// ---- recording ----

// record processes a batch of rec events for a machine owned by owner.
func (r *recorder) record(owner, machine string, batch *proto.RecBatch) {
	if r == nil || batch == nil {
		return
	}
	for i := range batch.Events {
		r.one(owner, machine, &batch.Events[i])
	}
}

func (r *recorder) one(owner, machine string, ev *proto.RecEvent) {
	key := recKey{owner, machine, ev.Session}
	when := time.UnixMilli(ev.T)
	if ev.T <= 0 {
		when = time.Now()
	}
	dir := ev.Dir
	if dir != "i" {
		dir = "o"
	}

	r.mu.Lock()
	if ev.Cols > 0 && ev.Rows > 0 {
		r.size[key] = [2]int{ev.Cols, ev.Rows}
	}
	seg := r.segs[key]
	if seg != nil && r.shouldRotate(seg, when) {
		r.closeSegLocked(key, seg, when)
		seg = nil
	}
	if seg == nil {
		seg = r.openSegLocked(key, when)
		if seg == nil {
			r.mu.Unlock()
			return
		}
	}
	elapsed := when.Sub(seg.start).Seconds()
	if elapsed < 0 {
		elapsed = 0
	}
	line, _ := json.Marshal([]any{elapsed, dir, string(ev.Data)})
	_, werr := seg.gz.Write(append(line, '\n'))
	if werr == nil {
		// Flush so the .cast.gz is decodable while still being written (live
		// playback, and robustness if the hub is killed without a clean close).
		werr = seg.gz.Flush()
	}
	if dir == "o" {
		seg.outBytes += int64(len(ev.Data))
		// Debounce the index-row byte update: rewriting the recordings row on
		// every chunk is heavy write amplification on a single-connection DB.
		// closeSegLocked stamps the final size, so staleness is bounded.
		if seg.outBytes-seg.dbBytes >= 64*1024 || when.Sub(seg.lastDB) >= 2*time.Second {
			_ = r.db.updateRecording(seg.id, 0, seg.outBytes)
			seg.dbBytes, seg.lastDB = seg.outBytes, when
		}
		if body := stripANSI(ev.Data); body != "" {
			_ = r.db.insertRecFTS(seg.id, ev.T, body)
		}
	}
	// Fan out live output to spectators.
	var subs []*watchSub
	if dir == "o" {
		for s := range r.watchers[key] {
			subs = append(subs, s)
		}
	}
	r.mu.Unlock()

	if werr != nil {
		r.hub.log.Printf("hub: recording write %s/%s/%s: %v", owner, machine, ev.Session, werr)
	}
	for _, s := range subs {
		select {
		case s.ch <- append([]byte(nil), ev.Data...):
		default: // spectator too slow; drop the chunk
		}
	}
}

// recordInput supplements a web-initiated input (terminal keys, quick reply,
// new-session command) as a dir:"i" event, through the same write path.
func (r *recorder) recordInput(owner, machine, session string, data []byte) {
	if r == nil || !r.enabled || len(data) == 0 || session == "" {
		return
	}
	r.one(owner, machine, &proto.RecEvent{Session: session, T: time.Now().UnixMilli(), Dir: "i", Data: data})
}

func (r *recorder) shouldRotate(seg *recSegment, when time.Time) bool {
	return seg.outBytes >= maxSegBytes || when.UTC().Format("2006-01-02") != seg.day
}

// openSegLocked creates a new segment file and index row. Caller holds r.mu.
func (r *recorder) openSegLocked(key recKey, start time.Time) *recSegment {
	dir := filepath.Join(r.dir, safeComponent(key.owner), safeComponent(key.machine), safeComponent(key.session))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		r.hub.log.Printf("hub: recording mkdir %s: %v", dir, err)
		return nil
	}
	// Different session names can share a directory (safeComponent maps every
	// non-ASCII character to "_"), so never reuse an existing file.
	path := filepath.Join(dir, fmt.Sprintf("%d.cast.gz", start.Unix()))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	for n := 2; errors.Is(err, fs.ErrExist) && n < 10000; n++ {
		path = filepath.Join(dir, fmt.Sprintf("%d-%d.cast.gz", start.Unix(), n))
		f, err = os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	}
	if err != nil {
		r.hub.log.Printf("hub: recording create %s: %v", path, err)
		return nil
	}
	cols, rows := defaultCols, defaultRows
	if sz, ok := r.size[key]; ok && sz[0] > 0 && sz[1] > 0 {
		cols, rows = sz[0], sz[1]
	}
	name := sessionName(key.session)
	id, err := r.db.insertRecording(key.owner, key.machine, key.session, name, start.Unix(), cols, rows, path)
	if err != nil {
		r.hub.log.Printf("hub: recording index %s: %v", path, err)
		f.Close()
		return nil
	}
	gz := gzip.NewWriter(f)
	header, _ := json.Marshal(map[string]any{
		"version": 2, "width": cols, "height": rows, "timestamp": start.Unix(),
	})
	_, _ = gz.Write(append(header, '\n'))
	seg := &recSegment{id: id, f: f, gz: gz, start: start, day: start.UTC().Format("2006-01-02"), cols: cols, rows: rows, name: name}
	r.segs[key] = seg
	return seg
}

// closeSegLocked flushes and closes a segment and stamps its end. Caller holds
// r.mu. If the segment is the current one for key it is removed.
func (r *recorder) closeSegLocked(key recKey, seg *recSegment, end time.Time) {
	_ = seg.gz.Close()
	_ = seg.f.Close()
	_ = r.db.updateRecording(seg.id, end.Unix(), seg.outBytes)
	if r.segs[key] == seg {
		delete(r.segs, key)
	}
}

// sessionName derives a display name from a session id like "tmux:foo".
func sessionName(id string) string {
	if i := strings.IndexByte(id, ':'); i >= 0 {
		return id[i+1:]
	}
	return id
}

// ---- spectators ----

// subscribe registers a live spectator of a session.
func (r *recorder) subscribe(key recKey) (*watchSub, func()) {
	sub := &watchSub{ch: make(chan []byte, watchBuffer), done: make(chan struct{})}
	r.mu.Lock()
	set := r.watchers[key]
	if set == nil {
		set = map[*watchSub]struct{}{}
		r.watchers[key] = set
	}
	set[sub] = struct{}{}
	r.mu.Unlock()
	return sub, func() {
		r.mu.Lock()
		if s := r.watchers[key]; s != nil {
			delete(s, sub)
			if len(s) == 0 {
				delete(r.watchers, key)
			}
		}
		r.mu.Unlock()
		sub.closeDone()
	}
}

// endWatchersLocked signals every spectator of key that the stream ended.
func (r *recorder) endWatchersLocked(key recKey) {
	for s := range r.watchers[key] {
		s.closeDone()
	}
	delete(r.watchers, key)
}

// closeOwner closes every open segment and spectator of owner's machines.
func (r *recorder) closeOwner(owner string) {
	if r == nil {
		return
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, seg := range r.segs {
		if key.owner == owner {
			r.closeSegLocked(key, seg, now)
		}
	}
	for key := range r.watchers {
		if key.owner == owner {
			r.endWatchersLocked(key)
		}
	}
	for key := range r.size {
		if key.owner == owner {
			delete(r.size, key)
		}
	}
}

// closeMachine closes every open segment of a machine and ends its spectators
// (called when the agent disconnects).
func (r *recorder) closeMachine(owner, machine string) {
	if r == nil {
		return
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, seg := range r.segs {
		if key.owner == owner && key.machine == machine {
			r.closeSegLocked(key, seg, now)
		}
	}
	for key := range r.watchers {
		if key.owner == owner && key.machine == machine {
			r.endWatchersLocked(key)
		}
	}
}

// retainSessions closes the recording segment of any session on this machine
// that is no longer in the live set, so a segment is finalized (end stamped)
// when its session ends while the machine stays online — not only on rotation
// or disconnect. A late rec event for a closed session simply opens a fresh
// segment. Spectator subscriptions are left intact (a reconnecting watcher
// may still be attached).
func (r *recorder) retainSessions(owner, machine string, live map[string]bool) {
	if r == nil {
		return
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, seg := range r.segs {
		if key.owner == owner && key.machine == machine && !live[key.session] {
			r.closeSegLocked(key, seg, now)
			delete(r.size, key)
		}
	}
}

// closeAll flushes every open segment (hub shutdown).
func (r *recorder) closeAll() {
	if r == nil {
		return
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, seg := range r.segs {
		r.closeSegLocked(key, seg, now)
	}
	for key := range r.watchers {
		r.endWatchersLocked(key)
	}
}

// cleanupExpired removes closed recordings whose end is older than retention.
func (r *recorder) cleanupExpired(retention time.Duration) {
	if r == nil || retention <= 0 {
		return
	}
	cutoff := time.Now().Add(-retention).Unix()
	expired, err := r.db.expiredRecordings(cutoff)
	if err != nil {
		r.hub.log.Printf("hub: retention scan: %v", err)
		return
	}
	for id, path := range expired {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			r.hub.log.Printf("hub: retention remove %s: %v", path, err)
			continue
		}
		if err := r.db.deleteRecording(id); err != nil {
			r.hub.log.Printf("hub: retention delete row %d: %v", id, err)
		}
	}
	if len(expired) > 0 {
		r.hub.log.Printf("hub: retention removed %d expired recording segment(s)", len(expired))
	}
}
