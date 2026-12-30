//go:build windows

package agent

import "ccfleet/internal/discover"

// PlatformBackend returns the Windows session backend: ConPTY-hosted managed
// sessions (see winsession_windows.go and conpty_windows.go). Windows has no
// tmux/screen, so the agent self-manages sessions in-process.
func PlatformBackend(opts discover.Options) Backend {
	return newWinBackend(opts)
}
