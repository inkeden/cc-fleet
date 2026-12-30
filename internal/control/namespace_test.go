package control

import (
	"os"
	"testing"
)

// TestMain isolates the tmux/screen namespace for this package's integration
// tests. On a host where a cc-fleet agent is recording, that agent would
// otherwise discover the tests' ccf-test- sessions and attach a recording
// client to them, skewing the Attached flag and perturbing window sizes. A
// short temp dir keeps the screen socket path under its length limit.
func TestMain(m *testing.M) {
	if dir, err := os.MkdirTemp("", "ccf-ns"); err == nil {
		os.Setenv("TMUX_TMPDIR", dir)
		os.Setenv("SCREENDIR", dir)
		code := m.Run()
		os.RemoveAll(dir)
		os.Exit(code)
	}
	os.Exit(m.Run())
}
