//go:build windows

package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// replaceExecutable swaps the running binary on Windows, where a running image
// cannot be overwritten or renamed-over directly. The convention (to be
// finalized with the Windows agent, see docs/PROTOCOL.md §12.2) is:
//
//  1. rename the live exe aside to a UNIQUE "exe.old-<ts>" name (a running image
//     may be renamed, but it stays locked until the old process exits, so a
//     fixed ".old" name would collide on the next update — use a unique one),
//  2. rename the freshly downloaded temp file into the real exe path,
//  3. best-effort delete stale ".old-*" leftovers (whichever are no longer
//     locked); any still-locked one is swept on a later run.
//
// This path is NOT exercised by the M5 tests (it needs a real running Windows
// image); it is provided so the package compiles for GOOS=windows and the
// atomic-replace contract is recorded. Revisit alongside the ConPTY Windows
// agent and install.ps1.
func replaceExecutable(tmp, exe string) error {
	old := fmt.Sprintf("%s.old-%d", exe, time.Now().UnixNano())
	if err := os.Rename(exe, old); err != nil {
		return fmt.Errorf("rename live exe aside: %w", err)
	}
	if err := os.Rename(tmp, exe); err != nil {
		// Roll back so the service still has a working binary.
		_ = os.Rename(old, exe)
		return fmt.Errorf("move new exe into place: %w", err)
	}
	sweepOldExecutables(exe)
	return nil
}

// sweepOldExecutables best-effort removes "exe.old-*" leftovers from prior
// self-updates. Those still mapped by an exiting process stay locked and are
// skipped silently; a later sweep removes them once unlocked.
func sweepOldExecutables(exe string) {
	matches, _ := filepath.Glob(exe + ".old-*")
	for _, m := range matches {
		_ = os.Remove(m)
	}
}
