package agent

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/creack/pty"

	"ccfleet/internal/proto"
	"ccfleet/internal/record"
)

// RecConfig configures RunRec, the `cc-fleet-agent rec` PTY proxy.
type RecConfig struct {
	SpoolDir string    // recording spool dir (DefaultRecordDir if empty)
	Session  string    // session ID recorded events are tagged with
	Argv     []string  // command to run (argv[0] is the program)
	Stdin    io.Reader // defaults to os.Stdin
	Stdout   io.Writer // defaults to os.Stdout
	Logf     func(string, ...any)
}

// RunRec runs Argv in a PTY, proxying the terminal while recording both the
// output (dir "o") and the input (dir "i") of the session into the local
// recording spool as direct-recording events. It is meant to wrap a session
// the platform creates on this machine so the user's local keystrokes and the
// program's output are recorded even though no tmux/screen observer sees the
// raw input. It returns the command's exit code.
//
// RunRec never writes anything into the session other than the bytes the user
// (or caller) supplies on Stdin.
func RunRec(ctx context.Context, cfg RecConfig) (int, error) {
	if len(cfg.Argv) == 0 {
		return 2, errors.New("rec: no command given")
	}
	if cfg.SpoolDir == "" {
		cfg.SpoolDir = DefaultRecordDir()
	}
	if cfg.Stdin == nil {
		cfg.Stdin = os.Stdin
	}
	if cfg.Stdout == nil {
		cfg.Stdout = os.Stdout
	}
	if cfg.Session == "" {
		cfg.Session = "direct:" + cfg.Argv[0]
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}

	w, err := record.OpenDirectWriter(cfg.SpoolDir, cfg.Session)
	if err != nil {
		// Recording must not stop the session from running: fall back to a
		// transparent proxy with a nil writer.
		cfg.Logf("rec: recording disabled: %v", err)
	}

	cmd := exec.Command(cfg.Argv[0], cfg.Argv[1:]...)
	ptmx, err := pty.Start(cmd)
	if err != nil {
		if w != nil {
			_ = w.Close()
		}
		return 1, err
	}

	// Mirror the real terminal size onto the PTY and follow resize events
	// (SIGWINCH on Unix; a no-op on Windows — see followResize).
	stopResize := followResize(cfg.Stdout, ptmx)

	emit := func(dir string, b []byte) {
		if w == nil || len(b) == 0 {
			return
		}
		data := make([]byte, len(b))
		copy(data, b)
		_ = w.Write(proto.RecEvent{Session: cfg.Session, Dir: dir, Data: data})
	}

	// Put the real terminal in raw mode if it is one.
	var restore func()
	if f, ok := cfg.Stdin.(*os.File); ok {
		if old, err := makeRaw(int(f.Fd())); err == nil {
			restore = func() { _ = restoreTerm(int(f.Fd()), old) }
		}
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // input: user -> program, recorded as "i"
		defer wg.Done()
		buf := make([]byte, 32*1024)
		for {
			n, rerr := cfg.Stdin.Read(buf)
			if n > 0 {
				emit("i", buf[:n])
				if _, werr := ptmx.Write(buf[:n]); werr != nil {
					return
				}
			}
			if rerr != nil {
				return
			}
		}
	}()

	// output: program -> user, recorded as "o"
	buf := make([]byte, 32*1024)
	for {
		n, rerr := ptmx.Read(buf)
		if n > 0 {
			emit("o", buf[:n])
			_, _ = cfg.Stdout.Write(buf[:n])
		}
		if rerr != nil {
			break
		}
	}

	waitErr := cmd.Wait()
	stopResize()
	// Give the input pump a brief moment to flush buffered stdin (so the last
	// keystrokes are recorded), then stop. A real stdin Read may still block
	// after the child exits; that goroutine is harmless as the proxy process
	// is about to exit.
	inputDone := make(chan struct{})
	go func() { wg.Wait(); close(inputDone) }()
	select {
	case <-inputDone:
	case <-time.After(200 * time.Millisecond):
	}
	_ = ptmx.Close()
	if restore != nil {
		restore()
	}
	if w != nil {
		_ = w.Close()
	}

	code := 0
	if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			code = ee.ExitCode()
		} else {
			return 1, waitErr
		}
	}
	return code, nil
}
