//go:build !windows

package agent

import "ccfleet/internal/discover"

// PlatformBackend returns the session backend for the current OS. On Unix
// (Linux/macOS) it is the local tmux/screen backend.
func PlatformBackend(opts discover.Options) Backend {
	return LocalBackend{Discover: opts}
}
