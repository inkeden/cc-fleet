//go:build !windows

package agent

import (
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/creack/pty"
)

// followResize mirrors the real terminal's window size onto the PTY and keeps
// it in sync by following SIGWINCH. The returned stop function detaches the
// handler. stdout is the terminal whose size is mirrored.
func followResize(stdout io.Writer, ptmx *os.File) func() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGWINCH)
	ch <- syscall.SIGWINCH
	go func() {
		for range ch {
			if f, ok := stdout.(*os.File); ok {
				_ = pty.InheritSize(f, ptmx)
			}
		}
	}()
	return func() { signal.Stop(ch); close(ch) }
}
