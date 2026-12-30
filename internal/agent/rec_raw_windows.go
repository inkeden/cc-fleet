//go:build windows

package agent

import "golang.org/x/sys/windows"

// consoleState remembers a console's previous input mode so restoreTerm can put
// it back. It is the Windows analogue of the *unix.Termios the Unix makeRaw
// returns (see rec_raw.go); both are only used by the `rec` PTY proxy.
type consoleState struct{ mode uint32 }

// makeRaw switches the console input handle fd to VT/raw mode (no echo, no line
// buffering, no input processing) and returns the previous mode. It fails when
// fd is not a console, in which case RunRec proxies without changing any mode.
func makeRaw(fd int) (*consoleState, error) {
	h := windows.Handle(uintptr(fd))
	var mode uint32
	if err := windows.GetConsoleMode(h, &mode); err != nil {
		return nil, err
	}
	raw := mode
	raw &^= windows.ENABLE_ECHO_INPUT | windows.ENABLE_LINE_INPUT | windows.ENABLE_PROCESSED_INPUT
	raw |= windows.ENABLE_VIRTUAL_TERMINAL_INPUT
	if err := windows.SetConsoleMode(h, raw); err != nil {
		return nil, err
	}
	return &consoleState{mode: mode}, nil
}

func restoreTerm(fd int, old *consoleState) error {
	if old == nil {
		return nil
	}
	return windows.SetConsoleMode(windows.Handle(uintptr(fd)), old.mode)
}
