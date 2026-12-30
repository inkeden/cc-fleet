//go:build !windows

package discover

import (
	"bufio"
	"context"
	"errors"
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
)

// Why not `screen -X hardcopy`: screen 4.x writes only the low byte of every
// wide character to the hardcopy file (中 U+4E2D becomes "-"), so CJK text is
// unrecoverable, and on some builds it flashes "Screen image written" on the
// user's displays.
//
// ScreenCapture instead attaches one extra display (`screen -x`) inside a PTY
// that has exactly the window's current size, lets screen send its full
// redraw (correct UTF-8), renders that with a small VT model and hangs the
// display up again. Verified on screen 4.09: other displays receive nothing,
// and because the size matches, the window is not resized (no SIGWINCH).
//
// Guards, since a mistake here would disturb a user's live session:
//   - all windows of the session must have the same size (else: error);
//   - a status line (`caption always` / `hardstatus alwayslastline|alwaysfirstline`)
//     in the screenrc steals a row from the display, so one row is added;
//   - with `autodetach off`, hanging up the last display would kill the
//     session, so detached sessions are never captured then;
//   - the window size is re-read afterwards; if it changed, the session is
//     put on a deny list and never captured by attach again.

// ErrCaptureUnsafe means the session cannot be captured without side effects.
var ErrCaptureUnsafe = errors.New("screen capture skipped: attaching could disturb this session")

var (
	capDenyMu sync.Mutex
	capDeny   = map[string]bool{} // screen ids whose window size changed during a capture
)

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

// applyScreenRC updates rc from screenrc content (later lines win).
func applyScreenRC(rc *screenRC, content string) {
	sc := bufio.NewScanner(strings.NewReader(content))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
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
			// A permanent status row on a terminal without its own status line
			// (our PTY claims none): always*line, and plain lastline/firstline.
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

// windowSize returns the size of all windows of the screen session whose
// server has pid serverPID. It fails if the windows disagree.
func windowSize(ctx context.Context, tbl *ProcTable, serverPID int) (cols, rows int, err error) {
	if tbl == nil {
		if tbl, err = ProcessTable(ctx); err != nil {
			return 0, 0, err
		}
	}
	kids := tbl.Children[serverPID]
	if len(kids) == 0 {
		return 0, 0, fmt.Errorf("screen %d has no windows", serverPID)
	}
	for _, k := range kids {
		c, r, err := ttySize(ctx, k)
		if err != nil {
			return 0, 0, err
		}
		if cols == 0 {
			cols, rows = c, r
		} else if c != cols || r != rows {
			return 0, 0, fmt.Errorf("%w (windows have different sizes)", ErrCaptureUnsafe)
		}
	}
	if cols <= 0 || rows <= 0 {
		return 0, 0, fmt.Errorf("window size unknown")
	}
	return cols, rows, nil
}

// ttySize reads the window size of the controlling terminal of pid without
// writing to it.
func ttySize(ctx context.Context, pid int) (cols, rows int, err error) {
	dev := ""
	if l, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/0", pid)); err == nil && strings.HasPrefix(l, "/dev/") {
		dev = l
	} else {
		out, err := Run(ctx, "ps", "-o", "tty=", "-p", strconv.Itoa(pid))
		if err != nil {
			return 0, 0, err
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

// ScreenCapture returns the visible text of the current window of screen
// session e. tbl may be nil.
func ScreenCapture(ctx context.Context, e ScreenEntry, tbl *ProcTable) (string, error) {
	id := e.ID()
	capDenyMu.Lock()
	denied := capDeny[id]
	capDenyMu.Unlock()
	if denied {
		return "", ErrCaptureUnsafe
	}
	rc := loadScreenRC()
	if rc.noAutodetach && !e.Attached {
		return "", fmt.Errorf("%w (autodetach off)", ErrCaptureUnsafe)
	}
	cols, rows, err := windowSize(ctx, tbl, e.PID)
	if err != nil {
		return "", err
	}
	dispRows := rows
	if rc.statusLine {
		dispRows++
	}

	cctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	cmd := exec.Command("screen", "-U", "-x", id)
	cmd.Env = append(CleanEnv(), "TERM=xterm-256color")
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(cols), Rows: uint16(dispRows)})
	if err != nil {
		return "", err
	}
	data := readUntilIdle(cctx, f, 150*time.Millisecond, 1500*time.Millisecond)
	// Hang up our display only (autodetach keeps the session alive).
	_ = cmd.Process.Signal(syscall.SIGHUP)
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		_ = cmd.Process.Kill()
		<-done
	}
	f.Close()

	if c2, r2, err := windowSize(ctx, nil, e.PID); err == nil && (c2 != cols || r2 != rows) {
		capDenyMu.Lock()
		capDeny[id] = true
		capDenyMu.Unlock()
		return "", fmt.Errorf("%w (window resized from %dx%d to %dx%d)", ErrCaptureUnsafe, cols, rows, c2, r2)
	}
	if len(data) == 0 {
		return "", errors.New("screen sent no output on attach")
	}
	return RenderVT(data, cols, dispRows), nil
}

// readUntilIdle reads from f until no data arrived for idle after the first
// byte, or until max elapsed.
func readUntilIdle(ctx context.Context, f *os.File, idle, max time.Duration) []byte {
	type chunk struct {
		b   []byte
		err error
	}
	ch := make(chan chunk)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := f.Read(buf)
			select {
			case ch <- chunk{append([]byte(nil), buf[:n]...), err}:
			case <-stop:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	var out []byte
	deadline := time.NewTimer(max)
	defer deadline.Stop()
	var idleC <-chan time.Time
	for {
		select {
		case c := <-ch:
			out = append(out, c.b...)
			if c.err != nil {
				return out
			}
			if len(out) > 0 {
				idleC = time.After(idle)
			}
		case <-idleC:
			return out
		case <-deadline.C:
			return out
		case <-ctx.Done():
			return out
		}
	}
}
