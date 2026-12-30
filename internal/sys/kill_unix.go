//go:build !windows

package sys

// POSIX signal resolution and process signalling for proc.kill. Kept in a
// !windows file because the SIGUSR1/SIGSTOP/SIGCONT/... constants and
// syscall.Kill are not defined on Windows (see kill_windows.go for the Windows
// termination semantics).

import (
	"errors"
	"strconv"
	"strings"
	"syscall"
)

// signalTable maps upper-case signal names (without the SIG prefix) to their
// numbers. Covers the signals a user is likely to send a process.
var signalTable = map[string]syscall.Signal{
	"HUP": syscall.SIGHUP, "INT": syscall.SIGINT, "QUIT": syscall.SIGQUIT,
	"ILL": syscall.SIGILL, "TRAP": syscall.SIGTRAP, "ABRT": syscall.SIGABRT,
	"BUS": syscall.SIGBUS, "FPE": syscall.SIGFPE, "KILL": syscall.SIGKILL,
	"USR1": syscall.SIGUSR1, "SEGV": syscall.SIGSEGV, "USR2": syscall.SIGUSR2,
	"PIPE": syscall.SIGPIPE, "ALRM": syscall.SIGALRM, "TERM": syscall.SIGTERM,
	"STOP": syscall.SIGSTOP, "CONT": syscall.SIGCONT, "CHLD": syscall.SIGCHLD,
	"TSTP": syscall.SIGTSTP, "WINCH": syscall.SIGWINCH,
}

// parseSignal resolves a signal name (with or without the SIG prefix, any case)
// or a decimal number. An empty string means SIGTERM.
func parseSignal(name string) (syscall.Signal, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return syscall.SIGTERM, true
	}
	if n, err := strconv.Atoi(name); err == nil {
		if n <= 0 || n >= 64 {
			return 0, false
		}
		return syscall.Signal(n), true
	}
	up := strings.ToUpper(name)
	up = strings.TrimPrefix(up, "SIG")
	sig, ok := signalTable[up]
	return sig, ok
}

// signalProcess resolves the signal name and delivers it to pid.
func signalProcess(pid int, name string) error {
	sig, ok := parseSignal(name)
	if !ok {
		return errors.New("unknown signal: " + name)
	}
	return syscall.Kill(pid, sig)
}
