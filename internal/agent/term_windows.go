//go:build windows

package agent

// Windows terminal streams. ConPTY sessions cannot be re-attached, so a
// term.open does not spawn an attach client (the Unix model): it subscribes to
// the session's live output. Many viewers can share one session. term_in is
// written to the session's ConPTY stdin; term_resize calls ResizePseudoConsole.
// A read-only viewer's input and resizes are ignored. No term_exit is sent when
// the hub closes a viewer; term_exit is sent only when the session itself ends.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"ccfleet/internal/proto"
)

// stream is one terminal viewer subscribed to a ConPTY session's output.
type stream struct {
	c        *conn
	id       string
	readonly bool
	ws       *winSession
	sub      *winSub
	replay   []byte // ring snapshot to send first, so a new viewer sees the screen

	startOnce sync.Once
	closeOnce sync.Once
	hubClosed atomic.Bool // term_close or teardown: no term_exit
}

// openStream subscribes a new viewer to the session named by p.Session. The
// context is unused on Windows because subscribing is synchronous and local;
// the signature matches the Unix openStream so agent.go's dispatch is shared.
func (c *conn) openStream(_ context.Context, p proto.TermOpenParams) (*stream, error) {
	if p.Stream == "" {
		return nil, errors.New("missing stream id")
	}
	if c.stream(p.Stream) != nil {
		return nil, fmt.Errorf("stream %q already open", p.Stream)
	}
	if c.takeTombstone(p.Stream) {
		return nil, errClosedBeforeOpen
	}
	wb, ok := c.a.cfg.Backend.(*winBackend)
	if !ok {
		return nil, errors.New("windows terminal backend unavailable")
	}
	ws := wb.get(p.Session)
	if ws == nil {
		return nil, fmt.Errorf("no such session %q", p.Session)
	}
	sub, replay, live := ws.subscribe(p.ReadOnly)
	if !live {
		return nil, fmt.Errorf("session %q has ended", p.Session)
	}
	s := &stream{c: c, id: p.Stream, readonly: p.ReadOnly, ws: ws, sub: sub, replay: replay}

	if err := c.registerStream(s); err != nil {
		s.hubClosed.Store(true)
		s.close()
		return nil, err
	}
	// Match the live window size to this viewer unless read-only.
	if !p.ReadOnly && p.Cols > 0 && p.Rows > 0 {
		ws.resize(clampDim(p.Cols, defaultTermCols), clampDim(p.Rows, defaultTermRows))
	}
	return s, nil
}

// start launches the output pump after the OK response has been sent.
func (s *stream) start() {
	s.startOnce.Do(func() { go s.pump() })
}

func (s *stream) pump() {
	if len(s.replay) > 0 && !s.hubClosed.Load() {
		out := make([]byte, len(s.replay))
		copy(out, s.replay)
		if s.c.send(&proto.Msg{Type: proto.TypeTermOut, Stream: s.id, Bytes: out}) != nil {
			s.finish(false)
			return
		}
	}
	for {
		select {
		case chunk, ok := <-s.sub.ch:
			if !ok {
				s.finish(true)
				return
			}
			if s.hubClosed.Load() {
				s.finish(false)
				return
			}
			var out []byte
			if s.sub.desynced.Swap(false) {
				// A chunk was dropped while this viewer was behind. Re-sync by
				// clearing the screen and replaying the current ring (which
				// already contains the latest output, including this chunk), so
				// the terminal self-heals rather than showing corrupted output.
				ring := s.ws.ringSnapshot()
				out = make([]byte, 0, len(ring)+11)
				out = append(out, "\x1b[2J\x1b[3J\x1b[H"...) // clear screen + scrollback, home
				out = append(out, ring...)
			} else {
				out = make([]byte, len(chunk))
				copy(out, chunk)
			}
			if s.c.send(&proto.Msg{Type: proto.TypeTermOut, Stream: s.id, Bytes: out}) != nil {
				s.finish(false)
				return
			}
		case <-s.sub.done:
			// The session ended: drain any buffered output, then report exit.
			s.drain()
			s.finish(true)
			return
		}
	}
}

// drain flushes output already buffered for this viewer after the session ends.
func (s *stream) drain() {
	for {
		select {
		case chunk := <-s.sub.ch:
			if s.hubClosed.Load() {
				return
			}
			out := make([]byte, len(chunk))
			copy(out, chunk)
			if s.c.send(&proto.Msg{Type: proto.TypeTermOut, Stream: s.id, Bytes: out}) != nil {
				return
			}
		default:
			return
		}
	}
}

// finish unsubscribes and, when the session ended (not a hub close), sends
// term_exit.
func (s *stream) finish(sessionEnded bool) {
	s.ws.unsubscribe(s.sub)
	s.c.removeStreamIf(s)
	if sessionEnded && !s.hubClosed.Load() {
		_ = s.c.send(&proto.Msg{Type: proto.TypeTermExit, Stream: s.id})
	}
}

func (s *stream) write(b []byte) {
	if s.readonly || len(b) == 0 {
		return
	}
	s.ws.writeInput(b)
}

func (s *stream) resize(cols, rows int) {
	// A read-only viewer must not change the shared session's window size.
	if s.readonly || cols <= 0 || rows <= 0 {
		return
	}
	s.ws.resize(clampDim(cols, defaultTermCols), clampDim(rows, defaultTermRows))
}

// close ends the viewer (hub-initiated). The session itself keeps running for
// other viewers; no term_exit is sent for a hub-closed stream.
func (s *stream) close() {
	s.closeOnce.Do(func() {
		s.hubClosed.Store(true)
		s.ws.unsubscribe(s.sub)
	})
}
