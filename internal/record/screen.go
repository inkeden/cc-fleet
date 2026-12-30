//go:build !windows

package record

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	"ccfleet/internal/discover"
	"ccfleet/internal/proto"
)

// setWinsize issues TIOCSWINSZ on f via its SyscallConn, which coordinates with
// the runtime poller. pty.Setsize uses File.Fd(), which races with a concurrent
// Read and with Close; SyscallConn.Control does not. On a closed fd Control
// returns an error, which we ignore.
func setWinsize(f *os.File, cols, rows int) {
	rc, err := f.SyscallConn()
	if err != nil {
		return
	}
	_ = rc.Control(func(fd uintptr) {
		_ = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{
			Col: uint16(cols), Row: uint16(rows),
		})
	})
}

// screenDeny holds screen session IDs whose window size changed while we were
// attaching: a sign our display disturbed the session, so we never record it
// by attaching again (same policy as discover's screen capture).
var (
	screenDenyMu sync.Mutex
	screenDeny   = map[string]bool{}
)

const sizeTrackInterval = 2 * time.Second

// recordScreen observes one screen session with an invisible extra display
// (`screen -U -x <pid>.<name>`) attached in a PTY sized to the window. It reads
// the display's byte stream and never writes to it. It tracks the window size
// and only grows its display, never shrinking it, so it never pins the user's
// window smaller than they want. If attaching changes the window size the
// session is denylisted and skipped.
func recordScreen(ctx context.Context, s proto.Session, emit func(proto.RecEvent), logf logf) {
	sr, err := newScreenRecorder(s)
	if err != nil {
		logf("record: skip screen %s: %v", s.ID, err)
		return
	}
	sr.run(ctx, emit, logf)
}

// screenRecorder is the running state of one screen recorder, exposed within
// the package so tests can inspect the display size it tracks.
type screenRecorder struct {
	id   string // "<pid>.<name>"
	name string
	pid  int
	rc   screenRC

	f   *os.File
	cmd *exec.Cmd

	mu   sync.Mutex
	cols int // current display size
	rows int
}

// newScreenRecorder runs the safety guards and attaches the invisible display.
func newScreenRecorder(s proto.Session) (*screenRecorder, error) {
	_, rest, err := discover.ParseID(s.ID)
	if err != nil {
		return nil, err
	}
	dot := strings.IndexByte(rest, '.')
	pid, err := strconv.Atoi(rest[:dot])
	if err != nil {
		return nil, fmt.Errorf("bad screen id %q", s.ID)
	}

	screenDenyMu.Lock()
	denied := screenDeny[rest]
	screenDenyMu.Unlock()
	if denied {
		return nil, fmt.Errorf("denylisted (a previous attach resized the window)")
	}

	rc := loadScreenRC()
	if rc.noAutodetach && !s.Attached {
		// Hanging up the last display would kill a detached session.
		return nil, fmt.Errorf("autodetach off and session detached")
	}

	cols, rows, err := screenWindowSize(pid)
	if err != nil {
		return nil, err
	}
	dispRows := rows
	if rc.statusLine {
		dispRows++
	}

	cmd := exec.Command("screen", "-U", "-x", rest)
	cmd.Env = append(discover.CleanEnv(), "TERM=xterm-256color")
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(cols), Rows: uint16(dispRows)})
	if err != nil {
		return nil, fmt.Errorf("attach: %w", err)
	}
	return &screenRecorder{id: rest, name: s.Name, pid: pid, rc: rc, f: f, cmd: cmd, cols: cols, rows: dispRows}, nil
}

// size reports the current display size (test helper).
func (sr *screenRecorder) size() (cols, rows int) {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	return sr.cols, sr.rows
}

// contentSize is the window size for the asciicast header: the display size
// minus the status line row, if any.
func (sr *screenRecorder) contentSize() (cols, rows int) {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	rows = sr.rows
	if sr.rc.statusLine {
		rows--
	}
	return sr.cols, rows
}

func (sr *screenRecorder) sessionID() string { return proto.KindScreen + ":" + sr.id }

func (sr *screenRecorder) run(ctx context.Context, emit func(proto.RecEvent), logf logf) {
	// Reader: stream the display's output as recorded bytes.
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		r := bufio.NewReaderSize(sr.f, 32*1024)
		buf := make([]byte, 32*1024)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				out := make([]byte, n)
				copy(out, buf[:n])
				c, rw := sr.contentSize()
				emit(proto.RecEvent{Session: sr.sessionID(), Dir: "o", Data: out, Cols: c, Rows: rw})
			}
			if err != nil {
				return
			}
		}
	}()

	// Safety re-check: if our attach changed the window size, back off and
	// denylist the session so we never disturb it again.
	go sr.safetyCheck(ctx, logf)

	// Size tracker: follow the window as it grows (never shrink).
	trackDone := make(chan struct{})
	go sr.trackSize(ctx, trackDone, logf)

	select {
	case <-ctx.Done():
	case <-readDone:
	}

	// Hang up our display only. autodetach keeps the session alive for the
	// user's other displays.
	_ = sr.cmd.Process.Signal(syscall.SIGHUP)
	exited := make(chan struct{})
	go func() { _ = sr.cmd.Wait(); close(exited) }()
	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		_ = sr.cmd.Process.Kill()
		<-exited
	}
	_ = sr.f.Close()
	<-readDone
	<-trackDone
}

func (sr *screenRecorder) safetyCheck(ctx context.Context, logf logf) {
	want := sr.rows
	if sr.rc.statusLine {
		want-- // compare against the window size, not the display size
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(600 * time.Millisecond):
	}
	c, r, err := screenWindowSize(sr.pid)
	if err != nil {
		return
	}
	if c != sr.cols || r != want {
		screenDenyMu.Lock()
		screenDeny[sr.id] = true
		screenDenyMu.Unlock()
		logf("record: screen %s window resized on attach (%dx%d -> %dx%d); stopping and denylisting", sr.id, sr.cols, want, c, r)
		_ = sr.cmd.Process.Signal(syscall.SIGHUP)
	}
}

func (sr *screenRecorder) trackSize(ctx context.Context, done chan struct{}, logf logf) {
	defer close(done)
	selfPID := 0
	if sr.cmd.Process != nil {
		selfPID = sr.cmd.Process.Pid
	}
	t := time.NewTicker(sizeTrackInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		// screen sets the window to the SMALLEST of its displays, so to avoid
		// pinning the user's window we must grow our display to match the
		// largest other display. Reading the window size is not enough: when
		// our display is the smallest, the window stays our size even after
		// the user grows theirs. So read the other displays' sizes directly.
		oc, or := sr.otherDisplaySizes(selfPID)
		if oc == 0 && or == 0 {
			continue // no other display to match
		}
		want := or
		if sr.rc.statusLine {
			want++
		}
		sr.mu.Lock()
		newCols, newRows := sr.cols, sr.rows
		if oc > newCols {
			newCols = oc
		}
		if want > newRows {
			newRows = want
		}
		grow := newCols != sr.cols || newRows != sr.rows
		if grow {
			sr.cols, sr.rows = newCols, newRows
		}
		sr.mu.Unlock()
		if grow {
			// TIOCSWINSZ delivers SIGWINCH to our screen client, which resizes
			// the window. We only ever grow, keeping our display >= every other
			// display so we are never the limiter.
			setWinsize(sr.f, newCols, newRows)
		}
	}
}

// otherDisplaySizes returns the largest size (cols, rows) among the screen
// client ("display") processes attached to this session other than our own
// recording client. It returns 0,0 when there is no other display.
func (sr *screenRecorder) otherDisplaySizes(selfPID int) (cols, rows int) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tbl, err := discover.ProcessTable(ctx)
	if err != nil {
		return 0, 0
	}
	for pid, p := range tbl.ByPID {
		if pid == selfPID || pid == sr.pid || p == nil {
			continue
		}
		if strings.ToLower(p.Comm) != "screen" {
			continue
		}
		if !argsRefSession(p.Args, sr.id, sr.name) {
			continue
		}
		c, r, err := ttySize(pid)
		if err != nil { // the detached daemon has no tty and is skipped here
			continue
		}
		if c > cols {
			cols = c
		}
		if r > rows {
			rows = r
		}
	}
	return cols, rows
}

// argsRefSession reports whether a screen client's argv targets this session
// (by "<pid>.<name>" id or by name).
func argsRefSession(args []string, sid, name string) bool {
	for _, a := range args {
		if a == sid || a == name || strings.HasSuffix(a, "."+name) {
			return true
		}
	}
	return false
}

// ---- window size (reimplemented here; discover's helpers are unexported) ----

// screenWindowSize returns the common size of all windows of the screen server
// with pid serverPID. It fails if the windows disagree (unsafe to record).
func screenWindowSize(serverPID int) (cols, rows int, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tbl, err := discover.ProcessTable(ctx)
	if err != nil {
		return 0, 0, err
	}
	kids := tbl.Children[serverPID]
	if len(kids) == 0 {
		return 0, 0, fmt.Errorf("screen %d has no windows", serverPID)
	}
	for _, k := range kids {
		c, r, err := ttySize(k)
		if err != nil {
			return 0, 0, err
		}
		if cols == 0 {
			cols, rows = c, r
		} else if c != cols || r != rows {
			return 0, 0, fmt.Errorf("windows have different sizes")
		}
	}
	if cols <= 0 || rows <= 0 {
		return 0, 0, fmt.Errorf("window size unknown")
	}
	return cols, rows, nil
}

// ttySize reads the size of the controlling terminal of pid without writing to
// it (Linux /proc, with a ps fallback).
func ttySize(pid int) (cols, rows int, err error) {
	dev := ""
	if l, lerr := os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "fd", "0")); lerr == nil && strings.HasPrefix(l, "/dev/") {
		dev = l
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, rerr := discover.Run(ctx, "ps", "-o", "tty=", "-p", strconv.Itoa(pid))
		if rerr != nil {
			return 0, 0, rerr
		}
		t := strings.TrimSpace(out)
		if t == "" || t == "?" || t == "??" {
			return 0, 0, fmt.Errorf("pid %d has no tty", pid)
		}
		dev = "/dev/" + t
	}
	f, err := os.OpenFile(dev, os.O_RDONLY|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	ws, err := pty.GetsizeFull(f)
	if err != nil {
		return 0, 0, err
	}
	return int(ws.Cols), int(ws.Rows), nil
}

// ---- screenrc guards (reimplemented; discover's parser is unexported) ----

type screenRC struct {
	statusLine   bool
	noAutodetach bool
}

var (
	rcOnce sync.Once
	rcVal  screenRC
)

func loadScreenRC() screenRC {
	rcOnce.Do(func() {
		var files []string
		if f := os.Getenv("SCREENRC"); f != "" {
			files = append(files, f)
		} else if home, err := os.UserHomeDir(); err == nil {
			files = append(files, filepath.Join(home, ".screenrc"))
		}
		if f := os.Getenv("SYSSCREENRC"); f != "" {
			files = append(files, f)
		} else {
			files = append(files, "/etc/screenrc", "/usr/local/etc/screenrc")
		}
		for _, f := range files {
			data, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			applyScreenRC(&rcVal, string(data))
		}
	})
	return rcVal
}

func applyScreenRC(rc *screenRC, content string) {
	for _, line := range strings.Split(content, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		cmd := strings.ToLower(f[0])
		arg := ""
		if len(f) > 1 {
			arg = strings.ToLower(f[1])
		}
		switch cmd {
		case "caption":
			if arg == "always" {
				rc.statusLine = true
			} else if arg == "splitonly" {
				rc.statusLine = false
			}
		case "hardstatus":
			switch arg {
			case "alwayslastline", "alwaysfirstline", "lastline", "firstline":
				rc.statusLine = true
			case "ignore", "alwaysignore":
				rc.statusLine = false
			}
		case "autodetach":
			rc.noAutodetach = arg == "off"
		}
	}
}
