//go:build windows

package sys

// Windows process termination for proc.kill. Windows has no POSIX signal
// delivery: a process can be asked to terminate (TerminateProcess, which
// os.Process.Kill wraps) but cannot be sent SIGHUP/SIGSTOP/SIGUSR1/etc. Signal
// names that mean "terminate" map onto Kill; any other named signal returns a
// clear error rather than silently doing the wrong thing.

import (
	"fmt"
	"os"
	"strings"
)

// terminateNames are the signal names (SIG prefix and case ignored) that we
// treat as "terminate this process" on Windows, plus their common numbers.
var terminateNames = map[string]bool{
	"": true, "TERM": true, "KILL": true, "INT": true, "QUIT": true,
	"HUP": true, "ABRT": true,
	"1": true, "2": true, "3": true, "6": true, "9": true, "15": true,
}

// signalProcess terminates pid on Windows for signals that mean termination;
// other signals are rejected because Windows cannot deliver them.
func signalProcess(pid int, name string) error {
	key := strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(name)), "SIG")
	if !terminateNames[key] {
		return fmt.Errorf("signal %q is not supported on Windows (only process termination is available)", name)
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}
