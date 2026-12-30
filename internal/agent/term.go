package agent

// Terminal stream registry shared by all platforms. The per-platform terminal
// implementation lives in term_unix.go (tmux/screen attach in a creack/pty PTY)
// and term_windows.go (a subscriber to a ConPTY-hosted session's output). Both
// define a concrete *stream type with id/close/start/write/resize, which the
// helpers here manage without depending on how a stream is backed.

import (
	"errors"
	"fmt"
	"sync"
)

// errClosedBeforeOpen is the term.open error when term_close came first.
var errClosedBeforeOpen = errors.New("stream closed by hub before it was opened")

func (c *conn) stream(id string) *stream {
	c.smu.Lock()
	defer c.smu.Unlock()
	return c.streams[id]
}

func (c *conn) removeStream(id string) *stream {
	c.smu.Lock()
	defer c.smu.Unlock()
	s := c.streams[id]
	delete(c.streams, id)
	return s
}

// closeFromHub handles term_close: it unregisters the stream, or, if it is
// not registered (yet), remembers the id so a term.open still in progress
// is aborted instead of starting an orphan attach process.
func (c *conn) closeFromHub(id string) *stream {
	c.smu.Lock()
	defer c.smu.Unlock()
	if s := c.streams[id]; s != nil {
		delete(c.streams, id)
		return s
	}
	if id == "" {
		return nil
	}
	if c.tombstones == nil {
		c.tombstones = map[string]struct{}{}
	}
	if _, ok := c.tombstones[id]; ok {
		return nil
	}
	if len(c.tombOrder) >= maxTombstones {
		delete(c.tombstones, c.tombOrder[0])
		c.tombOrder = c.tombOrder[1:]
	}
	c.tombstones[id] = struct{}{}
	c.tombOrder = append(c.tombOrder, id)
	return nil
}

// takeTombstoneLocked reports (and forgets) whether id was closed by the hub
// before registration. c.smu must be held.
func (c *conn) takeTombstoneLocked(id string) bool {
	if _, ok := c.tombstones[id]; !ok {
		return false
	}
	delete(c.tombstones, id)
	for i, x := range c.tombOrder {
		if x == id {
			c.tombOrder = append(c.tombOrder[:i], c.tombOrder[i+1:]...)
			break
		}
	}
	return true
}

func (c *conn) takeTombstone(id string) bool {
	c.smu.Lock()
	defer c.smu.Unlock()
	return c.takeTombstoneLocked(id)
}

// registerStream adds s to the table after the OK-path checks pass. It handles
// the races with term_close (a tombstone), a duplicate id, and connection
// teardown. On a non-nil error the caller must tear s down. On success s is
// registered and the caller should start it after the OK response is sent.
func (c *conn) registerStream(s *stream) error {
	c.smu.Lock()
	_, dup := c.streams[s.id]
	closed := !dup && c.takeTombstoneLocked(s.id)
	if dup || closed || c.ctx.Err() != nil {
		c.smu.Unlock()
		switch {
		case dup:
			return fmt.Errorf("stream %q already open", s.id)
		case closed:
			return errClosedBeforeOpen
		}
		return c.ctx.Err()
	}
	c.streams[s.id] = s
	c.smu.Unlock()
	return nil
}

// removeStreamIf removes s from the table if it is still registered.
func (c *conn) removeStreamIf(s *stream) {
	c.smu.Lock()
	defer c.smu.Unlock()
	if c.streams[s.id] == s {
		delete(c.streams, s.id)
	}
}

func (c *conn) closeAllStreams() {
	c.smu.Lock()
	all := c.streams
	c.streams = map[string]*stream{}
	c.smu.Unlock()
	var wg sync.WaitGroup
	for _, s := range all {
		wg.Add(1)
		go func(s *stream) { defer wg.Done(); s.close() }(s)
	}
	wg.Wait()
}

func clampDim(v, def int) uint16 {
	if v <= 0 {
		return uint16(def)
	}
	if v > maxTermDimension {
		return maxTermDimension
	}
	return uint16(v)
}
