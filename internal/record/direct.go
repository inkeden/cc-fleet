package record

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"ccfleet/internal/proto"
)

// Direct recording lets a separate process (the `cc-fleet-agent rec` PTY proxy
// that wraps a platform-created session) record a session's input and output
// without sharing the agent's spool file. The proxy writes events to its own
// newline-delimited JSON file under <spoolDir>/direct/; the agent ingests those
// files into the main spool. The reader only consumes complete lines and the
// writer only appends, so the hand-off is safe across processes.

const directSubdir = "direct"

// DirectWriter appends RecEvents to a per-process file under <spoolDir>/direct/.
type DirectWriter struct {
	mu   sync.Mutex
	f    *os.File
	path string
}

// OpenDirectWriter creates a direct-recording file for session under spoolDir.
func OpenDirectWriter(spoolDir, session string) (*DirectWriter, error) {
	dir := filepath.Join(spoolDir, directSubdir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	name := fmt.Sprintf("%s-%d-%d.ndjson", sanitize(session), os.Getpid(), time.Now().UnixNano())
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	return &DirectWriter{f: f, path: f.Name()}, nil
}

// Write appends one event.
func (w *DirectWriter) Write(ev proto.RecEvent) error {
	if ev.T == 0 {
		ev.T = time.Now().UnixMilli()
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	_, err = w.f.Write(b)
	return err
}

// Close closes the file and marks it complete so the agent can delete it once
// fully ingested.
func (w *DirectWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	_ = os.Rename(w.path, w.path+".closed")
	return err
}

func sanitize(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			out = append(out, r)
		default:
			out = append(out, '_')
		}
	}
	if len(out) == 0 {
		return "direct"
	}
	return string(out)
}

// ingestDirect scans the direct directory and moves complete lines into the
// main spool, tracking how far each file has been read. Fully-read ".closed"
// files are deleted.
func (r *Recorder) ingestDirect() {
	defer r.wg.Done()
	offsets := map[string]int64{}
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-t.C:
		}
		r.scanDirect(offsets)
	}
}

func (r *Recorder) scanDirect(offsets map[string]int64) {
	entries, err := os.ReadDir(r.directDir)
	if err != nil {
		return
	}
	seen := map[string]bool{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() {
			continue
		}
		closed := false
		switch {
		case bytes.HasSuffix([]byte(name), []byte(".ndjson")):
		case bytes.HasSuffix([]byte(name), []byte(".ndjson.closed")):
			closed = true
		default:
			continue
		}
		path := filepath.Join(r.directDir, name)
		// Key the offset by the stable base name: Close() renames
		// foo.ndjson -> foo.ndjson.closed, and both forms must share one
		// offset so the already-ingested prefix is not read again.
		key := strings.TrimSuffix(path, ".closed")
		seen[key] = true
		off := offsets[key]
		newOff, done := r.ingestFile(path, off, closed)
		offsets[key] = newOff
		if done {
			_ = os.Remove(path)
			delete(offsets, key)
		}
	}
	for p := range offsets { // forget vanished files
		if !seen[p] {
			delete(offsets, p)
		}
	}
}

// ingestFile reads complete lines from path starting at off, appends them to
// the spool and returns the new offset. done is true when a closed file has
// been fully read.
func (r *Recorder) ingestFile(path string, off int64, closed bool) (int64, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return off, false
	}
	if off > int64(len(data)) {
		off = 0 // file was replaced/truncated
	}
	rest := data[off:]
	nl := bytes.LastIndexByte(rest, '\n')
	if nl < 0 {
		// Nothing new to ingest; a fully-read closed file is done and can go.
		return off, closed && off >= int64(len(data))
	}
	complete := rest[:nl+1]
	for _, ln := range bytes.Split(complete, []byte{'\n'}) {
		if len(ln) == 0 {
			continue
		}
		var ev proto.RecEvent
		if json.Unmarshal(ln, &ev) == nil {
			r.spool.Append(ev)
		}
	}
	off += int64(len(complete))
	return off, closed && off >= int64(len(data))
}
