//go:build !windows

package agent

// Unix terminal streams: each term.open runs a tmux/screen attach client in a
// creack/pty PTY and forwards its output as term_out, input as PTY writes, and
// term_resize as a PTY window-size change. Closing a stream hangs the client up
// (SIGHUP), which tmux/screen treat as a detach so the session survives.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creack/pty"

	"ccfleet/internal/discover"
	"ccfleet/internal/proto"
)

// stream is one terminal attach process running in a PTY.
type stream struct {
	c        *conn
	id       string
	readonly bool
	cmd      *exec.Cmd
	pty      *os.File

	startOnce sync.Once
	closeOnce sync.Once
	ptyOnce   sync.Once
	hubClosed atomic.Bool   // term_close or connection teardown: no term_exit
	exited    chan struct{} // closed when the process has been reaped
	waitErr   error
	wmu       sync.Mutex // serializes PTY writes
}

// termEnv is the attach process environment: no nesting markers, xterm TERM.
func termEnv() []string {
	var env []string
	for _, kv := range discover.CleanEnv() {
		if strings.HasPrefix(kv, "TERM=") || strings.HasPrefix(kv, "COLUMNS=") || strings.HasPrefix(kv, "LINES=") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "TERM=xterm-256color")
}

// openStream starts the attach process. The reader is started by start()
// only after the OK response has been sent, so term_out never precedes it.
func (c *conn) openStream(ctx context.Context, p proto.TermOpenParams) (*stream, error) {
	if p.Stream == "" {
		return nil, errors.New("missing stream id")
	}
	if c.stream(p.Stream) != nil {
		return nil, fmt.Errorf("stream %q already open", p.Stream)
	}
	if c.takeTombstone(p.Stream) {
		return nil, errClosedBeforeOpen
	}
	argv, err := c.a.cfg.Backend.AttachCommand(ctx, p.Session, p.ReadOnly)
	if err != nil {
		return nil, err
	}
	if len(argv) == 0 {
		return nil, errors.New("no attach command")
	}
	// Re-check: term_close may have arrived while resolving the session.
	if c.takeTombstone(p.Stream) {
		return nil, errClosedBeforeOpen
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = termEnv()
	if home, err := os.UserHomeDir(); err == nil {
		cmd.Dir = home
	}
	f, err := pty.StartWithSize(cmd, &pty.Winsize{
		Cols: clampDim(p.Cols, defaultTermCols),
		Rows: clampDim(p.Rows, defaultTermRows),
	})
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", argv[0], err)
	}
	s := &stream{c: c, id: p.Stream, readonly: p.ReadOnly, cmd: cmd, pty: f, exited: make(chan struct{})}
	go func() {
		s.waitErr = cmd.Wait()
		close(s.exited)
		// Give the reader a moment to drain, then unblock it in case some
		// other process still holds the PTY slave open.
		time.Sleep(500 * time.Millisecond)
		s.closePTY()
	}()

	if err := c.registerStream(s); err != nil {
		s.hubClosed.Store(true)
		s.close()
		return nil, err
	}
	return s, nil
}

func (s *stream) closePTY() { s.ptyOnce.Do(func() { _ = s.pty.Close() }) }

// start launches the output pump.
func (s *stream) start() {
	s.startOnce.Do(func() { go s.pump() })
}

func (s *stream) pump() {
	buf := make([]byte, termReadBufSize)
	for {
		n, err := s.pty.Read(buf)
		if n > 0 && !s.hubClosed.Load() {
			out := make([]byte, n)
			copy(out, buf[:n])
			if s.c.send(&proto.Msg{Type: proto.TypeTermOut, Stream: s.id, Bytes: out}) != nil {
				break
			}
		}
		if err != nil {
			break
		}
	}
	// PTY is done (process exited or hub closed it). Make sure the process
	// is gone, then report.
	select {
	case <-s.exited:
	case <-time.After(termCloseGrace):
		s.signal(syscall.SIGHUP)
		select {
		case <-s.exited:
		case <-time.After(termCloseGrace):
			_ = s.cmd.Process.Kill()
			<-s.exited
		}
	}
	s.closePTY()
	s.c.removeStreamIf(s)
	if !s.hubClosed.Load() {
		msg := &proto.Msg{Type: proto.TypeTermExit, Stream: s.id}
		if s.waitErr != nil {
			msg.Error = s.waitErr.Error()
		}
		_ = s.c.send(msg)
	}
}

func (s *stream) signal(sig syscall.Signal) {
	if s.cmd.Process != nil {
		_ = s.cmd.Process.Signal(sig)
	}
}

func (s *stream) write(b []byte) {
	if s.readonly || len(b) == 0 {
		return
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	_, _ = s.pty.Write(b)
}

func (s *stream) resize(cols, rows int) {
	// A read-only viewer must not change the session's window size.
	if s.readonly || cols <= 0 || rows <= 0 {
		return
	}
	_ = pty.Setsize(s.pty, &pty.Winsize{Cols: clampDim(cols, defaultTermCols), Rows: clampDim(rows, defaultTermRows)})
}

// close ends the attach client (SIGHUP, then SIGKILL after a grace period).
// tmux/screen treat a hung-up client as a detach, so the session survives.
// No term_exit is sent for streams closed this way.
func (s *stream) close() {
	s.closeOnce.Do(func() {
		s.hubClosed.Store(true)
		s.signal(syscall.SIGHUP)
		select {
		case <-s.exited:
		case <-time.After(termCloseGrace):
			_ = s.cmd.Process.Kill()
			<-s.exited
		}
		s.closePTY()
	})
}
