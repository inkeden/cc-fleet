package record

import (
	"bufio"
	"context"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"ccfleet/internal/discover"
	"ccfleet/internal/proto"
)

// recordTmux observes one tmux session with a read-only control-mode client
// (`tmux -C attach -r [-f read-only,ignore-size] -t =<name>`). It only reads
// stdout; it never writes a byte to the client's stdin, so it can never run a
// command in the session. The client reports as control-mode in list-clients,
// which the agent excludes from the Attached flag. It does not change the
// window size (read-only, and ignore-size on tmux >= 3.2).
func recordTmux(ctx context.Context, s proto.Session, emit func(proto.RecEvent), logf logf) {
	name := s.Name
	args := []string{"-C", "attach-session", "-r"}
	if tmuxReadOnlyFlags() {
		args = append(args, "-f", "read-only,ignore-size")
	}
	args = append(args, "-t", "="+name)

	// Read the window size once (read-only) for the asciicast header. tmux
	// sessions keep a fixed size unless a client resizes them; getting the
	// start size right fixes replay wrapping in the common case.
	cols, rows := tmuxWindowSize(ctx, name)

	cmd := exec.Command("tmux", args...)
	cmd.Env = append(discover.CleanEnv(), "TERM=xterm-256color")

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		logf("record: tmux %s: stdout pipe: %v", name, err)
		return
	}
	// Keep stdin open but never write to it (read-only observer). Closing it
	// would make tmux see EOF and detach; we hold the write end until stop.
	stdinR, stdinW, perr := os.Pipe()
	if perr != nil {
		logf("record: tmux %s: stdin pipe: %v", name, perr)
		return
	}
	cmd.Stdin = stdinR
	cmd.Stderr = io.Discard

	if err := cmd.Start(); err != nil {
		stdinR.Close()
		stdinW.Close()
		logf("record: tmux %s: start: %v", name, err)
		return
	}
	stdinR.Close() // the child holds its own copy

	done := make(chan struct{})
	go func() {
		defer close(done)
		r := bufio.NewReaderSize(stdout, 64*1024)
		for {
			line, rerr := r.ReadString('\n')
			if len(line) > 0 {
				cl := parseControlLine(line)
				switch cl.kind {
				case ctlOutput:
					if len(cl.data) > 0 {
						emit(proto.RecEvent{Session: s.ID, Pane: cl.pane, Dir: "o", Data: cl.data, Cols: cols, Rows: rows})
					}
				case ctlExit:
					return
				}
			}
			if rerr != nil {
				return
			}
		}
	}()

	select {
	case <-ctx.Done():
	case <-done:
	}

	// Detach the client: closing stdin (EOF) asks tmux to exit cleanly; kill
	// as a backstop. Detaching a client never ends the session.
	stdinW.Close()
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		_ = cmd.Process.Kill()
		<-exited
	}
	<-done
}

// tmuxWindowSize reads a session's window size, or 0,0 if it cannot (the hub
// falls back to 80x24). Read-only query; never changes the session.
//
// It uses list-sessions with an exact-match filter rather than
// `display-message -t =name`, because on tmux 3.6 the "=" exact-match target
// prefix makes display-message return an empty string.
func tmuxWindowSize(ctx context.Context, name string) (cols, rows int) {
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	filter := "#{==:#{session_name}," + name + "}"
	out, err := exec.CommandContext(cctx, "tmux", "list-sessions",
		"-F", "#{window_width} #{window_height}", "-f", filter).Output()
	if err != nil {
		return 0, 0
	}
	// One line per matching session; the exact-match filter yields at most one.
	line := strings.TrimSpace(string(out))
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	parts := strings.Fields(line)
	if len(parts) != 2 {
		return 0, 0
	}
	cols, _ = strconv.Atoi(parts[0])
	rows, _ = strconv.Atoi(parts[1])
	return cols, rows
}

var (
	tmuxVerRE   = regexp.MustCompile(`(\d+)\.(\d+)`)
	tmuxFlags   bool
	tmuxFlagsMu sync.Once
)

// tmuxReadOnlyFlags reports whether the local tmux is >= 3.2, i.e. supports
// `attach-session -f read-only,ignore-size`.
func tmuxReadOnlyFlags() bool {
	tmuxFlagsMu.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "tmux", "-V").Output()
		if err != nil {
			return
		}
		m := tmuxVerRE.FindStringSubmatch(string(out))
		if m == nil {
			tmuxFlags = strings.Contains(string(out), "master")
			return
		}
		major, _ := strconv.Atoi(m[1])
		minor, _ := strconv.Atoi(m[2])
		tmuxFlags = major > 3 || (major == 3 && minor >= 2)
	})
	return tmuxFlags
}
