//go:build windows

package agent

import (
	"io"
	"os"
)

// followResize is a no-op on Windows: there is no SIGWINCH, the ConPTY session
// backend resizes its own consoles directly (ResizePseudoConsole), and the
// `rec` PTY proxy is not used on Windows (creack/pty cannot start a PTY there).
func followResize(_ io.Writer, _ *os.File) func() {
	return func() {}
}
