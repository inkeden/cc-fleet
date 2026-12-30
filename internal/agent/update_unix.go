//go:build !windows

package agent

import "os"

// replaceExecutable atomically swaps the running binary for the downloaded one.
// On Unix a rename within the same directory is atomic, so the new binary
// appears in place in one step; already-running processes keep the old inode.
func replaceExecutable(tmp, exe string) error {
	return os.Rename(tmp, exe)
}
